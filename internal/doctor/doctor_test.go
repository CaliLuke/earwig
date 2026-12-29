package doctor

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CaliLuke/earwig/internal/config"
	"github.com/CaliLuke/earwig/internal/spool"
)

func TestRunReportsReadyWithPackagedDependencies(t *testing.T) {
	dir := t.TempDir()
	workspace := filepath.Join(dir, "workspace")
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(binDir, 0700); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(binDir, "claude-reader")
	if err := os.WriteFile(helper, []byte("helper"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte("codex"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	t.Setenv("EARWIG_CONFIG", filepath.Join(dir, "missing-config.toml"))
	cfg := config.Config{
		WorkspaceRoots: []string{workspace}, Claude: true, Codex: true,
		OMP: true, OMPSessionsPath: workspace,
		ClaudeHelper: helper, SpoolPath: filepath.Join(dir, "spool.sqlite"),
		JSONDir: filepath.Join(dir, "json"),
	}
	var output bytes.Buffer
	if err := Run(cfg, &output); err != nil {
		t.Fatalf("doctor failed: %v\n%s", err, output.String())
	}
	if !strings.Contains(output.String(), "[ok] OMP sessions") || !strings.Contains(output.String(), "[ok] workspace root") || !strings.HasSuffix(output.String(), "ready\n") {
		t.Fatalf("unexpected doctor output:\n%s", output.String())
	}
	for _, path := range []string{cfg.SpoolPath, cfg.JSONDir} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("doctor touched %s: %v", path, err)
		}
	}
}

func TestRunReportsMissingHelper(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("EARWIG_CONFIG", filepath.Join(dir, "missing-config.toml"))
	cfg := config.Config{
		WorkspaceRoots: []string{dir}, Claude: true,
		ClaudeHelper: filepath.Join(dir, "missing-helper"), SpoolPath: filepath.Join(dir, "spool.sqlite"),
	}
	var output bytes.Buffer
	if err := Run(cfg, &output); err == nil || !strings.Contains(output.String(), "[error] Claude helper") {
		t.Fatalf("doctor did not report missing helper: err=%v\n%s", err, output.String())
	}
}

func TestRunReportsPersistedCaptureError(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("EARWIG_CONFIG", filepath.Join(dir, "missing-config.toml"))
	cfg := config.Config{
		WorkspaceRoots: []string{dir},
		SpoolPath:      filepath.Join(dir, "spool.sqlite"),
	}
	store, err := spool.Open(cfg.SpoolPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.SetHealth("last_sweep_error", "fork/exec /old/claude-reader: no such file or directory"); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	err = Run(cfg, &output)
	if err == nil {
		t.Fatalf("doctor reported ready despite capture error:\n%s", output.String())
	}
	if !strings.Contains(output.String(), "[error] last capture: fork/exec /old/claude-reader: no such file or directory") {
		t.Fatalf("doctor did not surface capture error: err=%v\n%s", err, output.String())
	}
}

func TestDoctorDetectsUnusableTargets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("EARWIG_CONFIG", filepath.Join(home, "missing"))
	file := filepath.Join(home, "non-executable")
	if err := os.WriteFile(file, []byte("helper"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{WorkspaceRoots: []string{home}, Claude: true, ClaudeHelper: file, SpoolPath: home, JSONDir: file, OpikURL: "https://user:private@example.org"}
	var out bytes.Buffer
	if Run(cfg, &out) == nil || strings.Contains(out.String(), "private") {
		t.Fatalf("invalid diagnostics: %s", out.String())
	}
	for _, label := range []string{"Claude helper", "spool", "JSON exporter", "Opik exporter"} {
		if !strings.Contains(out.String(), "[error] "+label) {
			t.Errorf("missing %s error: %s", label, out.String())
		}
	}
}

func TestDoctorChecksOutputAccessWithoutCreatingFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("EARWIG_CONFIG", filepath.Join(dir, "missing"))
	cfg := config.Config{
		WorkspaceRoots: []string{dir},
		SpoolPath:      filepath.Join(dir, "state", "spool.sqlite"),
		JSONDir:        dir,
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)

	// A privileged test runner may still be able to write here.
	probe := filepath.Join(dir, "probe")
	canWrite := os.Mkdir(probe, 0700) == nil
	if canWrite {
		if err := os.Remove(probe); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := Run(cfg, &out); (err == nil) != canWrite {
		t.Fatalf("directory writable=%t, doctor returned %v\n%s", canWrite, err, out.String())
	}
	if !canWrite {
		for _, want := range []string{"[ok] workspace root", "[error] spool", "[error] JSON exporter"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("missing %q in %s", want, out.String())
			}
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected output files: %v, %v", entries, err)
	}
}

func TestDoctorRejectsDanglingOutputLinks(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "missing")
	if err := os.Symlink("absent", link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, filepath.Join(link, "child")} {
		for _, directory := range []bool{false, true} {
			if err := checkPath(path, directory, true); err == nil {
				t.Errorf("allowed broken output path %s", path)
			}
		}
	}
}
