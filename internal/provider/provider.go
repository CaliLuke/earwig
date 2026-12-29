package provider

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"syscall"
)

// Session is the minimum discovery metadata needed to plan a sweep.
type Session struct {
	ID           string `json:"id"`
	CWD          string `json:"cwd"`
	path         string
	LastModified any `json:"last_modified"`
}

var claudeID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var codexID = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)

func ValidClaudeID(v string) bool { return claudeID.MatchString(v) }
func ValidCodexID(v string) bool  { return codexID.MatchString(v) }

func ValidOMPID(v string) bool { return claudeID.MatchString(v) }

// Cancel the entire helper process group, including children holding open pipes.
func processCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, name, args...)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error {
		if c.Process == nil {
			return os.ErrProcessDone
		}
		if err := syscall.Kill(-c.Process.Pid, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
	return c
}
