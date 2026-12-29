package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClaudeReaderCancellationKillsHelperProcessGroup(t *testing.T) {
	for _, body := range []string{"sleep 3", "sleep 3 & exit 0"} {
		t.Run(body, func(t *testing.T) {
			helper := filepath.Join(t.TempDir(), "hanging-helper")
			if err := os.WriteFile(helper, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()

			started := time.Now()
			_, err := (ClaudeReader{Helper: helper}).List(ctx)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("List error = %v, want context deadline exceeded", err)
			}
			if elapsed := time.Since(started); elapsed > time.Second {
				t.Fatalf("helper process group survived cancellation for %v", elapsed)
			}
		})
	}
}

func TestClaudeReaderReportsStructuredFailure(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "helper")
	if err := os.WriteFile(helper, []byte(`#!/bin/sh
echo '{"error":"session listing limit"}'
echo 'private SDK error' >&2
exit 2
`), 0700); err != nil {
		t.Fatal(err)
	}
	_, err := (ClaudeReader{Helper: helper}).List(t.Context())
	if err == nil || !strings.Contains(err.Error(), "session listing limit") || strings.Contains(err.Error(), "private") {
		t.Fatalf("unexpected diagnostic: %v", err)
	}
}
