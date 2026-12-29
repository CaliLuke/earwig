package normalizer

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func fixture(t *testing.T, name string) map[string]any {
	t.Helper()
	b, e := os.ReadFile(filepath.Join("..", "..", "testdata", "fixtures", name))
	if e != nil {
		t.Fatal(e)
	}
	var x map[string]any
	if e = json.Unmarshal(b, &x); e != nil {
		t.Fatal(e)
	}
	return x
}
func TestFixtureParityClaude(t *testing.T) {
	x := fixture(t, "claude.json")
	got, e := NormalizeClaude(obj(x["info"]), arr(x["messages"]))
	if e != nil {
		t.Fatal(e)
	}
	assertCanonicalJSON(t, got, generatedFixture(t)["claude"])
}
func TestFixtureParityCodex(t *testing.T) {
	x := fixture(t, "codex.json")
	got, e := NormalizeCodex(obj(x["thread"]))
	if e != nil {
		t.Fatal(e)
	}
	assertCanonicalJSON(t, got, generatedFixture(t)["codex"])
}

func generatedFixture(t *testing.T) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "generated", "normalized.json"))
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err = json.Unmarshal(b, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func assertCanonicalJSON(t *testing.T, got, want any) {
	t.Helper()
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var gotValue any
	if err = json.Unmarshal(gotJSON, &gotValue); err != nil {
		t.Fatal(err)
	}
	gotJSON, err = json.Marshal(gotValue)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Fatalf("canonical transcript mismatch\n got: %s\nwant: %s", gotJSON, wantJSON)
	}
}

func TestDeterministicTraceIDReferenceVectors(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "generated", "trace-id-vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		Name           string `json:"name"`
		Mode           string `json:"mode"`
		TimestampInput string `json:"timestamp_input"`
		TimestampMS    int64  `json:"timestamp_ms"`
		Provider       string `json:"provider"`
		SessionID      string `json:"session_id"`
		TurnID         string `json:"turn_id"`
		Expected       string `json:"expected"`
	}
	if err = json.Unmarshal(b, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors) < 10 {
		t.Fatalf("only %d trace-ID vectors", len(vectors))
	}
	for _, vector := range vectors {
		if vector.Mode != "deterministic" {
			continue
		}
		turn := Turn{ID: vector.TurnID, StartedAt: vector.TimestampMS}
		if vector.TimestampInput != "" {
			turn.StartedAt = vector.TimestampInput
		}
		got := TraceID(vector.Provider, vector.SessionID, turn, 1234)
		if got != vector.Expected {
			t.Errorf("%s: got %s, want %s", vector.Name, got, vector.Expected)
		}
	}
}
func TestUUIDv7Layout(t *testing.T) {
	id := DeterministicUUIDv7(1784244000000, "codex", "session", "turn")
	if id[14] != '7' || id[19] < '8' || id[19] > 'b' {
		t.Fatal(id)
	}
	if id != DeterministicUUIDv7(1784244000000, "codex", "session", "turn") {
		t.Fatal("not stable")
	}
}

func TestCodexConvertsUnixSecondsButPreservesDuration(t *testing.T) {
	thread := obj(fixture(t, "codex.json")["thread"])
	thread["createdAt"] = 1784244000
	first := obj(arr(thread["turns"])[0])
	first["startedAt"] = 1784244000
	first["completedAt"] = 1784244001
	transcript, err := NormalizeCodex(thread)
	if err != nil {
		t.Fatal(err)
	}
	assertCanonicalJSON(t, transcript, generatedFixture(t)["codex"])
}

