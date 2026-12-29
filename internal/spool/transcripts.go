package spool

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/CaliLuke/earwig/internal/normalizer"
)

type SessionState struct {
	LastSweptMS     int64
	CompactionCount int
	GapWarned       bool
}

func hash(b []byte) string { x := sha256.Sum256(b); return hex.EncodeToString(x[:]) }

const upsertTurn = `
INSERT INTO turns(trace_uuid, provider, session_id, turn_id, turn_status,
    started_at_ms, completed_at_ms, payload_json, content_hash, captured_at_ms)
VALUES(?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(trace_uuid) DO UPDATE SET
    provider=excluded.provider, session_id=excluded.session_id,
    turn_id=excluded.turn_id, turn_status=excluded.turn_status,
    started_at_ms=excluded.started_at_ms, completed_at_ms=excluded.completed_at_ms,
    payload_json=excluded.payload_json, content_hash=excluded.content_hash,
    captured_at_ms=excluded.captured_at_ms`

const upsertSession = `
INSERT INTO sessions(provider, session_id, cwd, summary, last_modified_ms,
    last_swept_ms, compaction_count, gap_warned)
VALUES(?,?,?,?,?,?,?,?)
ON CONFLICT(provider, session_id) DO UPDATE SET
    cwd=excluded.cwd, summary=excluded.summary,
    last_modified_ms=excluded.last_modified_ms,
    last_swept_ms=excluded.last_swept_ms,
    compaction_count=excluded.compaction_count,
    gap_warned=MAX(sessions.gap_warned, excluded.gap_warned)
WHERE excluded.last_swept_ms >= COALESCE(sessions.last_swept_ms,0)`

func (s *Spool) UpsertTranscript(t normalizer.Transcript, now time.Time) (int, error) {
	return s.UpsertTranscriptWithGap(t, now, false)
}

// UpsertTranscriptWithGap commits the session checkpoint, sticky gap warning,
// and changed turns together. Failed writes leave the whole session retryable.
func (s *Spool) UpsertTranscriptWithGap(t normalizer.Transcript, now time.Time, gapped bool) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	// A slow hook can finish after the daemon captured the same session.
	// Keep turns only the older read saw (e.g. before compaction), but do
	// not let it replace a more recent version or roll back the checkpoint.
	stmt, err := tx.Prepare(upsertTurn + `
 WHERE (turns.content_hash <> excluded.content_hash
     OR turns.started_at_ms IS NOT excluded.started_at_ms
     OR turns.completed_at_ms IS NOT excluded.completed_at_ms)
 AND excluded.captured_at_ms >= COALESCE(turns.captured_at_ms,0) AND ?`)
	if err != nil {
		return 0, err
	}
	defer func() { _ = stmt.Close() }()
	sid, _ := t.Session["id"].(string)
	compactions, _ := t.Session["compactions"].([]any)
	checkpoint, err := tx.Exec(upsertSession, t.Source, sid, t.Session["cwd"], sessionSummary(t.Session),
		sessionLastModified(t), now.UnixMilli(), len(compactions), gapped)
	if err != nil {
		return 0, err
	}
	// An unchanged resweep advances the session clock but leaves individual
	// captured_at timestamps untouched. A late read may only add missing rows.
	fresh, err := checkpoint.RowsAffected()
	if err != nil {
		return 0, err
	}
	fallback := normalizer.TimestampMS(t.Session["created_at"], 0)
	payload := TurnPayload{SchemaVersion: t.SchemaVersion, Source: t.Source, Capture: t.Capture, Session: sessionHeader(t.Session)}
	var changed int64
	for _, turn := range t.Turns {
		if turn.Status != "completed" && turn.Status != "failed" {
			continue
		}
		payload.Turn = turn
		b, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			return 0, marshalErr
		}
		id, idErr := captureID(tx, t.Source, sid, turn, fallback)
		if idErr != nil {
			return 0, idErr
		}
		result, writeErr := stmt.Exec(id, t.Source, sid, turn.ID, turn.Status,
			normalizer.TimestampMS(turn.StartedAt, 0), normalizer.TimestampMS(turn.CompletedAt, 0),
			string(b), hash(b), now.UnixMilli(), fresh > 0)
		if writeErr != nil {
			return 0, writeErr
		}
		n, countErr := result.RowsAffected()
		if countErr != nil {
			return 0, countErr
		}
		changed += n
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return int(changed), nil
}

// StoreRow persists a fully formed row whose canonical identity is already known.
func (s *Spool) StoreRow(row Row) error {
	_, err := s.db.Exec(upsertTurn, row.TraceUUID, row.Provider, row.SessionID, row.TurnID,
		row.Status, row.StartedMS, row.CompletedMS, row.Payload, row.Hash, row.CapturedMS)
	return err
}

