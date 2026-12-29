package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"github.com/CaliLuke/earwig/internal/config"
	"github.com/CaliLuke/earwig/internal/daemon"
	"github.com/CaliLuke/earwig/internal/hooks"
	"github.com/CaliLuke/earwig/internal/provider"
	"github.com/CaliLuke/earwig/internal/spool"
)

var (
	version   = "dev"
	commit    = "none"
	buildDate = "unknown"
)

type application struct {
	in       io.Reader
	out      io.Writer
	err      io.Writer
	cfg      *config.Config
	spool    *spool.Spool
	exitCode int
}

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func runCLI(args []string, in io.Reader, out, errOut io.Writer) int {
	app := &application{in: in, out: out, err: errOut}
	defer app.close()

	// A managed hook must never block Claude on capture failure.
	if len(args) > 0 && args[0] == "hook" {
		if err := app.runHook(args[1:]); err != nil {
			_, _ = fmt.Fprintln(errOut, "earwig:", err)
		}
		return 0
	}

	root := newRootCommand(app)
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		if app.exitCode != 0 {
			return app.exitCode
		}
		return 1
	}
	return app.exitCode
}

func (a *application) config() (config.Config, error) {
	if a.cfg == nil {
		cfg, err := config.Load()
		if err != nil {
			return config.Config{}, err
		}
		a.cfg = &cfg
	}
	return *a.cfg, nil
}

func (a *application) openSpool() (*spool.Spool, error) {
	if a.spool == nil {
		cfg, err := a.config()
		if err != nil {
			return nil, err
		}
		a.spool, err = spool.Open(cfg.SpoolPath)
		if err != nil {
			return nil, err
		}
	}
	return a.spool, nil
}

func (a *application) sweeper() (*daemon.Sweeper, error) {
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	store, err := a.openSpool()
	if err != nil {
		return nil, err
	}
	return &daemon.Sweeper{
		Config: cfg,
		Spool:  store,
		Log:    log.New(a.err, "earwig: ", log.LstdFlags),
	}, nil
}

func (a *application) close() {
	if a.spool != nil {
		_ = a.spool.Close()
	}
}

func (a *application) runHook(args []string) error {
	if len(args) != 2 || args[0] != "claude" || args[1] != hooks.ManagedArgument {
		return fmt.Errorf("invalid managed hook invocation")
	}
	input, err := hooks.ReadInput(a.in)
	if err != nil {
		return err
	}
	if !provider.ValidClaudeID(input.SessionID) {
		return fmt.Errorf("invalid Claude session ID")
	}
	return a.sweep(context.Background(), daemon.SweepOptions{Session: input.SessionID, Provider: "claude", CWD: input.CWD})
}

func (a *application) sweep(ctx context.Context, opts daemon.SweepOptions) error {
	sw, err := a.sweeper()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	return sw.Sweep(ctx, opts)
}
