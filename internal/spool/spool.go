package spool

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	_ "modernc.org/sqlite"

	"github.com/CaliLuke/earwig/internal/normalizer"
)

// Spool owns Earwig's durable SQLite state. The database handle is private so
// callers cannot bypass the package's capture, export, and retention rules.
type Spool struct {
	db   *sql.DB
	path string
}

type Row struct {
	TraceUUID, Provider, SessionID, TurnID, Status, Payload, Hash string
	StartedMS, CompletedMS, CapturedMS                            int64
}

type ExportFailure struct {
	TraceUUID, Error string
	Permanent        bool
}

// TurnPayload is the durable/exported unit. It deliberately excludes the
// transcript's turns array and mutable session fields, so activity later in a
// session cannot rewrite every turn already captured.
type TurnPayload struct {
	SchemaVersion int                `json:"schema_version"`
	Source        string             `json:"source"`
	Capture       normalizer.Capture `json:"capture"`
	Session       map[string]any     `json:"session"`
	Turn          normalizer.Turn    `json:"turn"`
}

const schema = `
PRAGMA journal_mode=WAL;
CREATE TABLE IF NOT EXISTS sessions(
    provider TEXT, session_id TEXT, cwd TEXT, summary TEXT,
    last_modified_ms INTEGER, last_swept_ms INTEGER,
    compaction_count INTEGER DEFAULT 0, gap_warned INTEGER DEFAULT 0,
    PRIMARY KEY(provider, session_id)
);
CREATE TABLE IF NOT EXISTS turns(
    trace_uuid TEXT PRIMARY KEY, provider TEXT, session_id TEXT,
    turn_id TEXT, turn_status TEXT, started_at_ms INTEGER, completed_at_ms INTEGER,
    payload_json TEXT, content_hash TEXT, captured_at_ms INTEGER
);
CREATE INDEX IF NOT EXISTS turns_by_source ON turns(provider, session_id, turn_id);
CREATE INDEX IF NOT EXISTS turns_by_start ON turns(started_at_ms);
CREATE TABLE IF NOT EXISTS exports(
    trace_uuid TEXT, exporter TEXT, exported_at_ms INTEGER, content_hash TEXT,
    PRIMARY KEY(trace_uuid, exporter)
);
CREATE TABLE IF NOT EXISTS opik_receipts(
    trace_uuid TEXT, endpoint TEXT, pending INTEGER NOT NULL, PRIMARY KEY(trace_uuid, endpoint)
);
CREATE TABLE IF NOT EXISTS export_failures(
    trace_uuid TEXT, exporter TEXT, target_key TEXT, failed_at_ms INTEGER,
    content_hash TEXT, error TEXT, permanent INTEGER,
    PRIMARY KEY(trace_uuid, exporter)
);
CREATE TABLE IF NOT EXISTS health(key TEXT PRIMARY KEY, value_json TEXT);
`

func prepareFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	// SQLite derives WAL and shared-memory permissions from the main file.
	// Set its mode before opening the database, including on first use.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err == nil {
		return file.Close()
	}
	if !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("spool is not a regular file: %s", path)
	}
	if info.Mode().Perm() != 0600 {
		return os.Chmod(path, 0600)
	}
	return nil
}

func Open(path string) (*Spool, error) {
	if err := prepareFile(path); err != nil {
		return nil, err
	}
	path, err := ResolvePath(path)
	if err != nil {
		return nil, err
	}
	// The first journal-mode transition and schema migrations require an
	// exclusive owner. Concurrent WAL upgrades can bypass busy_timeout.
	initLock, err := os.OpenFile(path+".init.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	defer func() { _ = initLock.Close() }()
	if err = syscall.Flock(int(initLock.Fd()), syscall.LOCK_EX); err != nil {
		return nil, fmt.Errorf("lock spool for initialization: %w", err)
	}
	s, err := connect(path, "_txlock=immediate")
	if err != nil {
		return nil, err
	}
	if err = s.initialize(); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("initialize spool: %w", err)
	}
	return s, nil
}

// OpenReadOnly inspects an existing spool without creating, migrating or
// changing permissions on the database.
func OpenReadOnly(path string) (*Spool, error) {
	resolved, err := ResolvePath(path)
	if err != nil {
		return nil, err
	}
	return connect(resolved, "mode=ro")
}

// ResolvePath identifies an existing spool without opening it. Daemon and
// exporter locks must share a location even when the database is a symlink.
func ResolvePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

func (s *Spool) Path() string { return s.path }

func connect(abs, query string) (*Spool, error) {
	// Configure every connection before Ping. A deferred read transaction
	// cannot upgrade a stale WAL snapshot after another hook commits.
	uri := url.URL{Scheme: "file", Path: abs, RawQuery: query + "&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err = db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect spool: %w", err)
	}
	return &Spool{db: db, path: abs}, nil
}

func (s *Spool) initialize() error {
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	// Each migration can resume safely if interrupted before its marker.
	for _, step := range []struct {
		key, version string
		run          func() error
	}{
		{"payload_format", "turn-v1", s.migrateLegacyPayloads},
		{"codex_trace_identity", "native-v1", s.migrateCodexTraceIDs},
		{"opik_retry_policy", "v1", s.migrateOpikRetries},
	} {
		version, err := s.GetHealth(step.key)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if version == strconv.Quote(step.version) {
			continue
		}
		if err = step.run(); err != nil {
			return fmt.Errorf("migrate %s: %w", step.key, err)
		}
		if err = s.SetHealth(step.key, step.version); err != nil {
			return err
		}
	}
	if err := s.ensureTurnSearch(); err != nil {
		return err
	}
	return s.ensureMetadataIndexes()
}

func (s *Spool) Close() error { return s.db.Close() }
