package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/CaliLuke/earwig/internal/config"
	"github.com/CaliLuke/earwig/internal/spool"
)

const fixtureSessionID = "0aaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"

func setupClaudeFixture(t *testing.T, root string) (workspace, sessionPath, wrapper, readLog string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture project-key encoding is Unix-specific")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(repoRoot, "helpers", "claude-reader", "index.mjs")
	if _, err = os.Stat(filepath.Join(repoRoot, "helpers", "claude-reader", "node_modules")); err != nil {
		t.Fatalf("pinned helper dependencies are required: %v", err)
	}
	workspace = filepath.Join(root, "workspace")
	if err = os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	workspace, err = filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Join(root, "claude-config")
	projectKey := regexp.MustCompile("[^a-zA-Z0-9]").ReplaceAllString(workspace, "-")
	projectDir := filepath.Join(configDir, "projects", projectKey)
	if err = os.MkdirAll(projectDir, 0700); err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile(filepath.Join(repoRoot, "testdata", "provider", "claude-session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	fixture = []byte(strings.ReplaceAll(string(fixture), "__WORKSPACE__", workspace))
	sessionPath = filepath.Join(projectDir, fixtureSessionID+".jsonl")
	if err = os.WriteFile(sessionPath, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	readLog = filepath.Join(root, "reads.log")
	wrapper = filepath.Join(root, "claude-reader-wrapper")
	wrapperBody := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = read ]; then printf 'read\\n' >> %q; fi\nexec node %q \"$@\"\n", readLog, helper)
	if err = os.WriteFile(wrapper, []byte(wrapperBody), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)

	return workspace, sessionPath, wrapper, readLog
}

func TestHermeticClaudeSDKEndToEnd(t *testing.T) {
	root := t.TempDir()
	workspace, sessionPath, wrapper, readLog := setupClaudeFixture(t, root)
	spoolPath := filepath.Join(root, "spool.sqlite")
	s, err := spool.Open(spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	exportDir := filepath.Join(root, "json")
	var sweepLog bytes.Buffer
	sweeper := &Sweeper{Config: config.Config{WorkspaceRoots: []string{workspace}, Claude: true, ClaudeHelper: wrapper, JSONDir: exportDir}, Spool: s, Log: log.New(&sweepLog, "", 0)}
	sweep := func(reads, compactions, warnings int) int64 {
		t.Helper()
		if err := sweeper.Sweep(t.Context(), SweepOptions{Provider: "claude"}); err != nil {
			t.Fatal(err)
		}
		assertReadCount(t, readLog, reads)
		state, found, err := s.Session("claude-code-agent-sdk", fixtureSessionID)
		if err != nil || !found || state.CompactionCount != compactions || state.GapWarned != (warnings > 0) {
			t.Fatalf("session state = %#v, found=%v, err=%v", state, found, err)
		}
		if count := strings.Count(sweepLog.String(), "GAP WARNING"); count != warnings {
			t.Fatalf("got %d gap warnings, want %d: %s", count, warnings, sweepLog.String())
		}
		return state.LastSweptMS
	}
	sweep(1, 1, 0)
	assertCapturedTurns(t, s, exportDir)
	adoptedAt := sweep(1, 1, 0) // An unchanged listing must not trigger another read.
	appendCompaction(t, sessionPath, workspace, adoptedAt)
	for reads := 2; reads <= 3; reads++ {
		future := time.Now().Add(time.Duration(reads) * time.Second)
		if err := os.Chtimes(sessionPath, future, future); err != nil {
			t.Fatal(err)
		}
		sweep(reads, 2, 1) // The same marker must never warn twice.
	}
}

func assertCapturedTurns(t *testing.T, s *spool.Spool, exportDir string) {
	t.Helper()
	turnCount, _, err := s.Stats()
	if err != nil || turnCount != 2 {
		t.Fatalf("completed/failed turn count = %d, %v", turnCount, err)
	}
	rows, err := s.Pending("inspection", 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("inspection rows = %d, %v", len(rows), err)
	}
	var first spool.TurnPayload
	if err = json.Unmarshal([]byte(rows[0].Payload), &first); err != nil {
		t.Fatal(err)
	}
	if first.Turn.Status != "completed" || len(first.Turn.Trajectory) == 0 {
		t.Fatalf("expected completed tool turn: %#v", first.Turn)
	}
	input, _ := first.Turn.Trajectory[0]["input"].(map[string]any)
	if input["command"] != "API_TOKEN=[REDACTED] echo ok" {
		t.Fatalf("first turn lost status/redaction: %#v", first.Turn)
	}
	if len(first.Turn.FollowingUserMessages) != 1 {
		t.Fatalf("redirect linkage missing: %#v", first.Turn.FollowingUserMessages)
	}
	for _, row := range rows {
		data, readErr := os.ReadFile(filepath.Join(exportDir, row.Provider, row.SessionID, row.TraceUUID+".json"))
		if readErr != nil || strings.TrimSpace(string(data)) != row.Payload {
			t.Fatalf("export of %s differs from spool: %v", row.TraceUUID, readErr)
		}
	}
}

func appendCompaction(t *testing.T, sessionPath, workspace string, adoptedAtMS int64) {
	t.Helper()
	compactedAt := time.UnixMilli(adoptedAtMS + 1).UTC().Format(time.RFC3339Nano)
	compactionEntry, err := json.Marshal(map[string]any{
		"type": "user", "uuid": "99999999-9999-4999-8999-999999999999", "parentUuid": "88888888-8888-4888-8888-888888888888", "sessionId": fixtureSessionID, "timestamp": compactedAt, "cwd": workspace, "gitBranch": "main", "version": "1.0.0", "userType": "external", "isSidechain": false,
		"message": map[string]any{"role": "user", "content": "This session is being continued from a previous conversation. New summary."},
	})
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(sessionPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.Write(append(compactionEntry, '\n')); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
}
