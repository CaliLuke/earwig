package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/CaliLuke/earwig/internal/config"
	"github.com/CaliLuke/earwig/internal/exporter"
	"github.com/CaliLuke/earwig/internal/normalizer"
	"github.com/CaliLuke/earwig/internal/provider"
	"github.com/CaliLuke/earwig/internal/spool"
)

type SweepOptions struct{ Session, Provider, CWD string }

type Sweeper struct {
	Config config.Config
	Spool  *spool.Spool
	Log    *log.Logger
}

func (s *Sweeper) note(key string, value any) {
	if err := s.Spool.SetHealth(key, value); err != nil && s.Log != nil {
		s.Log.Printf("record %s: %v", key, err)
	}
}

func (s *Sweeper) noteError(ctx context.Context, key string, err error) {
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	if err == nil {
		s.note(key, nil)
	} else {
		s.note(key, err.Error())
	}
}

func (s *Sweeper) Sweep(ctx context.Context, opts SweepOptions) error {
	s.note("last_sweep_started", time.Now())
	err := s.capture(ctx, opts)
	// A deadline reached while exporting belongs to the exporter alone.
	if captureErr := ctx.Err(); captureErr != nil && !errors.Is(err, captureErr) {
		err = errors.Join(err, captureErr)
	}
	// Drain already captured turns even if one of the providers failed.
	for _, dest := range Exporters(s.Config) {
		if ctx.Err() != nil {
			break
		}
		exportErr := exporter.DrainContext(ctx, s.Spool, dest)
		if errors.Is(exportErr, spool.ErrExportsBusy) {
			// The active drain owns its health record. New rows stay pending.
			continue
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return context.Canceled
		}
		s.noteError(ctx, "exporter_"+dest.Name()+"_behind", exportErr)
		if exportErr != nil && s.Log != nil {
			s.Log.Printf("exporter %s behind: %v", dest.Name(), exportErr)
		}
	}
	// A normal daemon shutdown is neither a successful nor a failed sweep.
	if errors.Is(ctx.Err(), context.Canceled) {
		return context.Canceled
	}
	completed := time.Now()
	s.note("last_sweep_completed", completed)
	if err == nil {
		// A session hook can succeed without reading anything. Only a
		// provider-wide sweep can establish recovery.
		if opts.Session != "" {
			return nil
		}
		s.note("last_sweep_success", completed)
	}
	s.noteError(ctx, "last_sweep_error", err)
	return err
}

// CaptureError includes outstanding failures from enabled providers that
// were not part of the most recent targeted sweep.
func CaptureError(store *spool.Spool, cfg config.Config) (string, error) {
	last, err := store.HealthString("last_sweep_error")
	if err != nil || last != "" {
		return last, err
	}
	var failures []string
	for _, provider := range []struct {
		key     string
		enabled bool
	}{{"claude_error", cfg.Claude}, {"codex_error", cfg.Codex}, {"omp_error", cfg.OMP}} {
		if !provider.enabled {
			continue
		}
		value, err := store.HealthString(provider.key)
		if err != nil {
			return "", err
		}
		if value != "" {
			failures = append(failures, value)
		}
	}
	return strings.Join(failures, "\n"), nil
}

func Exporters(cfg config.Config) []exporter.Exporter {
	var destinations []exporter.Exporter
	if cfg.JSONDir != "" {
		destinations = append(destinations, exporter.JSONDir{Dir: cfg.JSONDir})
	}
	if cfg.OpikURL != "" {
		destinations = append(destinations, exporter.Opik{URL: cfg.OpikURL, ProjectName: cfg.OpikProject})
	}
	return destinations
}

func (s *Sweeper) capture(ctx context.Context, opts SweepOptions) error {
	if len(s.Config.WorkspaceRoots) == 0 || ctx.Err() != nil {
		return ctx.Err()
	}
	requested := func(name string) bool { return ctx.Err() == nil && (opts.Provider == "" || opts.Provider == name) }
	record := func(key string, err error) {
		if opts.Session == "" || err != nil {
			s.noteError(ctx, key, err)
		}
	}
	var claudeErr, codexErr, ompErr error
	if s.Config.Claude && requested("claude") {
		claudeCtx, cancel := context.WithTimeout(ctx, provider.DefaultClaudeTimeout())
		reader := provider.ClaudeReader{Helper: s.Config.ClaudeHelper}
		if opts.Session != "" && opts.CWD != "" {
			// Hooks supply both fields, so avoid a global list on the synchronous path.
			if config.Allowed(s.Config, opts.CWD) {
				claudeErr = s.captureSession(claudeCtx, normalizer.SourceClaude, reader, provider.Session{ID: opts.Session, CWD: opts.CWD})
			}
		} else {
			claudeErr = s.captureSessions(claudeCtx, normalizer.SourceClaude, reader, opts.Session)
		}
		cancel()
		record("claude_error", claudeErr)
	}
	if s.Config.Codex && requested("codex") {
		codexErr = s.captureCodex(ctx, opts.Session)
		record("codex_error", codexErr)
	}
	if s.Config.OMP && requested("omp") {
		reader := provider.OMPReader{Root: s.Config.OMPSessionsPath}
		ompErr = s.captureSessions(ctx, normalizer.SourceOMP, reader, opts.Session)
		record("omp_error", ompErr)
	}
	return errors.Join(claudeErr, codexErr, ompErr)
}

