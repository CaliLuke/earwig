package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/CaliLuke/earwig/internal/config"
	"github.com/CaliLuke/earwig/internal/daemon"
	"github.com/CaliLuke/earwig/internal/exporter"
	"github.com/CaliLuke/earwig/internal/spool"
)

func newPruneCommand(app *application) *cobra.Command {
	var duration time.Duration
	cmd := &cobra.Command{
		Use:     "prune",
		Short:   "Remove old turns that are not protected upstream",
		GroupID: maintenanceGroup,
		Args:    cobra.NoArgs,
		PreRunE: func(_ *cobra.Command, _ []string) error {
			if duration <= 0 {
				return fmt.Errorf("--older-than must be a positive duration such as 720h")
			}
			return nil
		},
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := app.config()
			if err != nil {
				return err
			}
			store, err := app.openSpool()
			if err != nil {
				return err
			}
			before := time.Now().Add(-duration)
			receipts, err := store.OpikReceiptsBefore(before)
			if err != nil {
				return err
			}
			target := exporter.Opik{URL: cfg.OpikURL, ProjectName: cfg.OpikProject}
			protected, err := target.CheckRetention(receipts)
			if err != nil {
				return fmt.Errorf("cannot verify upstream retention state: %w", err)
			}
			count, err := store.PruneVerified(before, protected, receipts)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(app.out, "Pruned %d %s.\n", count, plural(int(count), "turn", "turns"))
			return err
		},
	}
	cmd.Flags().DurationVar(&duration, "older-than", 0, "prune turns older than this duration (for example 720h)")
	_ = cmd.MarkFlagRequired("older-than")
	return cmd
}

func newExportCommand(app *application) *cobra.Command {
	var directory string
	var storedOnly bool
	cmd := &cobra.Command{
		Use:     "export",
		Short:   "Export captured turns",
		Long:    "Capture available sessions, then export every captured turn to a JSON directory.",
		GroupID: inspectGroup,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			sw, err := app.sweeper()
			if err != nil {
				return err
			}
			var captureErr error
			if !storedOnly {
				// Explicit snapshots must leave automatic checkpoints alone.
				sw.Config.JSONDir = ""
				sw.Config.OpikURL = ""
				ctx, cancel := context.WithTimeout(cmd.Context(), 3*time.Minute)
				defer cancel()
				captureErr = sw.Sweep(ctx, daemon.SweepOptions{})
			}
			exported, exportErr := exporter.ExportAll(sw.Spool, directory)
			if exportErr != nil {
				return errors.Join(
					fmt.Errorf("export stopped after %d %s: %w", exported, plural(exported, "turn", "turns"), exportErr),
					captureErr,
				)
			}
			if _, err = fmt.Fprintf(app.out, "Exported %s %s to %s.\n", comma(exported), plural(exported, "turn", "turns"), directory); err != nil {
				return errors.Join(err, captureErr)
			}
			if captureErr != nil {
				return fmt.Errorf("capture before export failed: %w", captureErr)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&storedOnly, "stored-only", false, "export the current spool without capturing new data")
	cmd.Flags().StringVar(&directory, "dir", "", "directory to receive all captured turns as JSON files")
	_ = cmd.MarkFlagRequired("dir")
	cmd.AddCommand(newOpikExportCommand(app))
	return cmd
}

func newOpikExportCommand(app *application) *cobra.Command {
	var opikURL, project string
	var sessionIDs []string
	cmd := &cobra.Command{
		Use:   "opik",
		Short: "Export selected captured sessions to Opik",
		Long: "Export only the selected sessions from Earwig's existing local spool directly to Opik. " +
			"Session IDs may be full IDs or globally unique prefixes. This command does not capture new data or export unrelated pending sessions.",
		Example: "  earwig export opik --url https://opik.example.ts.net --session 019fb35e\n" +
			"  earwig export opik --url https://opik.example.ts.net --project review --session 019fb35e --session 029fb35e",
		Args: cobra.NoArgs,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			// Let Cobra report its native required-flag errors before
			// validating values that were actually provided.
			if !cmd.Flags().Changed("url") || !cmd.Flags().Changed("session") {
				return nil
			}
			opikURL = strings.TrimSpace(opikURL)
			project = strings.TrimSpace(project)
			if project == "" {
				return fmt.Errorf("--project must not be empty")
			}
			for index := range sessionIDs {
				sessionIDs[index] = strings.TrimSpace(sessionIDs[index])
				if len(sessionIDs[index]) < 4 {
					return fmt.Errorf("--session values must contain at least 4 characters")
				}
			}
			return exporter.ValidateOpikURL(opikURL)
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			store, err := app.openSpool()
			if err != nil {
				return err
			}
			release, err := store.LockExports()
			if err != nil {
				return err
			}
			defer release()
			selected, err := resolveSessions(store, sessionIDs)
			if err != nil {
				return err
			}
			target := exporter.Opik{URL: opikURL, ProjectName: project}
			count := 0
			for _, session := range selected {
				rows, rowsErr := store.RowsForSession(session.Provider, session.SessionID)
				if rowsErr != nil {
					return fmt.Errorf("load session %s: %w", session.SessionID, rowsErr)
				}
				for _, row := range rows {
					if err = target.Publish(cmd.Context(), store, row); err != nil {
						return fmt.Errorf("export selected sessions to Opik stopped after %d turns: %w", count, err)
					}
					count++
				}
			}
			_, err = fmt.Fprintf(
				app.out,
				"Exported %s %s from %s %s to Opik project %q.\n",
				comma(count),
				plural(count, "turn", "turns"),
				comma(len(selected)),
				plural(len(selected), "session", "sessions"),
				project,
			)
			return err
		},
	}
	cmd.Flags().StringVar(&opikURL, "url", "", "Opik base URL")
	cmd.Flags().StringVarP(&project, "project", "p", config.Default().OpikProject, "Opik project name")
	cmd.Flags().StringArrayVarP(&sessionIDs, "session", "s", nil, "session ID or unique prefix (repeat for multiple sessions)")
	_ = cmd.MarkFlagRequired("url")
	_ = cmd.MarkFlagRequired("session")
	_ = cmd.RegisterFlagCompletionFunc("session", func(_ *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return completeSessionIDs(app, toComplete)
	})
	return cmd
}

// Resolve every selector before sending any data to the remote project.
func resolveSessions(store *spool.Spool, ids []string) ([]spool.CapturedSession, error) {
	var selected []spool.CapturedSession
	seen := make(map[[2]string]bool)
	for _, id := range ids {
		session, err := store.FindSession(id)
		if err != nil {
			return nil, fmt.Errorf("resolve session %q: %w", id, err)
		}
		if session.Turns == 0 {
			return nil, fmt.Errorf("session %s has no captured turns to export", session.SessionID)
		}
		key := [2]string{session.Provider, session.SessionID}
		if !seen[key] {
			seen[key] = true
			selected = append(selected, session)
		}
	}
	return selected, nil
}
