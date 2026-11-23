package runner

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "cmd")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func newRunner(timeout time.Duration) *Runner {
	return New(MergeEnv(os.Environ(), nil), timeout, false)
}

func TestRunStdout(t *testing.T) {
	cmd := script(t, `printf '%s|' "$@"; echo oops >&2`)
	res, err := newRunner(5*time.Second).Run(context.Background(), []string{cmd, "a b", "$HOME", "*"})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(res.Stdout); got != "a b|$HOME|*|" {
		t.Errorf("stdout = %q", got)
	}
	if res.Stderr != nil {
		t.Errorf("stderr captured without debug: %q", res.Stderr)
	}
}

func TestRunCapturesStderr(t *testing.T) {
	cmd := script(t, `echo out; echo diagnostics >&2`)
	res, err := New(nil, 5*time.Second, true).Run(context.Background(), []string{cmd})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Stdout) != "out\n" || string(res.Stderr) != "diagnostics\n" {
		t.Errorf("stdout = %q, stderr = %q", res.Stdout, res.Stderr)
	}
}

func TestRunStdinIsDevNull(t *testing.T) {
	cmd := script(t, `cat; echo done`)
	res, err := newRunner(5*time.Second).Run(context.Background(), []string{cmd})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Stdout) != "done\n" {
		t.Errorf("stdout = %q", res.Stdout)
	}
}

func TestRunEnv(t *testing.T) {
	cmd := script(t, `printf '%s,%s' "$SBX_HOSTCALL_TEST_A" "$SBX_HOSTCALL_TEST_B"`)
	t.Setenv("SBX_HOSTCALL_TEST_A", "from-daemon")
	t.Setenv("SBX_HOSTCALL_TEST_B", "replaced")
	env := MergeEnv(os.Environ(), map[string]string{"SBX_HOSTCALL_TEST_B": "overlay"})
	res, err := New(env, 5*time.Second, false).Run(context.Background(), []string{cmd})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(res.Stdout); got != "from-daemon,overlay" {
		t.Errorf("stdout = %q", got)
	}
}

func TestMergeEnv(t *testing.T) {
	got := MergeEnv([]string{"A=1", "B=2", "B=3", "C=x=y"}, map[string]string{"B": "new", "D": ""})
	want := []string{"A=1", "C=x=y", "B=new", "D="}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("MergeEnv = %q, want %q", got, want)
	}
}

func TestRunNonZeroExit(t *testing.T) {
	cmd := script(t, `echo partial; exit 7`)
	res, err := newRunner(5*time.Second).Run(context.Background(), []string{cmd})
	if !errors.Is(err, ErrFailed) {
		t.Fatalf("err = %v, want ErrFailed", err)
	}
	if res.Stdout != nil {
		t.Errorf("stdout returned on failure: %q", res.Stdout)
	}
}

func TestRunOutputLimit(t *testing.T) {
	cmd := script(t, `head -c "$1" /dev/zero`)
	r := newRunner(10 * time.Second)

	res, err := r.Run(context.Background(), []string{cmd, strconv.Itoa(MaxOutput)})
	if err != nil || len(res.Stdout) != MaxOutput {
		t.Fatalf("exactly 1 MiB: err = %v, len = %d", err, len(res.Stdout))
	}
	if _, err := r.Run(context.Background(), []string{cmd, strconv.Itoa(MaxOutput + 1)}); !errors.Is(err, ErrOutputTooLarge) {
		t.Fatalf("1 MiB + 1: err = %v, want ErrOutputTooLarge", err)
	}
}

// alive reports whether pid exists and is not a zombie.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return !os.IsNotExist(err)
	}
	_, rest, _ := bytes.Cut(stat, []byte(") "))
	return !bytes.HasPrefix(rest, []byte("Z"))
}

func waitDead(t *testing.T, pidFile string) {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for alive(pid) {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child process %d survived", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The child keeps stdout open, so a quick return also shows that the whole
// process group was killed rather than only the direct child.
const groupScript = `sleep 30 &
echo $! > "$1"
wait
`

func TestRunTimeoutKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	start := time.Now()
	_, err := newRunner(300*time.Millisecond).Run(context.Background(), []string{script(t, groupScript), pidFile})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %v", d)
	}
	waitDead(t, pidFile)
}

func TestRunCancelKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			if _, err := os.Stat(pidFile); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	_, err := newRunner(time.Minute).Run(ctx, []string{script(t, groupScript), pidFile})
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("err = %v, want ErrCanceled", err)
	}
	waitDead(t, pidFile)
}

func TestRunSerializesIdenticalCommands(t *testing.T) {
	dir := t.TempDir()
	cmd := script(t, `mkdir "$1/running" 2>/dev/null || { echo overlap; exit 1; }
sleep 0.2
rmdir "$1/running"
echo ok
`)
	r := newRunner(10 * time.Second)
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = r.Run(context.Background(), []string{cmd, dir})
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("run %d: %v", i, err)
		}
	}
}

func TestRunDifferentCommandsConcurrently(t *testing.T) {
	dir := t.TempDir()
	// Each run waits for the other to start; serialized runs would fail.
	cmd := script(t, `touch "$1/$2"
i=0
while [ ! -e "$1/$3" ]; do
  i=$((i+1)); [ $i -gt 50 ] && exit 1
  sleep 0.1
done
`)
	r := newRunner(10 * time.Second)
	var wg sync.WaitGroup
	var errA, errB error
	wg.Go(func() { _, errA = r.Run(context.Background(), []string{cmd, dir, "a", "b"}) })
	wg.Go(func() { _, errB = r.Run(context.Background(), []string{cmd, dir, "b", "a"}) })
	wg.Wait()
	if errA != nil || errB != nil {
		t.Errorf("errA = %v, errB = %v", errA, errB)
	}
}

func TestRunTimeoutIncludesWaiting(t *testing.T) {
	cmd := script(t, `sleep 0.7`)
	r := newRunner(time.Second)
	first := make(chan error, 1)
	go func() {
		_, err := r.Run(context.Background(), []string{cmd})
		first <- err
	}()
	time.Sleep(100 * time.Millisecond)
	if _, err := r.Run(context.Background(), []string{cmd}); !errors.Is(err, ErrTimeout) {
		t.Errorf("queued run: err = %v, want ErrTimeout", err)
	}
	if err := <-first; err != nil {
		t.Errorf("first run: %v", err)
	}
}

func TestRunMissingExecutable(t *testing.T) {
	_, err := newRunner(time.Second).Run(context.Background(), []string{filepath.Join(t.TempDir(), "missing")})
	if !errors.Is(err, ErrFailed) {
		t.Errorf("err = %v, want ErrFailed", err)
	}
}
