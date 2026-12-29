package spool

import (
	"database/sql"
	"errors"
	"slices"
	"time"
)

// OpikReceipt is independent of the automatic delivery checkpoint. A trace
// can also have been explicitly sent to one or more other installations.
type OpikReceipt struct {
	TraceID, Endpoint string
	Pending           bool
}

// PublishOpik records intent before sending. If the process dies or the
// response is lost, pruning must preserve this turn until a retry succeeds.
// A previous confirmation remains valid for updates to the same trace.
func (s *Spool) PublishOpik(id, endpoint string, send func() (rejected bool, err error)) error {
	result, err := s.db.Exec(`INSERT OR IGNORE INTO opik_receipts(trace_uuid,endpoint,pending) VALUES(?,?,1)`, id, endpoint)
	if err != nil {
		return err
	}
	created, err := result.RowsAffected()
	if err != nil {
		return err
	}
	rejected, sendErr := send()
	if sendErr != nil {
		// Only a definite rejection of the very first attempt disproves delivery.
		if rejected && created == 1 {
			_, err = s.db.Exec(`DELETE FROM opik_receipts WHERE trace_uuid=? AND endpoint=? AND pending=1`, id, endpoint)
		}
		return errors.Join(sendErr, err)
	}
	_, err = s.db.Exec(`UPDATE opik_receipts SET pending=0 WHERE trace_uuid=? AND endpoint=? AND pending=1`, id, endpoint)
	return err
}

func (s *Spool) OpikReceiptsBefore(before time.Time) ([]OpikReceipt, error) {
	return receiptsBefore(s.db, before)
}

func receiptsBefore(db interface {
	Query(string, ...any) (*sql.Rows, error)
}, before time.Time) ([]OpikReceipt, error) {
	// Legacy spools have an automatic checkpoint but no recorded endpoint.
	rows, err := db.Query(`SELECT t.trace_uuid, COALESCE(r.endpoint,''),COALESCE(r.pending,0) FROM turns t
		LEFT JOIN opik_receipts r ON r.trace_uuid=t.trace_uuid
		LEFT JOIN exports e ON e.trace_uuid=t.trace_uuid AND e.exporter='opik'
		WHERE (r.trace_uuid IS NOT NULL OR e.trace_uuid IS NOT NULL) AND t.captured_at_ms<?
		ORDER BY t.trace_uuid, r.endpoint`, before.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var receipts []OpikReceipt
	for rows.Next() {
		var r OpikReceipt
		if err = rows.Scan(&r.TraceID, &r.Endpoint, &r.Pending); err != nil {
			return nil, err
		}
		receipts = append(receipts, r)
	}
	return receipts, rows.Err()
}

// PruneVerified requires the same ordered snapshot used for the remote tag
// checks. A concurrent export must never turn an unchecked row into a deletion.
func (s *Spool) PruneVerified(before time.Time, protected map[string]bool, verified []OpikReceipt) (int64, error) {
	release, err := s.LockExports()
	if err != nil {
		return 0, err
	}
	defer release()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := receiptsBefore(tx, before)
	if err != nil {
		return 0, err
	}
	if !slices.Equal(current, verified) {
		return 0, errors.New("retry prune because Opik exports changed during retention checks")
	}
	if _, err = tx.Exec(`CREATE TEMP TABLE IF NOT EXISTS prune_delete(trace_uuid TEXT PRIMARY KEY);
		DELETE FROM prune_delete;
		INSERT INTO prune_delete SELECT trace_uuid FROM turns WHERE captured_at_ms<?`, before.UnixMilli()); err != nil {
		return 0, err
	}
	for id, keep := range protected {
		if !keep {
			continue
		}
		if _, err = tx.Exec(`DELETE FROM prune_delete WHERE trace_uuid=?`, id); err != nil {
			return 0, err
		}
	}
	if _, err = tx.Exec(`DELETE FROM opik_receipts WHERE trace_uuid IN prune_delete;
 DELETE FROM exports WHERE trace_uuid IN prune_delete;
		DELETE FROM export_failures WHERE trace_uuid IN prune_delete`); err != nil {
		return 0, err
	}
	result, err := tx.Exec(`DELETE FROM turns WHERE trace_uuid IN prune_delete`)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}
