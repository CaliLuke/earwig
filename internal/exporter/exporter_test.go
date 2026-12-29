package exporter

import (
	"context"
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
	"syscall"
	"testing"
	"time"

	"github.com/CaliLuke/earwig/internal/normalizer"
	"github.com/CaliLuke/earwig/internal/spool"
)

type redirectProbeTransport struct{ remote atomic.Bool }

func (p *redirectProbeTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Hostname() != "127.0.0.1" {
		p.remote.Store(true)
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok")), Request: request}, nil
	}
	response := &http.Response{StatusCode: http.StatusFound, Status: "302 Found", Header: make(http.Header), Body: io.NopCloser(strings.NewReader("redirect")), Request: request}
	response.Header.Set("Location", "https://example.com/escape")
	return response, nil
}

func TestOpikURLGuardAllowsNetworkHosts(t *testing.T) {
	for _, endpoint := range []string{
		"http://127.0.0.1:5173",
		"http://100.64.0.10:5173",
		"https://opik.homelab.ts.net",
	} {
		if err := ValidateOpikURL(endpoint); err != nil {
			t.Errorf("rejected Opik endpoint %q: %v", endpoint, err)
		}
	}
}

func TestOpikURLGuardRejectsInvalidBases(t *testing.T) {
	for _, endpoint := range []string{"http://user:secret@127.0.0.1:5173", "ssh://opik.homelab.ts.net", "http:///missing-host", "https://example.org#", "http://localhost?", "http://localhost?foo=bar"} {
		if ValidateOpikURL(endpoint) == nil {
			t.Errorf("allowed invalid endpoint %q", endpoint)
		}
	}
}

func TestOpikURLGuardAllowsRemoteRedirects(t *testing.T) {
	probe := &redirectProbeTransport{}
	opik := Opik{URL: "http://127.0.0.1:5173", Client: &http.Client{Transport: probe}}
	_, _, err := opik.request(t.Context(), opik.httpClient(time.Second), http.MethodGet, "/probe", nil)
	if err != nil {
		t.Fatalf("remote redirect was rejected: %v", err)
	}
	if !probe.remote.Load() {
		t.Fatal("client did not follow redirect to the remote host")
	}
}

func TestJSONDirIdempotentDrain(t *testing.T) {
	s, e := spool.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	e = s.StoreRow(spool.Row{TraceUUID: "trace", Provider: "p", SessionID: "session", TurnID: "turn", Status: "completed", StartedMS: 1, CompletedMS: 2, Payload: `{}`, Hash: "hash", CapturedMS: 1})
	if e != nil {
		t.Fatal(e)
	}
	j := JSONDir{Dir: t.TempDir()}
	if e = DrainContext(t.Context(), s, j); e != nil {
		t.Fatal(e)
	}
	if e = DrainContext(t.Context(), s, j); e != nil {
		t.Fatal(e)
	}
}

