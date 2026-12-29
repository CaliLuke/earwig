package spool

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

var ErrExportsBusy = errors.New("an export or prune is already running")

// LockExports serializes publication and pruning across hooks, sweeps and
// the daemon without holding a database transaction during network I/O.
// Contention must not make a hook wait behind a long export.
func (s *Spool) LockExports() (release func(), err error) {
	file, err := os.OpenFile(s.path+".export.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: %w", ErrExportsBusy, err)
		}
		return nil, fmt.Errorf("cannot lock spool for export or prune: %w", err)
	}
	return func() { _ = file.Close() }, nil
}

// WalkRows streams a chronological snapshot. The visitor must not call back
// into this spool while the cursor is open on its single connection.
func (s *Spool) WalkRows(visit func(Row) error) (int, error) {
	count := 0
	err := s.visitRows(func(row Row) error {
		if err := visit(row); err != nil {
			return err
		}
		count++
		return nil
	}, "SELECT "+turnColumns+" FROM turns t ORDER BY t.started_at_ms,t.trace_uuid")
	return count, err
}

func (s *Spool) visitRows(visit func(Row) error, query string, args ...any) error {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var r Row
		if err = r.scan(rows); err != nil {
			return err
		}
		if err = visit(r); err != nil {
			return err
		}
	}
	return rows.Err()
}

const pendingTurns = ` FROM turns t INDEXED BY turns_export_candidates
LEFT JOIN exports e ON e.trace_uuid=t.trace_uuid AND e.exporter=?
WHERE (e.trace_uuid IS NULL OR e.content_hash<>t.content_hash)`

const excludeQuarantined = `
AND NOT EXISTS (
    SELECT 1 FROM export_failures f
    WHERE f.trace_uuid=t.trace_uuid AND f.exporter=? AND f.target_key=?
      AND f.content_hash=t.content_hash AND f.permanent=1
)`

func (s *Spool) queryRows(query string, args ...any) ([]Row, error) {
	var out []Row
	err := s.visitRows(func(row Row) error {
		out = append(out, row)
		return nil
	}, query, args...)
	return out, err
}

// RowsForSession is independent of automatic delivery checkpoints.
func (s *Spool) RowsForSession(provider, sessionID string) ([]Row, error) {
	return s.queryRows("SELECT "+turnColumns+` FROM turns t
		WHERE t.provider=? AND t.session_id=? ORDER BY t.started_at_ms,t.trace_uuid`, provider, sessionID)
}

// Filter and limit using only the covering index before reading large payloads.
func (s *Spool) pending(filter string, args ...any) ([]Row, error) {
	return s.queryRows(`WITH candidates AS MATERIALIZED (
		SELECT t.rowid`+pendingTurns+filter+` ORDER BY t.started_at_ms,t.trace_uuid LIMIT ?
	) SELECT `+turnColumns+` FROM candidates c JOIN turns t ON t.rowid=c.rowid
	ORDER BY t.started_at_ms,t.trace_uuid`, args...)
}

func (s *Spool) Pending(exporter string, limit int) ([]Row, error) {
	return s.pending("", exporter, limit)
}

// PendingFor excludes only permanent failures for the same payload and target.
func (s *Spool) PendingFor(exporter, targetKey string, limit int) ([]Row, error) {
	return s.pending(excludeQuarantined, exporter, exporter, targetKey, limit)
}

func (s *Spool) PendingCount(exporter string) (int, error) {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*)"+pendingTurns, exporter).Scan(&count)
	return count, err
}

func (s *Spool) MarkExported(exporter string, rows []Row, now time.Time) error {
	tx, e := s.db.Begin()
	if e != nil {
		return e
	}
	defer func() { _ = tx.Rollback() }()
	for _, r := range rows {
		if _, e = tx.Exec(`INSERT INTO exports(trace_uuid,exporter,exported_at_ms,content_hash) VALUES(?,?,?,?) ON CONFLICT(trace_uuid,exporter) DO UPDATE SET exported_at_ms=excluded.exported_at_ms,content_hash=excluded.content_hash`, r.TraceUUID, exporter, now.UnixMilli(), r.Hash); e != nil {
			return e
		}
		if _, e = tx.Exec(`DELETE FROM export_failures WHERE trace_uuid=? AND exporter=?`, r.TraceUUID, exporter); e != nil {
			return e
		}
	}
	return tx.Commit()
}

func (s *Spool) RecordExportFailure(exporter, targetKey string, row Row, err error, permanent bool, now time.Time) error {
	message := err.Error()
	if len(message) > 4096 {
		message = message[:4096]
	}
	_, e := s.db.Exec(`INSERT INTO export_failures(trace_uuid,exporter,target_key,failed_at_ms,content_hash,error,permanent) VALUES(?,?,?,?,?,?,?) ON CONFLICT(trace_uuid,exporter) DO UPDATE SET target_key=excluded.target_key,failed_at_ms=excluded.failed_at_ms,content_hash=excluded.content_hash,error=excluded.error,permanent=excluded.permanent`, row.TraceUUID, exporter, targetKey, now.UnixMilli(), row.Hash, message, permanent)
	return e
}

func (s *Spool) LatestQuarantine(exporter, targetKey string) (*ExportFailure, error) {
	failure := ExportFailure{Permanent: true}
	err := s.db.QueryRow(`SELECT f.trace_uuid, f.error FROM export_failures f
		JOIN turns t ON t.trace_uuid=f.trace_uuid
		LEFT JOIN exports e ON e.trace_uuid=t.trace_uuid AND e.exporter=f.exporter
		WHERE f.exporter=? AND f.target_key=? AND f.permanent=1
		  AND f.content_hash=t.content_hash AND (e.trace_uuid IS NULL OR e.content_hash<>t.content_hash)
		ORDER BY f.failed_at_ms DESC LIMIT 1`, exporter, targetKey).Scan(&failure.TraceUUID, &failure.Error)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &failure, nil
}

func (s *Spool) ExportedAt(traceID, exporter string) (int64, bool, error) {
	var exportedAt int64
	err := s.db.QueryRow(`SELECT exported_at_ms FROM exports WHERE trace_uuid=? AND exporter=?`, traceID, exporter).Scan(&exportedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return exportedAt, err == nil, err
}

func (s *Spool) ExportCount(exporter string) (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM exports WHERE exporter=?`, exporter).Scan(&count)
	return count, err
}

func (s *Spool) ExportFailure(traceID, exporter string) (ExportFailure, bool, error) {
	var failure ExportFailure
	var permanent int
	failure.TraceUUID = traceID
	err := s.db.QueryRow(`SELECT error,permanent FROM export_failures WHERE trace_uuid=? AND exporter=?`, traceID, exporter).Scan(&failure.Error, &permanent)
	if errors.Is(err, sql.ErrNoRows) {
		return ExportFailure{}, false, nil
	}
	failure.Permanent = permanent != 0
	return failure, err == nil, err
}
