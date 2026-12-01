// Package runner executes configured commands: no shell, stdin and stdout
// on /dev/null, each in its own process group, with identical argv
// serialized and held back for a cooldown after a failure.
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxStderr = 64 << 10
	// waitDelay bounds how long Wait blocks on pipes held open by stray
	// descendants after the command itself has exited or been killed.
	waitDelay = 5 * time.Second
)

var (
	ErrFailed      = errors.New("command failed")
	ErrTimeout     = errors.New("command timed out")
	ErrCanceled    = errors.New("command canceled")
	ErrCoolingDown = errors.New("command is cooling down after a failure")
)

// Result holds a command's stderr when capture is enabled.
type Result struct {
	Stderr []byte
}

// Runner runs commands with a fixed environment, timeout and cooldown.
type Runner struct {
	env           []string
	timeout       time.Duration
	cooldown      time.Duration
	captureStderr bool

	mu    sync.Mutex
	slots map[string]*slot
}

// slot is the per-argv state.
type slot struct {
	lock chan struct{}
	// until is when the cooldown after the last failure ends; guarded by
	// Runner.mu.
	until time.Time
}

// New returns a Runner. env is the complete environment for commands. After
// a run fails or times out, the same argv is refused with ErrCoolingDown for
// cooldown; zero disables the cooldown.
func New(env []string, timeout, cooldown time.Duration, captureStderr bool) *Runner {
	return &Runner{
		env:           env,
		timeout:       timeout,
		cooldown:      cooldown,
		captureStderr: captureStderr,
		slots:         map[string]*slot{},
	}
}

// MergeEnv returns base with every variable in overlay set or replaced.
func MergeEnv(base []string, overlay map[string]string) []string {
	env := make([]string, 0, len(base)+len(overlay))
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if _, ok := overlay[name]; !ok {
			env = append(env, kv)
		}
	}
	names := make([]string, 0, len(overlay))
	for name := range overlay {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		env = append(env, name+"="+overlay[name])
	}
	return env
}

// Run executes argv. The timeout covers the whole call, including time spent
// waiting for an identical command to finish. Canceling ctx kills the
// command and yields ErrCanceled. During the cooldown that follows a failed
// or timed-out run of the same argv, Run returns ErrCoolingDown without
// running anything; this holds both on entry and after waiting for the lock,
// so callers queued behind a failing run do not run it again.
func (r *Runner) Run(ctx context.Context, argv []string) (Result, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, r.timeout, ErrTimeout)
	defer cancel()

	sl := r.slot(argv)
	if r.coolingDown(sl) {
		return Result{}, ErrCoolingDown
	}
	select {
	case sl.lock <- struct{}{}:
		defer func() { <-sl.lock }()
	case <-ctx.Done():
		return Result{}, ctxErr(ctx)
	}
	if ctx.Err() != nil {
		return Result{}, ctxErr(ctx)
	}
	if r.coolingDown(sl) {
		return Result{}, ErrCoolingDown
	}

	res, err := r.run(ctx, argv)
	if err != nil && !errors.Is(err, ErrCanceled) && r.cooldown > 0 {
		r.mu.Lock()
		sl.until = time.Now().Add(r.cooldown)
		r.mu.Unlock()
	}
	return res, err
}

func (r *Runner) run(ctx context.Context, argv []string) (Result, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = r.env
	cmd.Stdin = nil  // the null device
	cmd.Stdout = nil // the null device
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = waitDelay

	var stderr *limitedBuffer
	if r.captureStderr {
		stderr = &limitedBuffer{limit: maxStderr}
		cmd.Stderr = stderr
	}

	err := cmd.Run()

	var res Result
	if stderr != nil {
		res.Stderr = stderr.buf.Bytes()
	}
	if err != nil {
		if ctx.Err() != nil {
			return res, ctxErr(ctx)
		}
		// ErrWaitDelay alone means the command succeeded but a descendant
		// kept stderr open.
		if !errors.Is(err, exec.ErrWaitDelay) {
			return res, fmt.Errorf("%w: %v", ErrFailed, err)
		}
	}
	return res, nil
}

func (r *Runner) slot(argv []string) *slot {
	key := strings.Join(argv, "\x00")
	r.mu.Lock()
	defer r.mu.Unlock()
	sl, ok := r.slots[key]
	if !ok {
		sl = &slot{lock: make(chan struct{}, 1)}
		r.slots[key] = sl
	}
	return sl
}

func (r *Runner) coolingDown(sl *slot) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Now().Before(sl.until)
}

func ctxErr(ctx context.Context) error {
	if errors.Is(context.Cause(ctx), ErrTimeout) {
		return ErrTimeout
	}
	return ErrCanceled
}

// limitedBuffer keeps up to limit bytes and silently discards the rest so
// the command is not disturbed by a closed pipe.
type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buf.Len(); len(p) > room {
		b.buf.Write(p[:max(room, 0)])
		return len(p), nil
	}
	return b.buf.Write(p)
}