func TestOpikMapsReviewFieldsAndPatchesConflict(t *testing.T) {
	payload, err := json.Marshal(spool.TurnPayload{
		SchemaVersion: 1,
		Source:        "claude-code-agent-sdk",
		Capture:       normalizer.Capture{Fidelity: "full"},
		Session:       map[string]any{"id": "session", "cwd": "/tmp/project"},
		Turn: normalizer.Turn{
			ID:                    "turn-1",
			Status:                "completed",
			DurationMS:            float64(12),
			UserMessages:          []map[string]any{{"content": "question"}},
			AssistantMessages:     []map[string]any{{"text": "answer"}},
			FinalAnswer:           map[string]any{"text": "answer"},
			Trajectory:            []map[string]any{{"tool": "Read"}},
			FollowingUserMessages: []map[string]any{{"content": "next"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	requests := []struct {
		method, path string
		body         map[string]any
	}{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		requests = append(requests, struct {
			method, path string
			body         map[string]any
		}{r.Method, r.URL.Path, body})
		if r.Method == http.MethodPost {
			http.Error(w, "Trace already exists", http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	row := spool.Row{TraceUUID: "01900000-0000-7000-8000-000000000001", Provider: "claude-code-agent-sdk", SessionID: "session", TurnID: "turn-1", Status: "completed", Payload: string(payload), StartedMS: 1, CompletedMS: 2, CapturedMS: 3}
	if _, err = (Opik{URL: server.URL, ProjectName: "review-project"}).sendTrace(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 || requests[0].method != http.MethodPost || requests[1].method != http.MethodPatch || requests[1].path != "/api/v1/private/traces/"+row.TraceUUID {
		t.Fatalf("unexpected requests: %#v", requests)
	}
	for i, request := range requests {
		if request.body["project_name"] != "review-project" || request.body["input"] == nil || request.body["output"] == nil || request.body["metadata"] == nil {
			t.Fatalf("request %d missing mapped fields: %#v", i, request.body)
		}
	}
	if _, exists := requests[0].body["start_time"]; !exists {
		t.Fatal("create omitted start_time")
	}
	if _, exists := requests[1].body["start_time"]; exists {
		t.Fatal("update included immutable start_time")
	}
	for _, curationField := range []string{"name", "tags"} {
		if _, exists := requests[1].body[curationField]; exists {
			t.Fatalf("update clobbers upstream %s: %#v", curationField, requests[1].body)
		}
	}
}

func TestOpikProtectedTraceIDs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/kept") {
			_, _ = io.WriteString(w, `{"id":"kept","tags":["inbox","kept"]}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"ordinary","tags":["inbox"]}`)
	}))
	defer server.Close()
	protected, err := (Opik{URL: server.URL}).ProtectedTraceIDs([]string{"kept", "ordinary"})
	if err != nil {
		t.Fatal(err)
	}
	if !protected["kept"] || protected["ordinary"] {
		t.Fatalf("protected traces = %#v", protected)
	}
}

func TestOpikProjectMismatchIsPermanentAndActionable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "project name does not match the existing trace", http.StatusConflict)
	}))
	defer server.Close()
	payload, _ := json.Marshal(spool.TurnPayload{Source: "claude-code-agent-sdk", Turn: normalizer.Turn{ID: "turn", Status: "completed"}})
	_, err := (Opik{URL: server.URL, ProjectName: "earwig"}).sendTrace(t.Context(), spool.Row{TraceUUID: "01900000-0000-7000-8000-000000000001", Provider: "claude-code-agent-sdk", SessionID: "session", Status: "completed", Payload: string(payload)})
	if err == nil || !isPermanent(err) || !strings.Contains(err.Error(), "opik_project") || !strings.Contains(err.Error(), "different project") {
		t.Fatalf("project mismatch was not actionable/permanent: %v", err)
	}
}

type isolatingExporter struct {
	target, poison string
	seen           []string
}

func (e *isolatingExporter) Name() string      { return "isolated" }
func (e *isolatingExporter) TargetKey() string { return e.target }

func (e *isolatingExporter) Publish(_ context.Context, _ *spool.Spool, row spool.Row) error {
	e.seen = append(e.seen, row.TraceUUID)
	if row.TraceUUID == e.poison {
		return permanentError{fmt.Errorf("project mismatch")}
	}
	return nil
}

func TestDrainQuarantinesPermanentRowAndContinues(t *testing.T) {
	s, err := spool.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i, id := range []string{"poison", "good-1", "good-2"} {
		if err = s.StoreRow(spool.Row{TraceUUID: id, Provider: "p", SessionID: "session", TurnID: id, Status: "completed", StartedMS: int64(i + 1), CompletedMS: int64(i + 2), Payload: `{}`, Hash: "hash", CapturedMS: 1}); err != nil {
			t.Fatal(err)
		}
	}
	exporter := &isolatingExporter{target: "project-a", poison: "poison"}
	if err = DrainContext(t.Context(), s, exporter); err == nil || !strings.Contains(err.Error(), "quarantined") {
		t.Fatalf("quarantine was not surfaced: %v", err)
	}
	if got := strings.Join(exporter.seen, ","); got != "poison,good-1,good-2" {
		t.Fatalf("poisoned row blocked later rows: %s", got)
	}
	if pending, countErr := s.PendingFor(exporter.Name(), exporter.TargetKey(), 10); countErr != nil || len(pending) != 0 {
		t.Fatalf("active pending rows = %#v, %v", pending, countErr)
	}
	if count, countErr := s.PendingCount(exporter.Name()); countErr != nil || count != 1 {
		t.Fatalf("visible pending count = %d, %v", count, countErr)
	}

	// A target change releases the quarantine and lets corrected configuration
	// retry the exact same content.
	exporter.target = "project-b"
	exporter.poison = ""
	if err = DrainContext(t.Context(), s, exporter); err != nil {
		t.Fatal(err)
	}
	if exporter.seen[len(exporter.seen)-1] != "poison" {
		t.Fatalf("target change did not retry poison row: %#v", exporter.seen)
	}
	if count, countErr := s.PendingCount(exporter.Name()); countErr != nil || count != 0 {
		t.Fatalf("pending after recovery = %d, %v", count, countErr)
	}
}