func (s *Sweeper) captureCodex(ctx context.Context, session string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	client, err := provider.StartCodex(ctx, home)
	if err != nil {
		return fmt.Errorf("start Codex: %w", err)
	}
	reader := &codexReader{CodexClient: client, home: home}
	defer func() { reader.Close() }()
	return s.captureSessions(ctx, normalizer.SourceCodex, reader, session)
}

// A dead app-server must not strand every older thread behind the one
// that killed it. Reconnect on demand, at most once per sweep.
type codexReader struct {
	*provider.CodexClient
	home               string
	restart, restarted bool
}

var errProviderUnavailable = errors.New("provider unavailable")

func (r *codexReader) Read(ctx context.Context, session provider.Session) (normalizer.Transcript, error) {
	if r.restart {
		r.Close()
		client, err := provider.StartCodex(ctx, r.home)
		if err != nil {
			return normalizer.Transcript{}, fmt.Errorf("%w: restart Codex: %w", errProviderUnavailable, err)
		}
		r.CodexClient = client
		r.restart, r.restarted = false, true
	}
	t, err := r.CodexClient.Read(ctx, session)
	if errors.Is(err, provider.ErrCodexTransport) {
		if r.restarted {
			return t, fmt.Errorf("%w: %w", errProviderUnavailable, err)
		}
		r.restart = true
	}
	return t, err
}

type sessionReader interface {
	List(context.Context) ([]provider.Session, error)
	Read(context.Context, provider.Session) (normalizer.Transcript, error)
}

func (s *Sweeper) captureSessions(ctx context.Context, source string, reader sessionReader, target string) error {
	var failures []error
	sessions, err := reader.List(ctx)
	if err != nil {
		failures = append(failures, fmt.Errorf("list %s sessions: %w", source, err))
	}
	for _, session := range sessions {
		if ctx.Err() != nil {
			failures = append(failures, ctx.Err())
			break
		}
		if (target != "" && target != session.ID) || !config.Allowed(s.Config, session.CWD) {
			continue
		}
		// A targeted hook can race a coarse provider timestamp.
		if target == "" {
			changed, err := s.Spool.SessionNeedsSweep(source, session.ID, session.LastModified)
			if err != nil {
				failures = append(failures, err)
				break
			}
			if !changed {
				continue
			}
		}
		if err := s.captureSession(ctx, source, reader, session); err != nil {
			failures = append(failures, err)
			if ctx.Err() != nil || errors.Is(err, errProviderUnavailable) {
				break
			}
		}
	}
	return errors.Join(failures...)
}

func (s *Sweeper) captureSession(ctx context.Context, source string, reader sessionReader, session provider.Session) error {
	started := time.Now()
	t, err := reader.Read(ctx, session)
	if err != nil {
		return fmt.Errorf("read %s session %s: %w", source, session.ID, err)
	}
	// A stale list entry cannot authorize a different session or workspace.
	cwd, _ := t.Session["cwd"].(string)
	if t.Source != source || t.Session["id"] != session.ID || !config.Allowed(s.Config, cwd) {
		return fmt.Errorf("read %s session %s: unexpected identity or workspace", source, session.ID)
	}
	return s.store(t, started)
}

func (s *Sweeper) store(t normalizer.Transcript, started time.Time) error {
	warning, err := s.gap(t)
	if err != nil {
		return err
	}
	if _, err = s.Spool.UpsertTranscriptWithGap(t, started, warning != ""); err != nil {
		return err
	}
	if warning != "" {
		id, _ := t.Session["id"].(string)
		s.note("gap_"+id, warning)
		if s.Log != nil {
			s.Log.Print(warning)
		}
	}
	return nil
}

func (s *Sweeper) gap(t normalizer.Transcript) (string, error) {
	compactions, _ := t.Session["compactions"].([]any)
	if t.Source != normalizer.SourceClaude || len(compactions) == 0 {
		return "", nil
	}
	sid, _ := t.Session["id"].(string)
	state, found, err := s.Spool.Session(t.Source, sid)
	if err != nil || !found {
		return "", err
	}
	for _, v := range compactions {
		m, _ := v.(map[string]any)
		if normalizer.TimestampMS(m["timestamp"], 0) > state.LastSweptMS {
			return fmt.Sprintf("GAP WARNING: Claude session %s compacted at %v after last sweep %d", sid, m["timestamp"], state.LastSweptMS), nil
		}
	}
	return "", nil
}
