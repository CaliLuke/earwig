// Package doctor checks whether Earwig's local runtime dependencies are ready.
package doctor

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/CaliLuke/earwig/internal/config"
	"github.com/CaliLuke/earwig/internal/daemon"
	"github.com/CaliLuke/earwig/internal/exporter"
	"github.com/CaliLuke/earwig/internal/spool"
)

type report struct {
	out      io.Writer
	problems []error
	writeErr error
}

func (r *report) print(format string, args ...any) {
	if r.writeErr == nil {
		_, r.writeErr = fmt.Fprintf(r.out, format, args...)
	}
}

func (r *report) check(label, detail string, err error) {
	if err == nil {
		r.print("[ok] %s: %s\n", label, detail)
		return
	}
	r.problems = append(r.problems, fmt.Errorf("%s: %w", label, err))
	r.print("[error] %s: %v\n", label, err)
}

func Run(cfg config.Config, out io.Writer) error {
	r := report{out: out}
	platform := runtime.GOOS + "/" + runtime.GOARCH
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		r.check("platform", "", fmt.Errorf("unsupported platform %s", platform))
	} else {
		r.check("platform", platform, nil)
	}
	path := config.Path()
	if _, err := os.Stat(path); os.IsNotExist(err) {
		r.check("config", "defaults (no config file)", nil)
	} else {
		r.check("config", path, err)
	}
	if len(cfg.WorkspaceRoots) == 0 {
		r.check("workspace roots", "", errors.New("none configured"))
	}
	for _, root := range cfg.WorkspaceRoots {
		r.check("workspace root", root, checkPath(root, true, false))
	}
	r.providers(cfg)
	captureError, err := readCaptureError(cfg)
	r.check("spool", cfg.SpoolPath, err)
	if captureError != "" {
		r.check("last capture", "", errors.New(captureError))
	}
	if cfg.JSONDir != "" {
		r.check("JSON exporter", cfg.JSONDir, checkPath(cfg.JSONDir, true, true))
	}
	if cfg.OpikURL != "" {
		r.check("Opik exporter", "configured (connectivity checked during sweep)", exporter.ValidateOpikURL(cfg.OpikURL))
	}
	if len(r.problems) == 0 {
		r.print("ready\n")
	} else {
		r.print("not ready: %d problem(s)\n", len(r.problems))
	}
	return errors.Join(errors.Join(r.problems...), r.writeErr)
}

func (r *report) providers(cfg config.Config) {
	if cfg.Claude {
		if filepath.Ext(cfg.ClaudeHelper) == ".mjs" {
			r.check("Claude helper", cfg.ClaudeHelper, checkPath(cfg.ClaudeHelper, false, false))
			node, err := exec.LookPath("node")
			r.check("Node.js", node, err)
		} else {
			helper, err := exec.LookPath(cfg.ClaudeHelper)
			r.check("Claude helper", helper, err)
		}
	}
	if cfg.Codex {
		codex, err := exec.LookPath("codex")
		r.check("Codex CLI", codex, err)
	}
	if cfg.OMP {
		r.check("OMP sessions", cfg.OMPSessionsPath, checkPath(cfg.OMPSessionsPath, true, false))
	}
}

// Output paths may be created on first use. Check their closest existing
// parent without creating any files during diagnostics.
func checkPath(path string, directory, output bool) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("expected an absolute path, got %q", path)
	}
	if output {
		component, err := config.ExistingPath(path)
		if err != nil {
			return err
		}
		directory = directory || component != path
		path = component
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if directory && !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	if !directory && !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if output {
		return checkOutputAccess(path, directory)
	}
	return nil
}

func checkOutputAccess(path string, directory bool) error {
	// POSIX access(2) checks permissions and ACLs without opening a writer.
	const write, search = 2, 1
	if !directory {
		if err := syscall.Access(path, write); err != nil {
			return fmt.Errorf("cannot write %s: %w", path, err)
		}
		// SQLite sidecars and locks live beside the resolved spool.
		resolved, err := spool.ResolvePath(path)
		if err != nil {
			return err
		}
		path = filepath.Dir(resolved)
	}
	if err := syscall.Access(path, write|search); err != nil {
		return fmt.Errorf("cannot create files in %s: %w", path, err)
	}
	return nil
}

func readCaptureError(cfg config.Config) (string, error) {
	path := cfg.SpoolPath
	if err := checkPath(path, false, true); err != nil {
		return "", err
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return "", nil
	}
	store, err := spool.OpenReadOnly(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = store.Close() }()

	return daemon.CaptureError(store, cfg)
}
