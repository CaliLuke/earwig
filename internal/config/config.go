package config

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

type Config struct {
	WorkspaceRoots    []string `toml:"workspace_roots"`
	Claude            bool     `toml:"claude"`
	Codex             bool     `toml:"codex"`
	OMP               bool     `toml:"omp"`
	OMPSessionsPath   string   `toml:"omp_sessions_path"`
	SpoolPath         string   `toml:"spool_path"`
	JSONDir           string   `toml:"jsondir"`
	OpikURL           string   `toml:"opik_url"`
	OpikProject       string   `toml:"opik_project"`
	ClaudeHelper      string   `toml:"claude_helper"`
	ActivePollSeconds int      `toml:"active_poll_seconds"`
	IdlePollSeconds   int      `toml:"idle_poll_seconds"`
}

func Default() Config {
	home, _ := os.UserHomeDir()
	return defaults(home)
}

func defaults(home string) Config {
	project := os.Getenv("OPIK_PROJECT_NAME")
	if project == "" {
		project = "earwig"
	}
	data := filepath.Join(home, ".local", "share", "earwig")
	return Config{
		WorkspaceRoots:    []string{home},
		Claude:            true,
		Codex:             true,
		OMP:               true,
		OMPSessionsPath:   DefaultOMPSessionsPath(),
		SpoolPath:         filepath.Join(data, "spool.sqlite"),
		JSONDir:           filepath.Join(data, "json"),
		OpikProject:       project,
		ClaudeHelper:      defaultClaudeHelper(),
		ActivePollSeconds: 15,
		IdlePollSeconds:   300,
	}
}

func Path() string {
	if p := os.Getenv("EARWIG_CONFIG"); p != "" {
		return p
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".config", "earwig", "config.toml")
}

// ExistingPath returns the nearest existing path component. A dangling
// symlink is an error, even when a missing file would otherwise be allowed.
func ExistingPath(path string) (string, error) {
	for {
		info, err := os.Lstat(path)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				if _, err = os.Stat(path); err != nil {
					return "", fmt.Errorf("unresolved symlink: %w", err)
				}
			}
			return path, nil
		}
		parent := filepath.Dir(path)
		if !os.IsNotExist(err) || parent == path {
			return "", err
		}
		path = parent
	}
}

func Load() (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Config{}, err
	}
	if !filepath.IsAbs(home) {
		return Config{}, errors.New("HOME must be an absolute path")
	}
	c := defaults(home)
	path, err := filepath.Abs(Path())
	if err != nil {
		return c, err
	}
	b, err := os.ReadFile(path)
	// Only the default path is optional. A missing explicit config must
	// never widen a restricted workspace to the entire home directory.
	if os.IsNotExist(err) && os.Getenv("EARWIG_CONFIG") == "" {
		component, pathErr := ExistingPath(path)
		if pathErr != nil {
			return c, pathErr
		}
		if component != path {
			return c, nil
		}
	}
	if err != nil {
		return c, err
	}
	// A misspelled workspace_roots must never silently select the entire home.
	if err = toml.NewDecoder(bytes.NewReader(b)).DisallowUnknownFields().Decode(&c); err != nil {
		var missing *toml.StrictMissingError
		if errors.As(err, &missing) {
			return c, fmt.Errorf("%s: unknown setting %q", path, missing.Errors[0].Key())
		}
		return c, fmt.Errorf("%s: %w", path, err)
	}
	err = c.resolve(filepath.Dir(path))
	return c, err
}

