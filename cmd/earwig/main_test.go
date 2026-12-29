package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CaliLuke/earwig/internal/spool"
)

func fixture(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	path := filepath.Join(home, "config.toml")
	t.Setenv("EARWIG_CONFIG", path)
	if err := os.WriteFile(path, []byte("codex=false\nomp=false\nclaude_helper=\"missing\"\nspool_path=\"state/db\"\njsondir=\"auto\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(home, "state", "db")
}

func invoke(args ...string) (int, string) {
	var output bytes.Buffer
	code := runCLI(args, strings.NewReader(""), &output, &output)
	return code, output.String()
}

func TestDispatchBeforeSpool(t *testing.T) {
	path := fixture(t)
	for _, tc := range []struct {
		args    string
		success bool
	}{
		{"version", true},
		{"--help", true},
		{"install", true},
		{"hooks install", true},
		{"hooks remove", true},
		{"bogus", false},
		{"stop", false},
		{"prune --older-than 1h unexpected", false},
		{"sweep --session abcdefgh", false},
		{"sweep --provider claude --session invalid", false},
		{"watch extra", false},
		{"export", false},
	} {
		if code, out := invoke(strings.Fields(tc.args)...); (code == 0) != tc.success {
			t.Errorf("%s returned %d: %s", tc.args, code, out)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s touched spool: %v", tc.args, err)
		}
	}
}

func TestCaptureExitStatus(t *testing.T) {
	fixture(t)
	for _, cmd := range []string{"sweep", "status"} {
		if code, out := invoke(cmd); code != 1 || !strings.Contains(out, "missing") {
			t.Errorf("%s returned %d: %s", cmd, code, out)
		}
	}
	for _, input := range []string{"{}", `{"session_id":"0aaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"}`} {
		var output bytes.Buffer
		code := runCLI([]string{"hook", "claude", "--managed-by-earwig"}, strings.NewReader(input), &output, &output)
		if code != 0 || output.Len() == 0 {
			t.Errorf("hook returned %d: %s", code, output.String())
		}
	}
}

func TestStatusRejectsInvalidOpikURLWithoutEchoingIt(t *testing.T) {
	fixture(t)
	for _, endpoint := range []string{"https://user:private@example.org", "https://example.org/?token=private"} {
		body := fmt.Sprintf("jsondir=\"\"\nopik_url=%q\n", endpoint)
		if err := os.WriteFile(os.Getenv("EARWIG_CONFIG"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"status"}, {"status", "--json"}} {
			code, out := invoke(args...)
			if code != 1 || !strings.Contains(out, "exporter URL") || strings.Contains(out, "private") {
				t.Fatalf("%v returned %d: %s", args, code, out)
			}
			if len(args) > 1 {
				var result statusResult
				if err := json.Unmarshal([]byte(out), &result); err != nil || result.Healthy || len(result.Destinations) != 1 || result.Destinations[0].URL != "" {
					t.Fatalf("unexpected status: %s", out)
				}
			}
		}
	}
}

func TestManualExportUsesOnlyStoredTurns(t *testing.T) {
	path := fixture(t)
	s, err := spool.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	row := spool.Row{TraceUUID: "trace", Provider: "fixture", SessionID: "session", Hash: "hash", Payload: `{"test":1}`}
	if err = s.StoreRow(row); err != nil {
		t.Fatal(err)
	}
	if err = s.MarkExported("jsondir", []spool.Row{row}, time.Now()); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if code, out := invoke("export", "--stored-only", "--dir", dir); code != 0 || !strings.Contains(out, "Exported 1 turn") {
		t.Fatalf("export returned %d: %s", code, out)
	}
	data, err := os.ReadFile(filepath.Join(dir, "fixture", "session", "trace.json"))
	if err != nil || strings.TrimSpace(string(data)) != row.Payload {
		t.Fatalf("exported %q: %v", data, err)
	}
	if _, err = s.GetHealth("last_sweep_started"); err == nil {
		t.Fatal("manual export triggered capture")
	}
	if code, _ := invoke("export", "--stored-only", "--dir", path); code != 1 {
		t.Fatalf("write to invalid destination exited %d", code)
	}
}

func TestExporterRecoveryAndVerifiedPrune(t *testing.T) {
	path := fixture(t)
	var down atomic.Bool
	down.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodGet {
			if strings.HasSuffix(r.URL.Path, "/keep") {
				_, _ = io.WriteString(w, `{"id":"keep","tags":["promoted"]}`)
			} else {
				_, _ = io.WriteString(w, `{"id":"discard","tags":[]}`)
			}
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	body := fmt.Sprintf("claude=false\ncodex=false\nomp=false\nspool_path=%q\njsondir=\"\"\nopik_url=%q\n", path, server.URL)
	if err := os.WriteFile(os.Getenv("EARWIG_CONFIG"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := spool.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, id := range []string{"keep", "discard"} {
		if err = s.StoreRow(spool.Row{TraceUUID: id, Hash: id, Payload: `{}`, CapturedMS: 1}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(command string, want int, marker string) {
		t.Helper()
		code, out := invoke(strings.Fields(command)...)
		if code != want || !strings.Contains(out, marker) {
			t.Fatalf("%s returned %d: %s", command, code, out)
		}
	}
	check("sweep", 0, "behind")
	check("status", 1, "2 pending")
	down.Store(false)
	check("sweep", 0, "")
	check("status", 0, "2 total")
	down.Store(true)
	check("prune --older-than 1h", 1, "cannot verify")
	check("status", 0, "2 total")
	down.Store(false)
	check("prune --older-than 1h", 0, "Pruned 1 turn")
	if _, found, readErr := s.Turn("keep"); readErr != nil || !found {
		t.Fatalf("protected turn lost: %v", readErr)
	}
}

func TestTargetedSweepPreservesOtherProviderFailures(t *testing.T) {
	path := fixture(t)
	store, err := spool.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err = store.SetHealth("claude_error", "unresolved"); err != nil {
		t.Fatal(err)
	}
	if code, out := invoke("sweep", "--provider", "codex"); code != 0 {
		t.Fatalf("targeted sweep: %s", out)
	}
	if code, out := invoke("status", "--json"); code != 1 || !strings.Contains(out, "unresolved") {
		t.Fatalf("missing provider error: %s", out)
	}
}
