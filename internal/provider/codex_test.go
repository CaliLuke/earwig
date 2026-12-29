package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Exercise the real stdio client and subprocess lifecycle without a Codex home.
func fakeCodex(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nset -eu\n" + body
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return dir
}

const handshake = `
read -r init
echo "$init" > requests
echo '{"method":"notification"}'
echo '{"id":1,"result":{}}'
read -r ready
echo "$ready" >> requests
`

func TestCodexHomeResolvesBeforeChangingDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	expected, err := filepath.Abs("relative-home")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", "relative-home")
	t.Setenv("EXPECTED_HOME", expected)
	dir := fakeCodex(t, `[ "$CODEX_HOME" = "$EXPECTED_HOME" ] || exit 1
`+handshake+`read -r until_closed`)
	client, err := StartCodex(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	client.Close()
}

func TestCodexListDiscoversAllDirectoriesWithPagination(t *testing.T) {
	dir := fakeCodex(t, handshake+`
read -r first
echo "$first" >> requests
echo '{"id":2,"result":{"data":[{"id":"thread-1","cwd":"/workspace","updatedAt":1784244000}],"nextCursor":"page-2"}}'
read -r second
echo "$second" >> requests
echo '{"id":3,"result":{"data":[{"id":"thread-2","cwd":"/other","updated_at":1784244001000}]}}'
read -r thread
echo "$thread" >> requests
echo '{"id":4,"result":{"thread":{"id":"thread-1","cwd":"/workspace","updated_at":1784244000, "turns":[]}}}'
read -r turns
echo "$turns" >> requests
echo '{"id":5,"result":{"data":[{"id":"turn-1","status":"completed"}],"nextCursor":"turn-page-2"}}'
read -r turns
echo "$turns" >> requests
echo '{"id":6,"result":{"data":[{"id":"turn-2","status":"completed"}]}}'
read -r items
echo "$items" >> requests
echo '{"id":7,"result":{"data":[{"turnId":"turn-1","item":{"id":"item-1","type":"plan"}},{"turnId":"turn-2","item":{"id":"item-2","type":"plan"}}],"nextCursor":"item-page-2"}}'
read -r items
echo "$items" >> requests
echo '{"id":8,"result":{"data":[{"turnId":"turn-1","item":{"id":"item-3","type":"plan"}}]}}'
`)
	ctx := t.Context()
	client, err := StartCodex(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	items, err := client.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].CWD != "/workspace" || items[1].LastModified != int64(1784244001000) {
		t.Fatalf("unexpected listing: %+v", items)
	}
	thread, err := client.Read(ctx, items[0])
	if err != nil || thread.Session["updated_at"] != items[0].LastModified {
		t.Fatalf("read and list disagree: %+v %v", thread, err)
	}
	if len(thread.Turns) != 2 || len(thread.Turns[0].Trajectory) != 2 || len(thread.Turns[1].Trajectory) != 1 ||
		thread.Turns[0].Trajectory[0]["id"] != "item-1" || thread.Turns[0].Trajectory[1]["id"] != "item-3" || thread.Turns[1].Trajectory[0]["id"] != "item-2" {
		t.Fatalf("unexpected turn items: %+v", thread.Turns)
	}
	assertCodexRequests(t, dir)
}

func assertCodexRequests(t *testing.T, dir string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "requests"))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	for i, want := range []string{"initialize", "initialized", "thread/list", "thread/list", "thread/read", "thread/turns/list", "thread/turns/list", "thread/items/list", "thread/items/list"} {
		var req struct {
			Method string
			Params map[string]any
		}
		if err := dec.Decode(&req); err != nil || req.Method != want {
			t.Fatalf("request %d: %+v %v", i, req, err)
		}
		if _, ok := req.Params["cwd"]; ok {
			t.Fatalf("exact cwd filter: %+v", req)
		}
		if i == 4 && req.Params["includeTurns"] != false || i >= 5 && req.Params["sortDirection"] != "asc" || (i == 5 || i == 6) && req.Params["itemsView"] != "notLoaded" {
			t.Fatalf("incorrect params %d: %+v", i, req)
		}
		if req.Params["cursor"] != map[int]any{3: "page-2", 6: "turn-page-2", 8: "item-page-2"}[i] {
			t.Fatalf("bad cursor: %+v", req)
		}
	}
}

