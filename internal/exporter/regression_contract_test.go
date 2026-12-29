package exporter

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CaliLuke/earwig/internal/normalizer"
	"github.com/CaliLuke/earwig/internal/spool"
)

func TestContractPermanentPoisonDoesNotBlockLaterRows(t *testing.T) {
	poison := contractRow("poison-contract", 1000)
	good := contractRow("good-contract", 2000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPost {
			body, _ := io.ReadAll(request.Body)
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			if payload["id"] == poison.TraceUUID {
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, "project name does not match the existing trace")
				return
			}
		}
		if request.Method == http.MethodPatch && strings.Contains(request.URL.Path, poison.TraceUUID) {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, "project name does not match the existing trace")
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	s, err := spool.Open(filepath.Join(t.TempDir(), "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, row := range []spool.Row{poison, good} {
		if err = s.StoreRow(row); err != nil {
			t.Fatal(err)
		}
	}
	if err = DrainContext(t.Context(), s, Opik{URL: server.URL, ProjectName: "target"}); err == nil || !strings.Contains(err.Error(), "quarantined") {
		t.Fatalf("permanent failure was not surfaced: %v", err)
	}
	_, goodExported, exportErr := s.ExportedAt(good.TraceUUID, "opik")
	failure, poisonFailed, failureErr := s.ExportFailure(poison.TraceUUID, "opik")
	if exportErr != nil || failureErr != nil || !goodExported || !poisonFailed || !failure.Permanent {
		t.Fatalf("poison blocked drain: good exported=%v poison failure=%#v export err=%v failure err=%v", goodExported, failure, exportErr, failureErr)
	}
}

func contractRow(label string, startedMS int64) spool.Row {
	traceID := normalizer.DeterministicUUIDv7(startedMS, "claude-code", "contract-session", label)
	payload, _ := json.Marshal(spool.TurnPayload{
		SchemaVersion: 1,
		Source:        "claude-code-agent-sdk",
		Session:       map[string]any{"id": "contract-session"},
		Turn: normalizer.Turn{
			ID: label, Status: "completed", UserMessages: []map[string]any{}, AssistantMessages: []map[string]any{}, Trajectory: []map[string]any{}, FollowingUserMessages: []map[string]any{},
		},
	})
	return spool.Row{TraceUUID: traceID, Provider: "claude-code-agent-sdk", SessionID: "contract-session", TurnID: label, Status: "completed", StartedMS: startedMS, CompletedMS: startedMS + 1, Payload: string(payload), Hash: "hash-" + label, CapturedMS: startedMS}
}

func TestOpikInterruptedPublicationSurvivesPrune(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	store, err := spool.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	row := contractRow("uncertain", 1)
	if err = store.StoreRow(row); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("unexpected %s", r.Method)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	dest := Opik{URL: server.URL}
	if err = DrainContext(t.Context(), store, dest); err == nil {
		t.Fatal("expected interrupted delivery")
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = spool.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	before := time.Now()
	receipts, err := store.OpikReceiptsBefore(before)
	if err != nil || len(receipts) != 1 || !receipts[0].Pending {
		t.Fatalf("receipts=%v err=%v", receipts, err)
	}
	keep, err := dest.CheckRetention(receipts)
	if err != nil {
		t.Fatal(err)
	}
	n, err := store.PruneVerified(before, keep, receipts)
	if err != nil || n != 0 {
		t.Fatalf("pruned=%d err=%v", n, err)
	}
}

func TestInvalidOpikCredentialsNeverEnterSpool(t *testing.T) {
	dest := Opik{URL: "https://user:secret@opik.test"}
	if dest.TargetKey() != "" {
		t.Fatal("invalid target has a persistable key")
	}
	store, err := spool.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	row := contractRow("invalid", 1)
	if err = store.StoreRow(row); err != nil {
		t.Fatal(err)
	}
	if err = DrainContext(t.Context(), store, dest); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unexpected error: %v", err)
	}
	if receipts, err := store.OpikReceiptsBefore(time.Now()); err != nil || len(receipts) != 0 {
		t.Fatalf("recorded invalid destination: %v %v", receipts, err)
	}
}

func TestRejectedFirstCreateLeavesNoRetentionReceipt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
	}))
	defer server.Close()
	store, err := spool.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	bad := contractRow("invalid", 1)
	bad.Payload = "{"
	for _, row := range []spool.Row{bad, contractRow("too-large", 2)} {
		if err = store.StoreRow(row); err != nil {
			t.Fatal(err)
		}
	}
	if err = DrainContext(t.Context(), store, Opik{URL: server.URL}); err == nil {
		t.Fatal("expected quarantine")
	}
	if receipts, readErr := store.OpikReceiptsBefore(time.Now()); readErr != nil || len(receipts) != 0 {
		t.Fatalf("receipts=%v err=%v", receipts, readErr)
	}
}