func TestCodexToolPayloadsOmitBinaryAndCommandSecrets(t *testing.T) {
	for _, kind := range []string{"mcpToolCall", "dynamicToolCall"} {
		body := []any{
			map[string]any{"type": "text", "text": "kept"},
			map[string]any{"type": "image", "data": "binary"},
			map[string]any{"type": "inputAudio", "audioUrl": "data:audio/wav;base64,binary"},
			map[string]any{"type": "resource", "resource": map[string]any{"uri": "file:///fixture", "blob": "binary"}},
		}
		input := map[string]any{"cmd": "API_TOKEN=secret-value echo hello"}
		got, err := json.Marshal(codexTrajectory(map[string]any{
			"type": kind, "result": body, "contentItems": body, "arguments": input,
		}))
		if err != nil || bytes.Contains(got, []byte("binary")) || bytes.Contains(got, []byte("secret-value")) || !bytes.Contains(got, []byte("kept")) {
			t.Fatalf("%s: %s, %v", kind, got, err)
		}
		if input["cmd"] != "API_TOKEN=secret-value echo hello" {
			t.Fatal("mutated input")
		}
	}
}

func TestClaudeToolResultAndFollowingInput(t *testing.T) {
	raw := fixture(t, "claude.json")
	messages := arr(raw["messages"])
	result := obj(arr(obj(obj(messages[2])["message"])["content"])[0])
	result["is_error"] = true
	result["content"] = []any{map[string]any{"type": "text", "text": "denied"}}
	delete(obj(messages[2]), "timestamp")
	messages[4] = map[string]any{"type": "user", "uuid": "synthetic", "message": map[string]any{"content": "[Request interrupted by user]"}}
	tr, err := NormalizeClaude(obj(raw["info"]), messages)
	if err != nil {
		t.Fatal(err)
	}
	first := tr.Turns[0]
	tool := first.Trajectory[0]
	if tool["status"] != "error" || tool["result"] != "denied" || tool["duration_ms"] != nil {
		t.Fatalf("tool result: %+v", tool)
	}
	if first.Status != "completed" || len(first.FollowingUserMessages) != 1 || first.FollowingUserMessages[0]["id"] != "u3" {
		t.Fatalf("bad interrupt boundary: %+v", first)
	}
}

func TestMissingIdentitiesDoNotBecomeCaptures(t *testing.T) {
	thread := obj(fixture(t, "codex.json")["thread"])
	delete(obj(arr(thread["turns"])[0]), "id")
	if _, err := NormalizeCodex(thread); err == nil {
		t.Fatal("accepted missing turn id")
	}
	raw := fixture(t, "claude.json")
	messages := arr(raw["messages"])
	delete(obj(messages[0]), "uuid")
	if _, err := NormalizeClaude(obj(raw["info"]), messages); err == nil {
		t.Fatal("accepted missing message id")
	}
}

func TestEmptyAssistantFailureEndsTurn(t *testing.T) {
	claude, err := NormalizeClaude(nil, []any{
		map[string]any{"type": "user", "uuid": "a", "message": map[string]any{"content": "first"}},
		map[string]any{"type": "assistant", "uuid": "b", "message": map[string]any{"stop_reason": "refusal", "content": []any{}}},
		map[string]any{"type": "user", "uuid": "c", "message": map[string]any{"content": "retry"}},
		map[string]any{"type": "assistant", "uuid": "d", "message": map[string]any{"stop_reason": "end_turn", "content": "done"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	omp, err := NormalizeOMP(nil, []any{
		ompMessage("a", "", "", map[string]any{"role": "user"}),
		ompMessage("b", "a", "", map[string]any{"role": "assistant", "stopReason": "error", "errorMessage": "failure", "content": []any{}}),
		ompMessage("c", "b", "", map[string]any{"role": "user"}),
		ompMessage("d", "c", "", map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": "done"}}}),
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, transcript := range []Transcript{claude, omp} {
		turns := transcript.Turns
		if len(turns) != 2 || turns[0].ID != "a" || turns[0].Status != "failed" ||
			turns[1].ID != "c" || turns[1].Status != "completed" || turns[1].Error != nil {
			t.Errorf("%s merged an empty failure into its retry: %+v", transcript.Source, turns)
		}
	}
}
