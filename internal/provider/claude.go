package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/CaliLuke/earwig/internal/normalizer"
)

type ClaudeReader struct{ Helper string }

func (r ClaudeReader) command(ctx context.Context, args ...string) ([]byte, error) {
	if r.Helper == "" {
		return nil, fmt.Errorf("claude helper missing: configure claude_helper (expected SDK 0.3.217)")
	}
	var c *exec.Cmd
	if filepath.Ext(r.Helper) == ".mjs" {
		c = processCommand(ctx, "node", append([]string{r.Helper}, args...)...)
	} else {
		c = processCommand(ctx, r.Helper, args...)
	}
	// Drain stdout before Wait so cancellation still kills descendants
	// holding the pipe open after the helper itself exits.
	out, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = c.Start(); err != nil {
		return nil, err
	}
	b, readErr := io.ReadAll(out)
	waitErr := c.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if waitErr != nil && readErr == nil && len(b) <= 1024 {
		var failure struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &failure) == nil && failure.Error != "" {
			return nil, fmt.Errorf("claude reader: %s: %w", failure.Error, waitErr)
		}
	}
	return b, errors.Join(readErr, waitErr)
}

func (r ClaudeReader) List(ctx context.Context) ([]Session, error) {
	b, err := r.command(ctx, "list")
	if err != nil {
		return nil, err
	}
	var sessions []Session
	if err := json.Unmarshal(b, &sessions); err != nil {
		return nil, fmt.Errorf("decoding Claude session list: %w", err)
	}
	if sessions == nil {
		return nil, errors.New("claude helper contract drift: expected session array")
	}
	return sessions, nil
}

func (r ClaudeReader) Read(ctx context.Context, session Session) (normalizer.Transcript, error) {
	if !ValidClaudeID(session.ID) {
		return normalizer.Transcript{}, errors.New("invalid Claude session ID")
	}
	b, err := r.command(ctx, "read", session.ID, "--dir", session.CWD)
	if err != nil {
		return normalizer.Transcript{}, err
	}
	var raw struct {
		Info     map[string]any `json:"info"`
		Messages []any          `json:"messages"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return normalizer.Transcript{}, fmt.Errorf("decoding Claude session: %w", err)
	}
	if raw.Info == nil || raw.Messages == nil {
		return normalizer.Transcript{}, errors.New("claude helper contract drift: expected info and messages")
	}
	return normalizer.NormalizeClaude(raw.Info, raw.Messages)
}

func DefaultClaudeTimeout() time.Duration { return 120 * time.Second }