func TestDrainRetriesRateLimitWithoutReplayingSuccess(t *testing.T) {
	s, err := spool.Open(filepath.Join(t.TempDir(), "rate.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := range 3 {
		if err = s.StoreRow(contractRow(fmt.Sprint(i), int64(i+1))); err != nil {
			t.Fatal(err)
		}
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	dest := Opik{URL: server.URL}
	if err = DrainContext(t.Context(), s, dest); err == nil || requests.Load() != 2 {
		t.Fatalf("rate limited drain: %d requests, %v", requests.Load(), err)
	}
	if err = DrainContext(t.Context(), s, dest); err != nil || requests.Load() != 4 {
		t.Fatalf("retry: %d requests, %v", requests.Load(), err)
	}
	if pending, countErr := s.PendingCount(dest.Name()); countErr != nil || pending != 0 {
		t.Fatalf("pending: %d, %v", pending, countErr)
	}
}

func TestOpikWriteRedirectCannotSilentlyBecomeGET(t *testing.T) {
	probe := &redirectProbeTransport{}
	dest := Opik{URL: "http://127.0.0.1", Client: &http.Client{Transport: probe}}
	if _, err := dest.sendTrace(t.Context(), contractRow("redirect", 1)); err == nil || probe.remote.Load() {
		t.Fatalf("write converted to GET: %v", err)
	}
}

func TestOpikCancelsInFlightRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
			t.Error("request outlived cancellation")
		}
	}))
	defer server.Close()
	if _, err := (Opik{URL: server.URL}).sendTrace(ctx, contractRow("cancel", 1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled export returned %v", err)
	}
}

func TestRetentionChecksWholeTraceAndRequiresTags(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/missing") {
			_, _ = io.WriteString(w, `{"id":"missing"}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":"large","metadata":"%s","tags":["promoted"]}`, strings.Repeat("x", 8192))
	}))
	defer server.Close()
	dest := Opik{URL: server.URL}
	if kept, err := dest.ProtectedTraceIDs([]string{"large"}); err != nil || !kept["large"] {
		t.Fatalf("large trace lost protection: %v, %v", kept, err)
	}
	if _, err := dest.ProtectedTraceIDs([]string{"missing"}); err == nil {
		t.Fatal("unverified retention allowed prune")
	}
	if _, err := dest.ProtectedTraceIDs([]string{"different"}); err == nil {
		t.Fatal("retention accepted another trace's tags")
	}
}

func TestRetentionSkipsTracesProtectedByOtherDestinations(t *testing.T) {
	historical := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("contacted a saved endpoint")
	}))
	defer historical.Close()
	manual := spool.OpikReceipt{TraceID: "manual", Endpoint: historical.URL}
	kept, err := (Opik{}).CheckRetention([]spool.OpikReceipt{manual})
	if err != nil || !kept["manual"] {
		t.Fatalf("manual-only export without configuration: %v, %v", kept, err)
	}
	legacy := spool.OpikReceipt{TraceID: "legacy"}
	if _, err = (Opik{}).CheckRetention([]spool.OpikReceipt{manual, legacy}); err == nil {
		t.Fatal("unconfigured legacy checkpoint allowed prune")
	}

	current := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != tracesPath+"/legacy" {
			t.Errorf("unexpected retention lookup: %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"id":"legacy","tags":["kept"]}`)
	}))
	defer current.Close()
	dest := Opik{URL: current.URL + "/"}
	kept, err = dest.CheckRetention([]spool.OpikReceipt{
		{TraceID: "manual", Endpoint: current.URL}, manual, legacy,
	})
	if err != nil || !kept["manual"] || !kept["legacy"] {
		t.Fatalf("mixed destinations: %v, %v", kept, err)
	}
}

