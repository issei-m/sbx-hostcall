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
	return New(MergeEnv(os.Environ(), nil), timeout, 0, false)
}

// output returns a path in a fresh directory for a command to write to.
func output(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "out")
}

func TestRunArgv(t *testing.T) {
	cmd := script(t, `out=$1; shift; printf '%s|' "$@" > "$out"; echo oops >&2`)
	out := output(t)
	res, err := newRunner(5*time.Second).Run(context.Background(), []string{cmd, out, "a b", "$HOME", "*"})
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, out); got != "a b|$HOME|*|" {
		t.Errorf("argv = %q", got)
	}
	if res.Stderr != nil {
		t.Errorf("stderr captured without debug: %q", res.Stderr)
	}
}

func TestRunCapturesStderr(t *testing.T) {
	cmd := script(t, `echo out; echo diagnostics >&2`)
	res, err := New(nil, 5*time.Second, 0, true).Run(context.Background(), []string{cmd})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Stderr) != "diagnostics\n" {
		t.Errorf("stderr = %q", res.Stderr)
	}
}

func TestRunStdinAndStdoutAreDevNull(t *testing.T) {
	cmd := script(t, `cat > "$1.stdin"; [ /dev/stdout -ef /dev/null ] && echo null > "$1"`)
	out := output(t)
	if _, err := newRunner(5*time.Second).Run(context.Background(), []string{cmd, out}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, out+".stdin"); got != "" {
		t.Errorf("stdin = %q", got)
	}
	if got := read(t, out); got != "null\n" {
		t.Errorf("stdout is not /dev/null: %q", got)
	}
}

func TestRunLargeStdoutIsDiscarded(t *testing.T) {
	cmd := script(t, `head -c 4194304 /dev/zero`)
	if _, err := newRunner(10*time.Second).Run(context.Background(), []string{cmd}); err != nil {
		t.Errorf("err = %v", err)
	}
}

func TestRunEnv(t *testing.T) {
	cmd := script(t, `printf '%s,%s' "$SBX_HOSTCALL_TEST_A" "$SBX_HOSTCALL_TEST_B" > "$1"`)
	t.Setenv("SBX_HOSTCALL_TEST_A", "from-daemon")
	t.Setenv("SBX_HOSTCALL_TEST_B", "replaced")
	env := MergeEnv(os.Environ(), map[string]string{"SBX_HOSTCALL_TEST_B": "overlay"})
	out := output(t)
	if _, err := New(env, 5*time.Second, 0, false).Run(context.Background(), []string{cmd, out}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, out); got != "from-daemon,overlay" {
		t.Errorf("env = %q", got)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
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
	if _, err := newRunner(5*time.Second).Run(context.Background(), []string{cmd}); !errors.Is(err, ErrFailed) {
		t.Fatalf("err = %v, want ErrFailed", err)
	}
}

func TestRunStderrLimit(t *testing.T) {
	cmd := script(t, `head -c 200000 /dev/zero >&2`)
	res, err := New(nil, 10*time.Second, 0, true).Run(context.Background(), []string{cmd})
	if err != nil || len(res.Stderr) != maxStderr {
		t.Errorf("err = %v, len = %d", err, len(res.Stderr))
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

// countingScript appends a line to its first argument on every run and
// exits with the status in the file named by its second argument, or 0.
func countingScript(t *testing.T) string {
	return script(t, `echo run >> "$1"; exit "$(cat "$2" 2>/dev/null || echo 0)"`)
}

func runs(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}

func TestCooldownAfterFailure(t *testing.T) {
	dir := t.TempDir()
	count, status := filepath.Join(dir, "count"), filepath.Join(dir, "status")
	cmd := countingScript(t)
	if err := os.WriteFile(status, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := New(nil, 5*time.Second, 300*time.Millisecond, false)
	argv := []string{cmd, count, status}
	ctx := context.Background()

	if _, err := r.Run(ctx, argv); !errors.Is(err, ErrFailed) {
		t.Fatalf("first run: %v", err)
	}
	if _, err := r.Run(ctx, argv); !errors.Is(err, ErrCoolingDown) {
		t.Fatalf("during cooldown: %v", err)
	}
	if n := runs(t, count); n != 1 {
		t.Fatalf("ran %d times during cooldown", n)
	}
	// Another argv is not affected.
	if _, err := r.Run(ctx, []string{cmd, filepath.Join(dir, "other")}); err != nil {
		t.Errorf("other argv: %v", err)
	}

	time.Sleep(350 * time.Millisecond)
	os.Remove(status)
	if _, err := r.Run(ctx, argv); err != nil {
		t.Fatalf("after cooldown: %v", err)
	}
	// Success sets no cooldown.
	if _, err := r.Run(ctx, argv); err != nil {
		t.Fatalf("after success: %v", err)
	}
	if n := runs(t, count); n != 3 {
		t.Errorf("ran %d times, want 3", n)
	}
}

func TestCooldownDisabled(t *testing.T) {
	r := New(nil, 5*time.Second, 0, false)
	cmd := script(t, `exit 1`)
	for i := 0; i < 2; i++ {
		if _, err := r.Run(context.Background(), []string{cmd}); !errors.Is(err, ErrFailed) {
			t.Errorf("run %d: %v", i, err)
		}
	}
}

func TestCooldownAfterTimeout(t *testing.T) {
	r := New(nil, 200*time.Millisecond, time.Minute, false)
	cmd := script(t, `exec sleep 5`)
	if _, err := r.Run(context.Background(), []string{cmd}); !errors.Is(err, ErrTimeout) {
		t.Fatalf("first: %v", err)
	}
	if _, err := r.Run(context.Background(), []string{cmd}); !errors.Is(err, ErrCoolingDown) {
		t.Errorf("second: %v", err)
	}
}

func TestNoCooldownAfterCancel(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "slow")
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := script(t, `[ -e "$1" ] && exec sleep 5; exit 0`)
	r := New(nil, 5*time.Second, time.Minute, false)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	// A deadline of the caller's context is a cancellation, not a timeout.
	if _, err := r.Run(ctx, []string{cmd, flag}); !errors.Is(err, ErrCanceled) {
		t.Fatalf("first: %v", err)
	}
	os.Remove(flag)
	if _, err := r.Run(context.Background(), []string{cmd, flag}); err != nil {
		t.Errorf("after cancel: %v", err)
	}
}

func TestQueuedRunsSeeCooldown(t *testing.T) {
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	cmd := script(t, `echo run >> "$1"; sleep 0.3; exit 1`)
	r := New(nil, 5*time.Second, time.Minute, false)
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i := range errs {
		wg.Go(func() { _, errs[i] = r.Run(context.Background(), []string{cmd, count}) })
	}
	wg.Wait()
	failed, cooling := 0, 0
	for _, err := range errs {
		switch {
		case errors.Is(err, ErrFailed):
			failed++
		case errors.Is(err, ErrCoolingDown):
			cooling++
		default:
			t.Errorf("unexpected err %v", err)
		}
	}
	if failed != 1 || cooling != 2 || runs(t, count) != 1 {
		t.Errorf("failed = %d, cooling = %d, runs = %d", failed, cooling, runs(t, count))
	}
}
