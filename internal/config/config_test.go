package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadMissingConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("EARWIG_CONFIG", "")
	cfg, err := Load()
	if err != nil || len(cfg.WorkspaceRoots) != 1 || cfg.WorkspaceRoots[0] != home {
		t.Fatalf("missing default config: roots=%v, err=%v", cfg.WorkspaceRoots, err)
	}
	t.Setenv("EARWIG_CONFIG", filepath.Join(home, "missing.toml"))
	if _, err = Load(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing explicit config: %v", err)
	}
}

func TestLoadResolvesConfiguredPathsFromConfigDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	contents := `workspace_roots = ["workspace"]
spool_path = "state/spool.sqlite"
jsondir = ""
claude_helper = "../bin/claude-reader"
omp_sessions_path = "omp/sessions"
opik_project = "review-project"
`
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EARWIG_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WorkspaceRoots[0] != filepath.Join(dir, "workspace") {
		t.Fatalf("workspace root = %q", cfg.WorkspaceRoots[0])
	}
	if cfg.SpoolPath != filepath.Join(dir, "state", "spool.sqlite") {
		t.Fatalf("spool path = %q", cfg.SpoolPath)
	}
	if cfg.JSONDir != "" {
		t.Fatalf("disabled JSON dir = %q", cfg.JSONDir)
	}
	if cfg.ClaudeHelper != filepath.Clean(filepath.Join(dir, "..", "bin", "claude-reader")) {
		t.Fatalf("helper path = %q", cfg.ClaudeHelper)
	}
	if cfg.OMPSessionsPath != filepath.Join(dir, "omp", "sessions") {
		t.Fatalf("OMP sessions path = %q", cfg.OMPSessionsPath)
	}
	if cfg.OpikProject != "review-project" {
		t.Fatalf("Opik project = %q", cfg.OpikProject)
	}
}

func TestCodexSessionsPathHonorsCodexHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "codex-home")
	t.Setenv("CODEX_HOME", home)
	if got := CodexSessionsPath(); got != filepath.Join(home, "sessions") {
		t.Fatalf("Codex sessions path = %q", got)
	}
}

func TestDefaultClaudeHelperIsAbsolute(t *testing.T) {
	if helper := defaultClaudeHelper(); !filepath.IsAbs(helper) {
		t.Fatalf("default helper is relative: %q", helper)
	}
}

func TestDefaultOMPSessionsPathUsesProfile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CONFIG_DIR", ".custom-omp")
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "ignored-agent"))
	t.Setenv("OMP_PROFILE", "review")
	want := filepath.Join(home, ".custom-omp", "profiles", "review", "agent", "sessions")
	if got := DefaultOMPSessionsPath(); got != want {
		t.Fatalf("OMP sessions path = %q, want %q", got, want)
	}
}

func TestRejectUnsafeConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("EARWIG_CONFIG", path)
	for _, body := range []string{`workspace_root = ["/narrow"]`, `workspace_roots = [""]`, `omp_sessions_path = ""`, "active_poll_seconds = -1", "idle_poll_seconds = 9223372036854775807"} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestWorkspaceBoundary(t *testing.T) {
	for _, tc := range []struct {
		root, cwd string
		allowed   bool
	}{
		{"/", "/work/project", true},
		{"/work", "/work", true},
		{"/work", "/work/project", true},
		{"/work", "/worker", false},
		{"/work", "/work/../elsewhere", false},
		{"", "", false},
		{"/", "", false},
	} {
		if Allowed(Config{WorkspaceRoots: []string{tc.root}}, tc.cwd) != tc.allowed {
			t.Errorf("unexpected decision for %q under %q", tc.cwd, tc.root)
		}
	}
}

func TestWatchPathsFollowEnabledProviders(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	omp := filepath.Join(dir, "omp")
	paths := (Config{Claude: true, OMP: true, OMPSessionsPath: omp}).WatchPaths()
	if len(paths) != 2 || paths[0] != filepath.Join(dir, "projects") || paths[1] != omp {
		t.Fatal(paths)
	}
}

func TestMissingDefaultDoesNotIgnoreBrokenLinks(t *testing.T) {
	t.Setenv("EARWIG_CONFIG", "")
	for _, name := range []string{".config", ".config/earwig", ".config/earwig/config.toml"} {
		home := t.TempDir()
		t.Setenv("HOME", home)
		link := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("missing", link); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(); err == nil {
			t.Fatalf("selected defaults despite broken link %s", name)
		}
	}
}
