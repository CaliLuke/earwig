package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CaliLuke/earwig/internal/config"
	"github.com/CaliLuke/earwig/internal/normalizer"
	"github.com/CaliLuke/earwig/internal/provider"
	"github.com/CaliLuke/earwig/internal/spool"
)

func TestClaudeSweepReadsOnlyNewOrChangedSessions(t *testing.T) {
	dir := t.TempDir()
	workspace := filepath.Join(dir, "projects", "nested")
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	mtimePath := filepath.Join(dir, "mtime")
	logPath := filepath.Join(dir, "reads")
	helperPath := filepath.Join(dir, "claude-helper")
	if err := os.WriteFile(mtimePath, []byte("100\n"), 0600); err != nil {
		t.Fatal(err)
	}
	workspaceJSON, _ := json.Marshal(workspace)
	const sessionID = "0aaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	const outsideSessionID = "0fffffff-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	script := fmt.Sprintf(`#!/bin/sh
mtime=$(sed -n '1p' %q)
if [ "$1" = "list" ]; then
	if [ "$#" -ne 1 ]; then
		echo "list must enumerate globally" >&2
		exit 3
	fi
	printf '[{"id":"%s","cwd":%s,"last_modified":%%s},{"id":"%s","cwd":"/outside","last_modified":%%s}]\n' "$mtime" "$mtime"
  exit 0
fi
printf 'read\n' >> %q
printf '{"info":{"sessionId":"%s","cwd":%s,"createdAt":1,"lastModified":%%s},"messages":[]}\n' "$mtime"
`, mtimePath, sessionID, workspaceJSON, outsideSessionID, logPath, sessionID, workspaceJSON)
	if err := os.WriteFile(helperPath, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	s, err := spool.Open(filepath.Join(dir, "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sw := &Sweeper{Config: config.Config{WorkspaceRoots: []string{dir}, Claude: true, ClaudeHelper: helperPath}, Spool: s}

	for i := 0; i < 2; i++ {
		if err = sw.Sweep(context.Background(), SweepOptions{Provider: "claude"}); err != nil {
			t.Fatal(err)
		}
	}
	assertReadCount(t, logPath, 1)

	if err = os.WriteFile(mtimePath, []byte("101\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = sw.Sweep(context.Background(), SweepOptions{Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	assertReadCount(t, logPath, 2)

	// An explicit hook/session sweep bypasses mtime planning so an event cannot
	// be lost to provider timestamp granularity.
	if err = sw.Sweep(context.Background(), SweepOptions{Provider: "claude", Session: sessionID}); err != nil {
		t.Fatal(err)
	}
	assertReadCount(t, logPath, 3)
}

func assertReadCount(t *testing.T, path string, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		b, err := os.ReadFile(path)
		if err == nil {
			got := len(strings.Fields(string(b)))
			if got == want {
				return
			}
			if got > want {
				t.Fatalf("read count = %d, want %d", got, want)
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("read count did not reach %d", want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGapDetectionExemptsFirstSeenSession(t *testing.T) {
	s, err := spool.Open(filepath.Join(t.TempDir(), "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sw := &Sweeper{Spool: s}
	transcript := normalizer.Transcript{
		SchemaVersion: 1,
		Source:        "claude-code-agent-sdk",
		Session: map[string]any{
			"id":            "0aaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
			"created_at":    int64(1),
			"last_modified": int64(2),
			"compactions":   []any{map[string]any{"timestamp": "2026-01-01T00:00:00Z"}},
		},
	}
	if warning, gapErr := sw.gap(transcript); gapErr != nil || warning != "" {
		t.Fatal("pre-adoption compaction triggered a gap warning")
	}
	transcript.Session["compactions"] = []any{}
	lastSweep := time.Now().Add(-time.Minute)
	if _, err = s.UpsertTranscript(transcript, lastSweep); err != nil {
		t.Fatal(err)
	}
	transcript.Session["compactions"] = []any{map[string]any{"timestamp": time.Now().UTC().Format(time.RFC3339Nano)}}
	if warning, gapErr := sw.gap(transcript); gapErr != nil || warning == "" {
		t.Fatal("post-adoption compaction was not detected")
	}
}

type testReader struct {
	sessions []provider.Session
	read     func(provider.Session) (normalizer.Transcript, error)
}

func (r testReader) List(context.Context) ([]provider.Session, error) { return r.sessions, nil }
func (r testReader) Read(_ context.Context, session provider.Session) (normalizer.Transcript, error) {
	return r.read(session)
}

func TestCaptureIsolatesReadFailuresAndChecksReturnedWorkspace(t *testing.T) {
	dir := t.TempDir()
	s, err := spool.Open(filepath.Join(dir, "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sw := &Sweeper{Config: config.Config{WorkspaceRoots: []string{dir}}, Spool: s}
	readErr := errors.New("unreadable")
	reader := testReader{
		sessions: []provider.Session{
			{ID: "broken", CWD: dir},
			{ID: "changed", CWD: dir},
			{ID: "ok", CWD: dir},
		},
		read: func(session provider.Session) (normalizer.Transcript, error) {
			switch session.ID {
			case "broken":
				return normalizer.Transcript{}, readErr
			case "changed":
				session.CWD = filepath.Dir(dir)
			}
			return normalizer.Transcript{Source: normalizer.SourceCodex, Session: map[string]any{
				"id": session.ID, "cwd": session.CWD,
			}}, nil
		},
	}
	err = sw.captureSessions(t.Context(), normalizer.SourceCodex, reader, "")
	if !errors.Is(err, readErr) || !strings.Contains(err.Error(), "unexpected identity or workspace") {
		t.Fatalf("expected both failures, got %v", err)
	}
	for _, session := range reader.sessions {
		_, found, err := s.Session(normalizer.SourceCodex, session.ID)
		if err != nil || found != (session.ID == "ok") {
			t.Fatalf("%s checkpoint found=%v: %v", session.ID, found, err)
		}
	}
}

func TestDirectClaudeSweepHonorsWorkspaceRoots(t *testing.T) {
	s, err := spool.Open(filepath.Join(t.TempDir(), "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sw := &Sweeper{Config: config.Config{Claude: true, WorkspaceRoots: []string{"/allowed"}, ClaudeHelper: "/must-not-run"}, Spool: s}
	if err = sw.Sweep(context.Background(), SweepOptions{Provider: "claude", Session: "0aaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", CWD: "/outside"}); err != nil {
		t.Fatal(err)
	}
	total, _, err := s.Stats()
	if err != nil || total != 0 {
		t.Fatalf("outside workspace captured: %d, %v", total, err)
	}
}

func TestSessionSweepCannotClearProviderFailure(t *testing.T) {
	dir := t.TempDir()
	store, err := spool.Open(filepath.Join(dir, "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	helper := filepath.Join(dir, "reader")
	sw := Sweeper{Config: config.Config{Claude: true, WorkspaceRoots: []string{"/allowed"}, ClaudeHelper: helper}, Spool: store}
	failure := sw.Sweep(t.Context(), SweepOptions{})
	if !errors.Is(failure, os.ErrNotExist) {
		t.Fatalf("expected missing helper: %v", failure)
	}
	const script = `#!/bin/sh
if [ "$1" = list ]; then echo '[]'; exit 0; fi
printf '{"info":{"sessionId":"%s","cwd":"/allowed"},"messages":[]}\n' "$2"
`
	if err = os.WriteFile(helper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	const id = "0aaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	for _, cwd := range []string{"/outside", "/allowed"} {
		if err = sw.Sweep(t.Context(), SweepOptions{Provider: "claude", Session: id, CWD: cwd}); err != nil {
			t.Fatal(err)
		}
		if _, found, readErr := store.Session(normalizer.SourceClaude, id); readErr != nil || found != (cwd == "/allowed") {
			t.Fatalf("%s checkpoint found=%t: %v", cwd, found, readErr)
		}
		for _, key := range []string{"last_sweep_error", "claude_error"} {
			if got, readErr := store.HealthString(key); readErr != nil || got != failure.Error() {
				t.Fatalf("%s hook changed %s to %q: %v", cwd, key, got, readErr)
			}
		}
		if got, readErr := store.HealthString("last_sweep_success"); readErr != nil || got != "" {
			t.Fatalf("%s hook recorded success %q: %v", cwd, got, readErr)
		}
	}
	if err = sw.Sweep(t.Context(), SweepOptions{Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	if got, err := CaptureError(store, sw.Config); err != nil || got != "" {
		t.Fatalf("provider recovery left %q: %v", got, err)
	}
}

func TestCodexSweepResumesAfterChildExit(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("HOME", dir)
	const script = `#!/bin/sh
set -eu
read -r initialize
echo '{"id":1,"result":{}}'
read -r initialized
read -r request
if [ ! -e first-run ]; then
  echo yes > first-run
  echo '{"id":2,"result":{"data":[{"id":"broken-1","cwd":"/work"},{"id":"thread-2","cwd":"/work"}]}}'
  read -r request
  exit 1
fi
echo '{"id":2,"result":{"thread":{"id":"thread-2","cwd":"/work"}}}'
read -r turns
echo '{"id":3,"result":{"data":[]}}'
`
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	store, err := spool.Open(filepath.Join(dir, "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sw := Sweeper{Config: config.Config{WorkspaceRoots: []string{"/work"}, Codex: true}, Spool: store}
	if err = sw.Sweep(t.Context(), SweepOptions{}); !errors.Is(err, provider.ErrCodexTransport) {
		t.Fatalf("missing child failure: %v", err)
	}
	if _, found, err := store.Session(normalizer.SourceCodex, "thread-2"); err != nil || !found {
		t.Fatalf("next thread not captured: found=%t err=%v", found, err)
	}
}

func TestContendedAutomaticExportPreservesHealth(t *testing.T) {
	store, err := spool.Open(filepath.Join(t.TempDir(), "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	release, err := store.LockExports()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	const key = "exporter_jsondir_behind"
	if err = store.SetHealth(key, "original failure"); err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	sw := Sweeper{Spool: store, Config: config.Config{JSONDir: t.TempDir()}, Log: log.New(&logs, "", 0)}
	if err = sw.Sweep(t.Context(), SweepOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, readErr := store.HealthString(key); readErr != nil || got != "original failure" || logs.Len() != 0 {
		t.Fatalf("health=%q err=%v logs=%s", got, readErr, logs.String())
	}
}

func TestExportDeadlineDoesNotFailCapture(t *testing.T) {
	dir := t.TempDir()
	store, err := spool.Open(filepath.Join(dir, "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const session = `{"type":"session","id":"019fb35e-cd1f-72c1-b95f-f265043655ec","cwd":"/work"}
{"type":"message","id":"answer","parentId":null,"message":{"role":"assistant","stopReason":"stop","content":[]}}
`
	if err = os.WriteFile(filepath.Join(dir, "session.jsonl"), []byte(session), 0600); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release)
	sw := Sweeper{Spool: store, Config: config.Config{
		WorkspaceRoots: []string{"/work"}, OMP: true, OMPSessionsPath: dir, OpikURL: server.URL,
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	if err = sw.Sweep(ctx, SweepOptions{}); err != nil {
		t.Fatalf("export deadline failed capture: %v", err)
	}
	if pending, readErr := store.PendingCount("opik"); readErr != nil || pending != 1 {
		t.Fatalf("pending Opik turns = %d, %v", pending, readErr)
	}
	if got, readErr := CaptureError(store, sw.Config); readErr != nil || got != "" {
		t.Fatalf("capture health = %q, %v", got, readErr)
	}
	if got, readErr := store.HealthString("exporter_opik_behind"); readErr != nil || !strings.Contains(got, context.DeadlineExceeded.Error()) {
		t.Fatalf("export health = %q, %v", got, readErr)
	}
}
