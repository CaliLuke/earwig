package atomicfile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteReplacesSymlink(t *testing.T) {
	dir := t.TempDir()
	path, target := filepath.Join(dir, "service"), filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{path: "new", target: "preserve"} {
		got, err := os.ReadFile(file)
		if err != nil || string(got) != want {
			t.Fatalf("%s contains %q, want %q, err=%v", file, got, want, err)
		}
	}
}
