package spool

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestListSessionsOrdersFiltersCountsAndNormalizesActivity(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	for _, values := range [][]any{
		{"codex-app-server", "codex-new", "/workspace/new", "Ship new CLI", 1785428000, 3100, 0, 0},
		{"claude-code-agent-sdk", "claude-gap", "/workspace/gap", "Investigate capture gap", 1785427000000, 2100, 1, 1},
		{"codex-app-server", "codex-old", "/workspace/old", "Oldest title", 1785426000, 1100, 0, 0},
	} {
		if _, err = s.db.Exec(`
			INSERT INTO sessions(
				provider, session_id, cwd, summary, last_modified_ms,
				last_swept_ms, compaction_count, gap_warned
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?)
		`, values...); err != nil {
			t.Fatal(err)
		}
	}
	for _, values := range [][]any{
		{"trace-new-1", "codex-app-server", "codex-new", "turn-1", "completed", 1, 2, `{}`, "a", 5000},
		{"trace-new-2", "codex-app-server", "codex-new", "turn-2", "completed", 3, 4, `{}`, "b", 6000},
		{"trace-gap", "claude-code-agent-sdk", "claude-gap", "turn-1", "completed", 1, 2, `{}`, "c", 4000},
	} {
		if _, err = s.db.Exec(`INSERT INTO turns VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, values...); err != nil {
			t.Fatal(err)
		}
	}

	got, stats, err := s.ListSessions(SessionFilter{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Total != 3 || stats.GapWarnings != 1 || len(got) != 2 {
		t.Fatalf("stats=%#v sessions=%d: %#v", stats, len(got), got)
	}
	if got[0].SessionID != "codex-new" || got[0].Turns != 2 ||
		got[0].LastActivityMS != 1785428000000 || got[0].LastCapturedMS != 6000 {
		t.Fatalf("newest session: %#v", got[0])
	}
	if got[1].SessionID != "claude-gap" || !got[1].HasGapWarning || got[1].Compactions != 1 {
		t.Fatalf("gap session: %#v", got[1])
	}

	got, stats, err = s.ListSessions(SessionFilter{
		Provider:        "claude-code-agent-sdk",
		Project:         "gap",
		Search:          "CAPTURE",
		GapWarningsOnly: true,
		Limit:           20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Total != 1 || stats.GapWarnings != 1 || len(got) != 1 || got[0].SessionID != "claude-gap" {
		t.Fatalf("filtered sessions stats=%#v: %#v", stats, got)
	}

	got, stats, err = s.ListSessions(SessionFilter{Project: "/workspace/new", Limit: 20})
	if err != nil || stats.Total != 1 || got[0].SessionID != "codex-new" {
		t.Fatalf("full project path stats=%#v sessions=%#v err=%v", stats, got, err)
	}
}

func TestFindSessionResolvesExactAndUniquePrefixes(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, id := range []string{"019fabcd-one", "019fabcd-two", "claude-unique"} {
		if _, err = s.db.Exec(`
			INSERT INTO sessions(provider, session_id, cwd, summary, last_modified_ms, last_swept_ms)
			VALUES('codex-app-server', ?, '/workspace/project', ?, 1785428000, 1785429000000)
		`, id, id+" title"); err != nil {
			t.Fatal(err)
		}
	}

	session, err := s.FindSession("claude-u")
	if err != nil || session.SessionID != "claude-unique" {
		t.Fatalf("unique lookup: %#v, %v", session, err)
	}
	session, err = s.FindSession("019fabcd-one")
	if err != nil || session.SessionID != "019fabcd-one" || session.IDPrefix != "019fabcd-o" {
		t.Fatalf("exact lookup: %#v, %v", session, err)
	}
	if _, err = s.FindSession("019fabcd"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous lookup error: %v", err)
	}
	if _, err = s.FindSession("missing"); err == nil || !strings.Contains(err.Error(), "no captured session") {
		t.Fatalf("missing lookup error: %v", err)
	}
}

func TestListSessionsRejectsUnsafeLimit(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, _, err = s.ListSessions(SessionFilter{}); err == nil {
		t.Fatal("zero limit accepted")
	}
	if _, _, err = s.ListSessions(SessionFilter{Limit: 1001}); err == nil {
		t.Fatal("oversized limit accepted")
	}
	if _, _, err = s.ListSessions(SessionFilter{Limit: 20, MinTurns: -1}); err == nil {
		t.Fatal("negative minimum turns accepted")
	}
}

func TestSessionTimestampNormalizesCodexUnixSeconds(t *testing.T) {
	const seconds = int64(1785428633)
	if got := sessionTimestamp("codex-app-server", seconds); got != seconds*1000 {
		t.Fatalf("Codex timestamp = %d", got)
	}
	if got := sessionTimestamp("claude-code-agent-sdk", seconds); got != seconds {
		t.Fatalf("Claude timestamp changed to %d", got)
	}
}

func TestAcknowledgeGapWarnings(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, id := range []string{"session-one", "session-two"} {
		if _, err = s.db.Exec(`INSERT INTO sessions(provider,session_id,gap_warned) VALUES('claude-code-agent-sdk',?,1)`, id); err != nil {
			t.Fatal(err)
		}
	}

	changed, err := s.AcknowledgeGapWarning("claude-code-agent-sdk", "session-one")
	if err != nil || !changed {
		t.Fatalf("selective acknowledgement: changed=%v err=%v", changed, err)
	}
	changed, err = s.AcknowledgeGapWarning("claude-code-agent-sdk", "session-one")
	if err != nil || changed {
		t.Fatalf("repeated acknowledgement: changed=%v err=%v", changed, err)
	}
	count, err := s.AcknowledgeAllGapWarnings()
	if err != nil || count != 1 {
		t.Fatalf("all acknowledgements: count=%d err=%v", count, err)
	}
	stats, err := s.SessionStats()
	if err != nil || stats.GapWarnings != 0 {
		t.Fatalf("session stats: %#v err=%v", stats, err)
	}
}

func TestListSessionsFiltersMinimumTurnsAndIndexedContent(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, id := range []string{"session-with-content", "empty-session"} {
		if _, err = s.db.Exec(`INSERT INTO sessions(provider,session_id,cwd,summary,last_modified_ms) VALUES('codex-app-server',?,'/work/project','ordinary title',1)`, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.db.Exec(`
		INSERT INTO turns(trace_uuid,provider,session_id,turn_id,turn_status,started_at_ms,completed_at_ms,payload_json,content_hash,captured_at_ms)
		VALUES('trace-search','codex-app-server','session-with-content','turn-search','completed',1,2,'{"turn":{"user_messages":[{"content":"permission denied 字句"}]}}','one',3)
	`); err != nil {
		t.Fatal(err)
	}

	got, stats, err := s.ListSessions(SessionFilter{MinTurns: 1, Limit: 20})
	if err != nil || stats.Total != 1 || len(got) != 1 || got[0].SessionID != "session-with-content" {
		t.Fatalf("minimum turns: stats=%#v sessions=%#v err=%v", stats, got, err)
	}
	got, stats, err = s.ListSessions(SessionFilter{Search: "permission denied", Limit: 20})
	if err != nil || stats.Total != 1 || len(got) != 1 || got[0].SessionID != "session-with-content" {
		t.Fatalf("indexed search: stats=%#v sessions=%#v err=%v", stats, got, err)
	}

	got, stats, err = s.ListSessions(SessionFilter{Search: "字句", Limit: 20})
	if err != nil || stats.Total != 1 || len(got) != 1 || got[0].SessionID != "session-with-content" {
		t.Fatalf("short literal search: stats=%#v sessions=%#v err=%v", stats, got, err)
	}

	if _, err = s.db.Exec(`UPDATE turns SET payload_json='{"turn":{"final_answer":"network recovered"}}',content_hash='two' WHERE trace_uuid='trace-search'`); err != nil {
		t.Fatal(err)
	}
	got, stats, err = s.ListSessions(SessionFilter{Search: "permission denied", Limit: 20})
	if err != nil || stats.Total != 0 || len(got) != 0 {
		t.Fatalf("stale indexed search: stats=%#v sessions=%#v err=%v", stats, got, err)
	}
	got, stats, err = s.ListSessions(SessionFilter{Search: "network recovered", Limit: 20})
	if err != nil || stats.Total != 1 || len(got) != 1 {
		t.Fatalf("updated indexed search: stats=%#v sessions=%#v err=%v", stats, got, err)
	}

	if _, err = s.db.Exec(`DELETE FROM turns WHERE trace_uuid='trace-search'`); err != nil {
		t.Fatal(err)
	}
	got, stats, err = s.ListSessions(SessionFilter{Search: "network recovered", Limit: 20})
	if err != nil || stats.Total != 0 || len(got) != 0 {
		t.Fatalf("deleted indexed search: stats=%#v sessions=%#v err=%v", stats, got, err)
	}
}

func TestSearchFindsLegacyContentWithoutStartupBackfill(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err = s.db.Exec(`
		DROP TRIGGER turn_search_insert;
		DROP TRIGGER turn_search_delete;
		DROP TRIGGER turn_search_update;
		DROP TABLE turn_search;
		INSERT INTO sessions(provider,session_id,cwd,summary,last_modified_ms)
		VALUES('codex-app-server','legacy-session','/work/project','ordinary title',1);
		INSERT INTO turns(trace_uuid,provider,session_id,turn_id,turn_status,started_at_ms,completed_at_ms,payload_json,content_hash,captured_at_ms)
		VALUES('legacy-trace','codex-app-server','legacy-session','legacy-turn','completed',1,2,'{"turn":{"final_answer":"legacy searchable phrase"}}','legacy-hash',3);
	`); err != nil {
		t.Fatal(err)
	}
	if err = s.ensureTurnSearch(); err != nil {
		t.Fatal(err)
	}
	var indexed int
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM turn_search`).Scan(&indexed); err != nil {
		t.Fatal(err)
	}
	if indexed != 0 {
		t.Fatalf("startup backfilled %d legacy turns", indexed)
	}
	got, stats, err := s.ListSessions(SessionFilter{Search: "legacy searchable phrase", Limit: 20})
	if err != nil || stats.Total != 1 || len(got) != 1 || got[0].SessionID != "legacy-session" {
		t.Fatalf("legacy search: stats=%#v sessions=%#v err=%v", stats, got, err)
	}
}