func TestJSONDirConfinesWritesAndReplacesSymlinks(t *testing.T) {
	dest := JSONDir{Dir: t.TempDir()}
	row := contractRow("local", 1)
	row.SessionID = "../other"
	if err := dest.Publish(t.Context(), nil, row); !isPermanent(err) {
		t.Fatalf("accepted invalid path component: %v", err)
	}
	row.SessionID = "session"
	outside := t.TempDir()
	dir := filepath.Join(dest.Dir, row.Provider)
	if err := os.Symlink(outside, dir); err != nil {
		t.Fatal(err)
	}
	if err := dest.Publish(t.Context(), nil, row); err == nil {
		t.Fatal("export followed parent symlink outside destination")
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := dest.Publish(t.Context(), nil, row); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, row.SessionID, row.TraceUUID+".json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(outside, "untouched")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := dest.Publish(t.Context(), nil, row); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("export followed file symlink: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != row.Payload+"\n" {
		t.Fatalf("replacement JSON: %q, %v", data, err)
	}
}

func TestOpikRejectsHTMLSuccessPage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html>Sign in</html>")
	}))
	defer server.Close()
	if _, err := (Opik{URL: server.URL}).sendTrace(t.Context(), contractRow("html", 1)); err == nil || isPermanent(err) {
		t.Fatalf("expected retryable failure, got %v", err)
	}
}

type inspectingExporter struct {
	JSONDir
	duringWrite func()
}

func (e inspectingExporter) Publish(ctx context.Context, store *spool.Spool, row spool.Row) error {
	e.duringWrite()
	return e.JSONDir.Publish(ctx, store, row)
}

func TestPublishExcludesConcurrentDrainAndPruneButAllowsCapture(t *testing.T) {
	path := filepath.Join(t.TempDir(), "spool.sqlite")
	s, err := spool.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	other, err := spool.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	old := contractRow("same-trace", 1000)
	if err = s.StoreRow(old); err != nil {
		t.Fatal(err)
	}
	newer := old
	newer.Hash = "new"
	newer.Payload = `{"version":"new"}`
	dest := JSONDir{Dir: t.TempDir()}
	writer := inspectingExporter{dest, func() {
		if writeErr := other.StoreRow(newer); writeErr != nil {
			t.Fatal(writeErr)
		}
		if drainErr := DrainContext(t.Context(), other, dest); !errors.Is(drainErr, syscall.EWOULDBLOCK) {
			t.Fatalf("concurrent drain: %v", drainErr)
		}
		if _, pruneErr := other.PruneVerified(time.Now(), nil, nil); !errors.Is(pruneErr, syscall.EWOULDBLOCK) {
			t.Fatalf("concurrent prune: %v", pruneErr)
		}
	}}
	if err = DrainContext(t.Context(), s, writer); err != nil {
		t.Fatal(err)
	}
	if n, countErr := other.PendingCount(dest.Name()); countErr != nil || n != 1 {
		t.Fatalf("updated turn pending=%d, err=%v", n, countErr)
	}
	if err = DrainContext(t.Context(), other, dest); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dest.Dir, old.Provider, old.SessionID, old.TraceUUID+".json"))
	if err != nil || string(data) != newer.Payload+"\n" {
		t.Fatalf("published stale data %s: %v", data, err)
	}
}

func TestOpikErrorsDoNotPersistRemoteSecrets(t *testing.T) {
	for _, location := range []string{"https://user:private@invalid.test/path?token=secret", "https://invalid.test/%zz?token=secret", ""} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if location != "" {
				w.Header().Set("Location", location)
				w.WriteHeader(http.StatusTemporaryRedirect)
				return
			}
			http.Error(w, "private secret", http.StatusBadRequest)
		}))
		dest := Opik{URL: server.URL}
		_, err := dest.sendTrace(t.Context(), contractRow("redacted", 1))
		server.Close()
		if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "private") {
			t.Fatalf("unsafe diagnostic: %v", err)
		}
	}
}
