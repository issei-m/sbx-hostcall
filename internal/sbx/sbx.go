// Package sbx resolves sandbox ids to sandbox names with the Docker
// Sandboxes CLI.
package sbx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	listTimeout    = 30 * time.Second
	maxErrorOutput = 1024
	runningStatus  = "running"
)

var (
	ErrNotFound   = errors.New("no sandbox has this id")
	ErrNotRunning = errors.New("sandbox is not running")
)

// Lister resolves ids with "sbx ls --json". Each Resolve sees a listing
// taken no earlier than its call; calls made while a listing is in progress
// share its result, so at most one sbx ls runs at a time. Nothing is cached.
type Lister struct {
	ctx  context.Context
	path string

	mu     sync.Mutex
	flight *listing
}

type listing struct {
	done      chan struct{}
	sandboxes []entry
	err       error
}

type entry struct {
	ID     *string `json:"id"`
	Name   *string `json:"name"`
	Status *string `json:"status"`
}

// NewLister returns a Lister that runs the sbx CLI at path. Canceling ctx
// kills a running sbx ls.
func NewLister(ctx context.Context, path string) *Lister {
	return &Lister{ctx: ctx, path: path}
}

// Resolve returns the name of the sandbox whose id is id. It fails with
// ErrNotFound if no sandbox has the id and ErrNotRunning if the sandbox is
// not running. Any other error means the listing could not be obtained or
// understood; callers must then treat the id as unknown.
func (l *Lister) Resolve(ctx context.Context, id string) (string, error) {
	f := l.join()
	select {
	case <-f.done:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if f.err != nil {
		return "", f.err
	}
	for _, e := range f.sandboxes {
		if !strings.EqualFold(*e.ID, id) {
			continue
		}
		if !strings.EqualFold(*e.Status, runningStatus) {
			return *e.Name, ErrNotRunning
		}
		return *e.Name, nil
	}
	return "", ErrNotFound
}

// join returns the listing in progress, or starts one. A listing that has
// already started may predate the caller's request only by the time it has
// been running, which is bounded by listTimeout.
func (l *Lister) join() *listing {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.flight != nil {
		return l.flight
	}
	f := &listing{done: make(chan struct{})}
	l.flight = f
	go func() {
		f.sandboxes, f.err = l.list()
		l.mu.Lock()
		l.flight = nil
		l.mu.Unlock()
		close(f.done)
	}()
	return f
}

func (l *Lister) list() ([]entry, error) {
	ctx, cancel := context.WithTimeout(l.ctx, listTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, l.path, "ls", "--json")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = 5 * time.Second

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > maxErrorOutput {
			msg = msg[:maxErrorOutput] + "..."
		}
		if msg == "" {
			return nil, fmt.Errorf("sbx ls: %w", err)
		}
		return nil, fmt.Errorf("sbx ls: %w: %s", err, msg)
	}

	var list []entry
	if err := json.Unmarshal(stdout.Bytes(), &list); err != nil {
		return nil, fmt.Errorf("sbx ls: cannot parse the output as an array of sandboxes: %w", err)
	}
	// Fail closed on an unexpected shape rather than guess which field
	// holds what.
	for i, e := range list {
		if e.ID == nil || e.Name == nil || e.Status == nil || *e.ID == "" || *e.Name == "" {
			return nil, fmt.Errorf("sbx ls: entry %d lacks a string id, name or status", i)
		}
	}
	return list, nil
}
