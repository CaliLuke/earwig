package spool

import (
	"encoding/json"

	"github.com/CaliLuke/earwig/internal/normalizer"
)

// migrateLegacyPayloads rewrites rows created before per-turn envelopes were
// introduced. It operates in small batches because the legacy representation
// may contain a multi-megabyte transcript in every row.
func (s *Spool) migrateLegacyPayloads() error {
	type migration struct {
		id, payload, hash string
	}
	for {
		batch, err := func() ([]migration, error) {
			rows, queryErr := s.db.Query(`SELECT trace_uuid,payload_json FROM turns WHERE payload_json LIKE '{"transcript":%' LIMIT 50`)
			if queryErr != nil {
				return nil, queryErr
			}
			defer func() { _ = rows.Close() }()
			batch := []migration{}
			for rows.Next() {
				var id, legacyJSON string
				if scanErr := rows.Scan(&id, &legacyJSON); scanErr != nil {
					return nil, scanErr
				}
				var legacy struct {
					Transcript normalizer.Transcript `json:"transcript"`
					Turn       normalizer.Turn       `json:"turn"`
				}
				if unmarshalErr := json.Unmarshal([]byte(legacyJSON), &legacy); unmarshalErr != nil {
					return nil, unmarshalErr
				}
				payload := TurnPayload{SchemaVersion: legacy.Transcript.SchemaVersion, Source: legacy.Transcript.Source, Capture: legacy.Transcript.Capture, Session: sessionHeader(legacy.Transcript.Session), Turn: legacy.Turn}
				b, marshalErr := json.Marshal(payload)
				if marshalErr != nil {
					return nil, marshalErr
				}
				batch = append(batch, migration{id: id, payload: string(b), hash: hash(b)})
			}
			return batch, rows.Err()
		}()
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		for _, item := range batch {
			if _, err = tx.Exec(`UPDATE turns SET payload_json=?,content_hash=?
				WHERE trace_uuid=? AND payload_json LIKE '{"transcript":%'`, item.payload, item.hash, item.id); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
		if err = tx.Commit(); err != nil {
			return err
		}
	}
}

// migrateCodexTraceIDs converges rows captured by early Earwig versions with
// Earwig's native Codex turn UUID policy. Claude IDs remain deterministic
// UUIDv7 values because its native message IDs are UUIDv4.
func (s *Spool) migrateCodexTraceIDs() error {
	type change struct{ oldID, newID string }
	changes, err := func() ([]change, error) {
		rows, queryErr := s.db.Query(`SELECT trace_uuid,COALESCE(NULLIF(turn_id,''),json_extract(payload_json,'$.turn.id'))
		FROM turns WHERE provider=?`, normalizer.SourceCodex)
		if queryErr != nil {
			return nil, queryErr
		}
		defer func() { _ = rows.Close() }()
		changes := []change{}
		for rows.Next() {
			var oldID, turnID string
			if scanErr := rows.Scan(&oldID, &turnID); scanErr != nil {
				return nil, scanErr
			}
			if native, ok := nativeCodexTraceID(turnID); ok && native != oldID {
				changes = append(changes, change{oldID: oldID, newID: native})
			}
		}
		return changes, rows.Err()
	}()
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, item := range changes {
		// The old deterministic UUID may already exist remotely; do not carry its
		// export checkpoint to the native UUID. The renamed row must be exported
		// once under its compatibility identity.
		if _, err = tx.Exec(`DELETE FROM exports WHERE trace_uuid=?`, item.oldID); err != nil {
			return err
		}
		if _, err = tx.Exec(`DELETE FROM export_failures WHERE trace_uuid=?`, item.oldID); err != nil {
			return err
		}
		// When both IDs exist, keep the native row and its checkpoints.
		if _, err = tx.Exec(`UPDATE OR IGNORE turns SET trace_uuid=? WHERE trace_uuid=?`, item.newID, item.oldID); err != nil {
			return err
		}
		if _, err = tx.Exec(`DELETE FROM turns WHERE trace_uuid=?`, item.oldID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Older builds quarantined every HTTP 4xx, including target outages. Release
// only those legacy diagnostics that are now retryable. Repeating this update
// after an interrupted migration is harmless. Replace legacy remote response
// bodies before status or retries can reproduce them. Pending counts remain
// authoritative until the next drain refreshes the exporter diagnostic.
func (s *Spool) migrateOpikRetries() error {
	_, err := s.db.Exec(`UPDATE export_failures SET permanent=0
		WHERE exporter='opik' AND permanent=1 AND error GLOB 'Opik export: HTTP 4[0-9][0-9]:*'
		AND substr(error,19,3) NOT IN ('400','413','415','422');
		UPDATE export_failures SET error=CASE
			WHEN error GLOB 'Opik export: HTTP [0-9][0-9][0-9]*' THEN substr(error,1,21)
			WHEN error GLOB 'Opik trace * belongs to a different project*' THEN 'Opik trace belongs to a different project, check opik_project'
			ELSE 'previous Opik delivery failed' END
		WHERE exporter='opik';
		DELETE FROM health WHERE key='exporter_opik_behind'`)
	return err
}
