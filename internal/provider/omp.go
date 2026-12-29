package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/CaliLuke/earwig/internal/normalizer"
)

var errNotOMPSession = errors.New("not an OMP session file")

type OMPFile struct {
	Header       map[string]any
	Entries      []any
	LastModified int64
}

type OMPReader struct{ Root string }

func (r OMPReader) List(ctx context.Context) ([]Session, error) {
	// WalkDir skips symlinks. Follow only the configured root, never links
	// discovered under it.
	root, resolveErr := filepath.EvalSymlinks(r.Root)
	if errors.Is(resolveErr, os.ErrNotExist) {
		return []Session{}, nil
	}
	if resolveErr != nil {
		return nil, resolveErr
	}
	var sessions []Session
	var readErrors []error
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			readErrors = append(readErrors, walkErr)
			return nil
		}
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			return nil
		}
		file, err := readOMP(ctx, path, false)
		if errors.Is(err, errNotOMPSession) {
			return nil
		}
		if err != nil {
			readErrors = append(readErrors, fmt.Errorf("read OMP session header %s: %w", path, err))
			return nil
		}
		sessions = append(sessions, Session{
			ID:           stringValue(file.Header["id"]),
			CWD:          stringValue(file.Header["cwd"]),
			path:         path,
			LastModified: file.LastModified,
		})
		return nil
	})
	if err != nil {
		readErrors = append(readErrors, err)
	}
	return sessions, errors.Join(readErrors...)
}

func (r OMPReader) Read(ctx context.Context, session Session) (normalizer.Transcript, error) {
	file, err := readOMP(ctx, session.path, true)
	if err != nil {
		return normalizer.Transcript{}, err
	}
	return normalizer.NormalizeOMP(file.Header, file.Entries, file.LastModified)
}

func readOMP(ctx context.Context, path string, includeEntries bool) (OMPFile, error) {
	input, err := os.Open(path)
	if err != nil {
		return OMPFile{}, err
	}
	defer func() { _ = input.Close() }()

	info, err := input.Stat()
	if err != nil {
		return OMPFile{}, err
	}
	result := OMPFile{Entries: []any{}, LastModified: info.ModTime().UnixMilli()}
	var title map[string]any
	reader := bufio.NewReader(input)
	for lineNumber := 1; ; lineNumber++ {
		if ctx.Err() != nil {
			return OMPFile{}, ctx.Err()
		}
		line, readErr := reader.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return OMPFile{}, readErr
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var entry map[string]any
			if decodeErr := json.Unmarshal(trimmed, &entry); decodeErr != nil {
				// OMP may still be appending the final unterminated record.
				if readErr == io.EOF {
					break
				}
				// Other JSONL artifacts share this tree. Once a session header
				// is known, skipping a broken record could sever the parent chain.
				if result.Header == nil {
					continue
				}
				return OMPFile{}, fmt.Errorf("invalid OMP entry at line %d: %w", lineNumber, decodeErr)
			}
			if result.Header != nil {
				if entry == nil {
					return OMPFile{}, fmt.Errorf("null OMP entry at line %d", lineNumber)
				}
				result.Entries = append(result.Entries, entry)
			} else if entry["type"] == "title" {
				title = entry
			} else {
				if entry["type"] != "session" || !ValidOMPID(stringValue(entry["id"])) {
					return OMPFile{}, errNotOMPSession
				}
				result.Header = entry
				applyOMPTitle(entry, title)
				if !includeEntries {
					return result, nil
				}
			}
		}
		if readErr == io.EOF {
			break
		}
	}
	if result.Header == nil {
		return OMPFile{}, errNotOMPSession
	}
	return result, nil
}

func applyOMPTitle(header, title map[string]any) {
	if current := stringValue(title["title"]); current != "" {
		header["title"] = current
	}
	if source := stringValue(title["source"]); source != "" {
		header["titleSource"] = source
	}
}

func stringValue(value any) string {
	text, _ := value.(string)
	return text
}