func (c *Config) resolve(base string) error {
	for i, root := range c.WorkspaceRoots {
		if strings.TrimSpace(root) == "" {
			return errors.New("workspace_roots contains an empty path")
		}
		c.WorkspaceRoots[i] = absoluteFrom(base, root)
	}
	c.SpoolPath = absoluteFrom(base, c.SpoolPath)
	c.JSONDir = absoluteFrom(base, c.JSONDir)
	c.ClaudeHelper = absoluteFrom(base, c.ClaudeHelper)
	if c.OMP && strings.TrimSpace(c.OMPSessionsPath) == "" {
		return errors.New("omp_sessions_path must not be empty when OMP is enabled")
	}
	c.OMPSessionsPath = absoluteFrom(base, c.OMPSessionsPath)
	if c.SpoolPath == "" {
		return errors.New("spool_path must not be empty")
	}
	if c.OpikURL != "" && strings.TrimSpace(c.OpikProject) == "" {
		return errors.New("opik_project must not be empty when opik_url is configured")
	}
	for name, seconds := range map[string]int{"active_poll_seconds": c.ActivePollSeconds, "idle_poll_seconds": c.IdlePollSeconds} {
		if seconds <= 0 || int64(seconds) > math.MaxInt64/int64(time.Second) {
			return fmt.Errorf("%s must be a positive duration in seconds", name)
		}
	}
	return nil
}

func defaultClaudeHelper() string {
	exe, err := os.Executable()
	if err != nil {
		path, _ := filepath.Abs(filepath.Join("helpers", "claude-reader", "index.mjs"))
		return path
	}
	dir := filepath.Dir(exe)
	if resolved, resolveErr := filepath.EvalSymlinks(exe); resolveErr == nil {
		dir = filepath.Dir(resolved)
	}
	candidates := []string{
		filepath.Join(dir, "..", "libexec", "claude-reader"),
		filepath.Join(dir, "..", "libexec", "earwig", "claude-reader"),
		filepath.Join(dir, "claude-reader"),
		filepath.Join(dir, "helpers", "claude-reader", "index.mjs"),
	}
	for _, candidate := range candidates {
		candidate = filepath.Clean(candidate)
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			return candidate
		}
	}
	return filepath.Clean(candidates[len(candidates)-1])
}

func absoluteFrom(base, path string) string {
	if path == "" {
		return ""
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Clean(filepath.Join(base, path))
}

func CodexSessionsPath() string {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		userHome, _ := os.UserHomeDir()
		home = filepath.Join(userHome, ".codex")
	}
	return filepath.Join(filepath.Clean(home), "sessions")
}

func DefaultOMPSessionsPath() string {
	home, _ := os.UserHomeDir()
	configRoot := os.Getenv("PI_CONFIG_DIR")
	if configRoot == "" {
		configRoot = filepath.Join(home, ".omp")
	} else if !filepath.IsAbs(configRoot) {
		configRoot = filepath.Join(home, configRoot)
	}
	profile, configured := os.LookupEnv("OMP_PROFILE")
	if !configured {
		profile = os.Getenv("PI_PROFILE")
	}
	profile = strings.TrimSpace(profile)
	if profile != "" && profile != "default" {
		return filepath.Join(configRoot, "profiles", filepath.Base(profile), "agent", "sessions")
	}
	if agentDir := os.Getenv("PI_CODING_AGENT_DIR"); agentDir != "" {
		if !filepath.IsAbs(agentDir) {
			agentDir = filepath.Join(home, agentDir)
		}
		return filepath.Join(filepath.Clean(agentDir), "sessions")
	}
	return filepath.Join(filepath.Clean(configRoot), "agent", "sessions")
}

func ClaudeDir() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Clean(dir)
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

func (c Config) WatchPaths() []string {
	var paths []string
	if c.Claude {
		paths = append(paths, filepath.Join(ClaudeDir(), "projects"))
	}
	if c.Codex {
		paths = append(paths, CodexSessionsPath())
	}
	if c.OMP {
		paths = append(paths, c.OMPSessionsPath)
	}
	return paths
}

func Allowed(c Config, cwd string) bool {
	if !filepath.IsAbs(cwd) {
		return false
	}
	for _, root := range c.WorkspaceRoots {
		if rel, err := filepath.Rel(root, cwd); err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}
