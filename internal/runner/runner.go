// Package runner executes configured commands: no shell, stdin from
// /dev/null, each in its own process group, with identical argv serialized.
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
	// MaxOutput is the largest stdout a command may produce.
	MaxOutput = 1 << 20
	maxStderr = 64 << 10
	// waitDelay bounds how long Wait blocks on pipes held open by stray
	// descendants after the command itself has exited or been killed.
	waitDelay = 5 * time.Second
)

var (
	ErrFailed         = errors.New("command failed")
	ErrOutputTooLarge = errors.New("command output too large")
	ErrTimeout        = errors.New("command timed out")
	ErrCanceled       = errors.New("command canceled")
)

// Result holds a command's stdout, and its stderr when capture is enabled.
type Result struct {
	Stdout []byte
	Stderr []byte
}

// Runner runs commands with a fixed environment and timeout.
type Runner struct {
	env           []string
	timeout       time.Duration
	captureStderr bool

	mu    sync.Mutex
	locks map[string]chan struct{}
}

// New returns a Runner. env is the complete environment for commands.
func New(env []string, timeout time.Duration, captureStderr bool) *Runner {
	return &Runner{
		env:           env,
		timeout:       timeout,
		captureStderr: captureStderr,
		locks:         map[string]chan struct{}{},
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
// command and yields ErrCanceled.
func (r *Runner) Run(ctx context.Context, argv []string) (Result, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, r.timeout, ErrTimeout)
	defer cancel()

	lock := r.lock(argv)
	select {
	case lock <- struct{}{}:
		defer func() { <-lock }()
	case <-ctx.Done():
		return Result{}, ctxErr(ctx)
	}
	if ctx.Err() != nil {
		return Result{}, ctxErr(ctx)
	}

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = r.env
	cmd.Stdin = nil // the null device
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = waitDelay

	stdout := &limitedBuffer{limit: MaxOutput}
	cmd.Stdout = stdout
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
		// kept stdout open; the command's own output is complete.
		if !errors.Is(err, exec.ErrWaitDelay) {
			return res, fmt.Errorf("%w: %v", ErrFailed, err)
		}
	}
	if stdout.overflow {
		return res, ErrOutputTooLarge
	}
	res.Stdout = stdout.buf.Bytes()
	return res, nil
}

func (r *Runner) lock(argv []string) chan struct{} {
	key := strings.Join(argv, "\x00")
	r.mu.Lock()
	defer r.mu.Unlock()
	l, ok := r.locks[key]
	if !ok {
		l = make(chan struct{}, 1)
		r.locks[key] = l
	}
	return l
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
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buf.Len(); len(p) > room {
		b.buf.Write(p[:max(room, 0)])
		b.overflow = true
		return len(p), nil
	}
	return b.buf.Write(p)
}