const turnColumns = `t.trace_uuid, t.provider, t.session_id, t.turn_id, t.turn_status,
    t.started_at_ms, t.completed_at_ms, t.payload_json, t.content_hash, t.captured_at_ms`

func (r *Row) scan(src rowScanner) error {
	return src.Scan(&r.TraceUUID, &r.Provider, &r.SessionID, &r.TurnID, &r.Status,
		&r.StartedMS, &r.CompletedMS, &r.Payload, &r.Hash, &r.CapturedMS)
}

func (s *Spool) Turn(traceID string) (Row, bool, error) {
	var row Row
	err := row.scan(s.db.QueryRow("SELECT "+turnColumns+" FROM turns t WHERE t.trace_uuid=?", traceID))
	if errors.Is(err, sql.ErrNoRows) {
		return Row{}, false, nil
	}
	return row, err == nil, err
}

// Older captures used Unix seconds for Codex and the session fallback for
// timestamps without a zone. Preserve those trace IDs when correcting times.
func captureID(tx *sql.Tx, source, sessionID string, turn normalizer.Turn, fallback int64) (string, error) {
	id := traceID(source, sessionID, turn, fallback)
	if source == normalizer.SourceCodex {
		if id == turn.ID {
			return id, nil
		}
	} else if stamp, ok := turn.StartedAt.(string); ok {
		// The common RFC3339 case already used the same timestamp.
		if _, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
			return id, nil
		}
	}
	var previous string
	err := tx.QueryRow(`SELECT trace_uuid FROM turns
		WHERE provider=? AND session_id=? AND turn_id=? ORDER BY captured_at_ms DESC LIMIT 1`,
		source, sessionID, turn.ID).Scan(&previous)
	if errors.Is(err, sql.ErrNoRows) {
		return id, nil
	}
	return previous, err
}

func traceID(source, sessionID string, turn normalizer.Turn, fallback int64) string {
	if source == normalizer.SourceCodex {
		if native, ok := nativeCodexTraceID(turn.ID); ok {
			return native
		}
	}
	provider := map[string]string{normalizer.SourceClaude: "claude-code", normalizer.SourceCodex: "codex", normalizer.SourceOMP: "omp"}[source]
	return normalizer.TraceID(provider, sessionID, turn, fallback)
}

func nativeCodexTraceID(id string) (string, bool) {
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.Version() != 7 || parsed.Variant() != uuid.RFC4122 {
		return "", false
	}
	return parsed.String(), true
}

func sessionHeader(session map[string]any) map[string]any {
	header := map[string]any{}
	for _, key := range []string{"id", "session_id", "cwd", "created_at", "forked_from_id", "parent_thread_id"} {
		if value, ok := session[key]; ok {
			header[key] = value
		}
	}
	return header
}

func sessionSummary(session map[string]any) any {
	if v, ok := session["summary"]; ok {
		return v
	}
	return session["name"]
}

func sessionLastModified(t normalizer.Transcript) int64 {
	if t.Source == normalizer.SourceCodex {
		return sessionTimestamp(t.Source, t.Session["updated_at"])
	}
	return normalizer.TimestampMS(t.Session["last_modified"], 0)
}

// SessionNeedsSweep skips unchanged sessions once the provider timestamp
// can reliably distinguish the next update.
func (s *Spool) SessionNeedsSweep(provider, sessionID string, lastModified any) (bool, error) {
	candidate := sessionTimestamp(provider, lastModified)
	if candidate <= 0 {
		return true, nil
	}
	var stored, swept int64
	err := s.db.QueryRow(`SELECT COALESCE(last_modified_ms,0), COALESCE(last_swept_ms,0) FROM sessions WHERE provider=? AND session_id=?`, provider, sessionID).Scan(&stored, &swept)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// A Codex read can observe an in-progress turn in the same timestamp
	// bucket as its completion. Recheck until a read starts past that second.
	return candidate > stored || (provider == normalizer.SourceCodex &&
		candidate == stored && swept/1000 <= candidate/1000), nil
}

func sessionTimestamp(provider string, value any) int64 {
	if provider == normalizer.SourceCodex {
		value = normalizer.CodexTime(value)
	}
	return normalizer.TimestampMS(value, 0)
}

func (s *Spool) Session(provider, sessionID string) (SessionState, bool, error) {
	var state SessionState
	var gapWarned int
	err := s.db.QueryRow(`SELECT last_swept_ms,compaction_count,gap_warned FROM sessions WHERE provider=? AND session_id=?`, provider, sessionID).Scan(&state.LastSweptMS, &state.CompactionCount, &gapWarned)
	if errors.Is(err, sql.ErrNoRows) {
		return SessionState{}, false, nil
	}
	state.GapWarned = gapWarned != 0
	return state, err == nil, err
}
