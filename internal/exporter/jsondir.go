package exporter

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/CaliLuke/earwig/internal/atomicfile"
	"github.com/CaliLuke/earwig/internal/spool"
)

type JSONDir struct{ Dir string }

func (j JSONDir) Name() string      { return "jsondir" }
func (j JSONDir) TargetKey() string { return filepath.Clean(j.Dir) }

func (j JSONDir) open() (*os.Root, error) {
	if err := os.MkdirAll(j.Dir, 0700); err != nil {
		return nil, err
	}
	return os.OpenRoot(j.Dir)
}

func (j JSONDir) Publish(_ context.Context, _ *spool.Spool, row spool.Row) error {
	root, err := j.open()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return writeJSON(root, row)
}

// ExportAll takes a read-only snapshot, independent of automatic delivery
// checkpoints. A turn already delivered to another directory is still included.
func ExportAll(s *spool.Spool, dir string) (int, error) {
	release, err := s.LockExports()
	if err != nil {
		return 0, err
	}
	defer release()
	root, err := (JSONDir{Dir: dir}).open()
	if err != nil {
		return 0, fmt.Errorf("prepare export directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	return s.WalkRows(func(row spool.Row) error { return writeJSON(root, row) })
}

func writeJSON(root *os.Root, row spool.Row) error {
	for _, part := range []string{row.Provider, row.SessionID, row.TraceUUID} {
		if !filepath.IsLocal(part) || part == "." || filepath.Base(part) != part {
			return permanentError{fmt.Errorf("invalid JSON export path component %q", part)}
		}
	}
	dir := filepath.Join(row.Provider, row.SessionID)
	if err := root.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return atomicfile.WriteAt(root, filepath.Join(dir, row.TraceUUID+".json"), append([]byte(row.Payload), '\n'))
}
