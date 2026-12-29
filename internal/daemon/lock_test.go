package daemon

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestLockContention(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lock")
	a, e := Acquire(p)
	if e != nil {
		t.Fatal(e)
	}
	defer a.Release()
	if _, e = Acquire(p); e == nil {
		t.Fatal("second lock acquired")
	}
}

func TestLockCanBeReacquiredAfterReleaseWithPersistentFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lock")
	a, err := Acquire(p)
	if err != nil {
		t.Fatal(err)
	}
	a.Release()
	if _, statErr := os.Stat(p); statErr != nil {
		t.Fatalf("lock file should persist: %v", statErr)
	}
	b, err := Acquire(p)
	if err != nil {
		t.Fatalf("stale lock blocked reacquisition: %v", err)
	}
	b.Release()
}

func TestLockReleasedAfterProcessKilled(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lock")
	cmd := exec.Command(os.Args[0], "-test.run=TestLockHelperProcess")
	cmd.Env = append(os.Environ(), "EARWIG_LOCK_HELPER="+p)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() || scanner.Text() != "ready" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("lock helper did not start: %q", scanner.Text())
	}
	if err = cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()

	lock, err := Acquire(p)
	if err != nil {
		t.Fatalf("SIGKILL stranded lock: %v", err)
	}
	lock.Release()
}

func TestLockHelperProcess(t *testing.T) {
	p := os.Getenv("EARWIG_LOCK_HELPER")
	if p == "" {
		return
	}
	lock, err := Acquire(p)
	if err != nil {
		os.Exit(3)
	}
	defer lock.Release()
	fmt.Println("ready")
	for {
		time.Sleep(time.Hour)
	}
}
func TestStopRejectsBadPID(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lock")
	if e := os.WriteFile(p, []byte("not-a-pid"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := Stop(p); e == nil {
		t.Fatal("bad pid accepted")
	}
}
