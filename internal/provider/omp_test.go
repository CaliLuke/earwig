package provider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestListAndReadOMPFiles(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	if err := os.MkdirAll(filepath.Join(root, "bucket", "child"), 0700); err != nil {
		t.Fatal(err)
	}
	mainPath := filepath.Join(root, "bucket", "main.jsonl")
	main := `{"type":"title","v":1,"title":"Current title","source":"user"}
{"type":"session","version":3,"id":"019fb35e-cd1f-72c1-b95f-f265043655ec","timestamp":"2026-09-03T10:00:00Z","cwd":"` + workspace + `","title":"Old title"}
{"type":"message","id":"user0001","parentId":null,"timestamp":"2026-09-03T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}
{"type":"message"`
	if err := os.WriteFile(mainPath, []byte(main), 0600); err != nil {
		t.Fatal(err)
	}
	childPath := filepath.Join(root, "bucket", "child", "child.jsonl")
	child := `{"type":"session","version":3,"id":"029fb35e-cd1f-72c1-b95f-f265043655ec","timestamp":"2026-09-03T11:00:00Z","cwd":"` + workspace + `"}
`
	if err := os.WriteFile(childPath, []byte(child), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bucket", "artifact.jsonl"), []byte(`{"value":1}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bucket", "unrelated.jsonl"), []byte("not JSON\n"), 0600); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	link := filepath.Join(dir, "sessions")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "other.jsonl"), []byte(child), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(root, "nested")); err != nil {
		t.Fatal(err)
	}
	sessions, err := (OMPReader{Root: link}).List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 2 {
		t.Fatalf("sessions = %#v", sessions)
	}
	var mainSession Session
	for _, session := range sessions {
		if session.ID == "019fb35e-cd1f-72c1-b95f-f265043655ec" {
			mainSession = session
		}
	}
	resolved, err := filepath.EvalSymlinks(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	if mainSession.path != resolved || mainSession.CWD != workspace || mainSession.LastModified.(int64) <= 0 {
		t.Fatalf("main session = %#v", mainSession)
	}

	file, err := readOMP(t.Context(), mainPath, true)
	if err != nil {
		t.Fatal(err)
	}
	if file.Header["title"] != "Current title" || file.Header["titleSource"] != "user" {
		t.Fatalf("header = %#v", file.Header)
	}
	if len(file.Entries) != 1 {
		t.Fatalf("entries = %#v", file.Entries)
	}
}

func TestOMPReadRejectsCorruptRecordBeforeNormalizingBranch(t *testing.T) {
	reader := OMPReader{Root: t.TempDir()}
	path := filepath.Join(reader.Root, "session.jsonl")
	const start = `{"type":"session","version":3,"id":"019fb35e-cd1f-72c1-b95f-f265043655ec","cwd":"/workspace"}
{"type":"message","id":"user","parentId":null,"message":{"role":"user","content":[]}}
`
	const end = `
{"type":"message","id":"answer","parentId":"middle","message":{"role":"assistant","stopReason":"stop","content":[]}}
`
	for _, broken := range []string{`{"type":"message","id":"middle",`, "null"} {
		if err := os.WriteFile(path, []byte(start+broken+end), 0600); err != nil {
			t.Fatal(err)
		}
		sessions, err := reader.List(t.Context())
		if err != nil || len(sessions) != 1 {
			t.Fatalf("header discovery: %+v, %v", sessions, err)
		}
		if _, err := reader.Read(t.Context(), sessions[0]); err == nil || !strings.Contains(err.Error(), "line 3") {
			t.Fatalf("expected error for %q at line 3, got %v", broken, err)
		}
	}
}

func TestListOMPMissingRootIsEmpty(t *testing.T) {
	sessions, err := (OMPReader{Root: filepath.Join(t.TempDir(), "missing")}).List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 0 {
		t.Fatalf("sessions = %#v", sessions)
	}
}
