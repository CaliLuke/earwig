package exporter

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/CaliLuke/earwig/internal/spool"
)

// Publish returns an error for exactly one trace, so the drain can isolate
// invalid payloads without guessing how much of a batch was accepted.
type Exporter interface {
	Name() string
	TargetKey() string
	Publish(context.Context, *spool.Spool, spool.Row) error
}

type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

func isPermanent(err error) bool {
	var target permanentError
	return errors.As(err, &target)
}

func DrainContext(ctx context.Context, s *spool.Spool, e Exporter) error {
	release, err := s.LockExports()
	if err != nil {
		return err
	}
	defer release()
	err = drainPending(ctx, s, e)
	first, lookupErr := s.LatestQuarantine(e.Name(), e.TargetKey())
	if first != nil {
		lookupErr = fmt.Errorf("%s has quarantined traces; most recent is %s: %s", e.Name(), first.TraceUUID, first.Error)
	}
	return errors.Join(err, lookupErr)
}

// Limit retained payloads and checkpoint successful writes regularly, even
// when the sweep ends early. Never hold a SQLite transaction across network IO.
func drainPending(ctx context.Context, s *spool.Spool, e Exporter) error {
	const pageSize = 25
	for remaining := 500; remaining > 0; remaining -= pageSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, err := s.PendingFor(e.Name(), e.TargetKey(), pageSize)
		if err != nil {
			return err
		}
		succeeded, exportErr := exportPage(ctx, s, e, rows)
		if len(succeeded) > 0 {
			if err := s.MarkExported(e.Name(), succeeded, time.Now()); err != nil {
				return errors.Join(exportErr, err)
			}
		}
		if exportErr != nil || len(rows) < pageSize {
			return exportErr
		}
	}
	return nil
}

func exportPage(ctx context.Context, s *spool.Spool, e Exporter, rows []spool.Row) ([]spool.Row, error) {
	var succeeded []spool.Row
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return succeeded, err
		}
		err := e.Publish(ctx, s, row)
		if err == nil {
			succeeded = append(succeeded, row)
			continue
		}
		if ctx.Err() != nil {
			return succeeded, ctx.Err()
		}
		permanent := isPermanent(err)
		if recordErr := s.RecordExportFailure(e.Name(), e.TargetKey(), row, err, permanent, time.Now()); recordErr != nil {
			return succeeded, errors.Join(err, fmt.Errorf("record %s failure for trace %s: %w", e.Name(), row.TraceUUID, recordErr))
		}
		if !permanent {
			return succeeded, fmt.Errorf("%s trace %s: %w", e.Name(), row.TraceUUID, err)
		}
	}
	return succeeded, nil
}