func TestCodexServerFailureReturnsImmediately(t *testing.T) {
	dir := fakeCodex(t, "read -r init\nexit 1\n")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := StartCodex(ctx, dir); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("early exit error: %v", err)
	}
}

func TestCodexCanceledReadStopsProcessGroup(t *testing.T) {
	dir := fakeCodex(t, handshake+"read -r request\nsleep 10\n")
	client, err := StartCodex(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = client.List(ctx)
	client.Close()
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("cancellation took %v: %v", time.Since(start), err)
	}
}

func TestCodexListRejectsSchemaDriftAndRepeatedCursors(t *testing.T) {
	for _, result := range []string{`{}`, `{"data":[],"nextCursor":"again"}`} {
		dir := fakeCodex(t, handshake+`
for id in 2 3; do
    read -r req
    echo '{"id":'"$id"',"result":`+result+`}'
done
`)
		client, err := StartCodex(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.List(t.Context())
		client.Close()
		if err == nil || errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("bad listing %s: %v", result, err)
		}
	}
}

func TestCodexRapidChildrenAreWaitedExactlyOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper is a POSIX shell script")
	}
	installCodexTestHelper(t)

	const childCount = 1000
	workingDirectory := t.TempDir()
	for index := 0; index < childCount; index++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		client, err := StartCodex(ctx, workingDirectory)
		if err != nil {
			cancel()
			t.Fatalf("start child %d: %v", index, err)
		}
		command := client.cmd
		client.Close()
		cancel()
		if command.ProcessState == nil {
			t.Fatalf("child %d was terminated but not waited for", index)
		}
	}
}

func TestCodexCancellationWaitsForRunningChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper is a POSIX shell script")
	}
	installCodexTestHelper(t)

	ctx, cancel := context.WithCancel(context.Background())
	client, err := StartCodex(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	client.Close()
	if client.cmd.ProcessState == nil {
		t.Fatal("cancelled child was not waited for")
	}
}

func TestCodexConcurrentCloseAndChildCompletionWaitOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper is a POSIX shell script")
	}
	installCodexTestHelper(t)
	t.Setenv("EARWIG_CODEX_TEST_MODE", "natural-exit")
	client, err := StartCodex(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)

	var closes sync.WaitGroup
	closes.Add(20)
	for index := 0; index < 20; index++ {
		go func() {
			defer closes.Done()
			client.Close()
		}()
	}
	closes.Wait()
	if client.cmd.ProcessState == nil {
		t.Fatal("naturally exiting child was not waited for")
	}
}

func TestCodexStartupFailureDoesNotCreateAChild(t *testing.T) {
	emptyPath := t.TempDir()
	t.Setenv("PATH", emptyPath)
	client, err := StartCodex(context.Background(), t.TempDir())
	if err == nil || client != nil {
		t.Fatalf("StartCodex = (%v, %v), want executable lookup failure", client, err)
	}
	if !strings.Contains(err.Error(), "executable file not found") {
		t.Fatalf("startup error = %v", err)
	}
}

func TestCodexInitializationFailureReapsStartedChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper is a POSIX shell script")
	}
	installCodexTestHelper(t)
	pidPath := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("EARWIG_CODEX_TEST_MODE", "crash")
	t.Setenv("EARWIG_CODEX_TEST_PID", pidPath)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	client, err := StartCodex(ctx, t.TempDir())
	if err == nil || client != nil {
		t.Fatalf("StartCodex = (%v, %v), want initialization failure", client, err)
	}
	body, readErr := os.ReadFile(pidPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	pid, parseErr := strconv.Atoi(strings.TrimSpace(string(body)))
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	if syscall.Kill(pid, 0) == nil {
		t.Fatalf("failed-start child PID %d was not reaped", pid)
	}
}

func installCodexTestHelper(t *testing.T) {
	t.Helper()
	directory := t.TempDir()
	helper := filepath.Join(directory, "codex")
	body := `#!/bin/sh
if [ "$EARWIG_CODEX_TEST_MODE" = "crash" ]; then
  printf '%s\n' "$$" > "$EARWIG_CODEX_TEST_PID"
  exit 17
fi
IFS= read -r request || exit 2
printf '{"id":1,"result":{}}\n'
if [ "$EARWIG_CODEX_TEST_MODE" = "natural-exit" ]; then
  exec /bin/sleep 0.01
fi
while IFS= read -r request; do :; done
`
	if err := os.WriteFile(helper, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", directory)
}
