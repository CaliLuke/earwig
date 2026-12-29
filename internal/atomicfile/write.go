// Package atomicfile publishes complete private files without following a
// destination symlink or exposing partial writes to concurrent readers.
package atomicfile

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
)

func Write(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return WriteAt(root, filepath.Base(path), data)
}

func WriteAt(root *os.Root, path string, data []byte) error {
	tmp := filepath.Join(filepath.Dir(path), ".earwig-"+rand.Text())
	file, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmp) }()
	_, writeErr := file.Write(data)
	if err = errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, path)
}
