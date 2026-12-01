package sbx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	idA = "ce950d47-9b4c-4620-a264-b46782644db1"
	idB = "0f6c1e2a-3b4d-4e5f-8a9b-0c1d2e3f4a5b"
	idC = "11111111-2222-4333-8444-555555555555"
)

// fakeSbx writes an sbx that appends its arguments to dir/args and then runs
// body.
func fakeSbx(t *testing.T, body string) (path, dir string) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, "sbx")
	script := "#!/bin/sh\necho \"$@\" >> '" + dir + "/args'\n" + body
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, dir
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const listOutput = `cat <<'EOF'
[
 {"id": "` + idA + `", "name": "alpha", "agent": "claude", "status": "running", "ports": [], "workspace": "/w", "future": {"x": 1}},
 {"id": "` + idB + `", "name": "beta", "agent": "codex", "status": "stopped"},
 {"id": "` + idC + `", "name": "gamma", "agent": "codex", "status": "Running"}
]
EOF
`

func TestResolve(t *testing.T) {
	path, dir := fakeSbx(t, listOutput)
	l := NewLister(context.Background(), path)
	ctx := context.Background()

	if name, err := l.Resolve(ctx, idA); err != nil || name != "alpha" {
		t.Errorf("alpha: %q, %v", name, err)
	}
	if name, err := l.Resolve(ctx, strings.ToUpper(idA)); err != nil || name != "alpha" {
		t.Errorf("upper-case id: %q, %v", name, err)
	}
	if name, err := l.Resolve(ctx, idC); err != nil || name != "gamma" {
		t.Errorf("gamma: %q, %v", name, err)
	}
	if name, err := l.Resolve(ctx, idB); !errors.Is(err, ErrNotRunning) || name != "beta" {
		t.Errorf("stopped beta: %q, %v", name, err)
	}
	if _, err := l.Resolve(ctx, "00000000-0000-4000-8000-000000000000"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown id: %v", err)
	}
	if got := read(t, filepath.Join(dir, "args")); got != strings.Repeat("ls --json\n", 5) {
		t.Errorf("args = %q; want one listOutput per call", got)
	}
}

func TestResolveEmptyList(t *testing.T) {
	path, _ := fakeSbx(t, "echo '[]'")
	if _, err := NewLister(context.Background(), path).Resolve(context.Background(), idA); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
}

func TestResolveErrors(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"command fails":  {"echo 'error: not signed in to Docker' >&2; exit 1", "not signed in"},
		"not json":       {"echo 'NAME AGENT STATUS'", "cannot parse"},
		"wrapped object": {`echo '{"sandboxes": []}'`, "cannot parse"},
		"no status":      {`echo '[{"id": "` + idA + `", "name": "alpha", "state": "running"}]'`, "lacks"},
		"no id":          {`echo '[{"sandbox_id": "` + idA + `", "name": "alpha", "status": "running"}]'`, "lacks"},
		"empty name":     {`echo '[{"id": "` + idA + `", "name": "", "status": "running"}]'`, "lacks"},
		"numeric status": {`echo '[{"id": "` + idA + `", "name": "alpha", "status": 1}]'`, "cannot parse"},
	} {
		path, _ := fakeSbx(t, tc.body)
		_, err := NewLister(context.Background(), path).Resolve(context.Background(), idA)
		if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrNotRunning) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestResolveSharesConcurrentListings(t *testing.T) {
	path, dir := fakeSbx(t, "sleep 0.3\n"+listOutput)
	l := NewLister(context.Background(), path)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() { _, errs[i] = l.Resolve(context.Background(), idA) })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("call %d: %v", i, err)
		}
	}
	if n := strings.Count(read(t, filepath.Join(dir, "args")), "\n"); n != 1 {
		t.Errorf("sbx ls ran %d times, want 1", n)
	}
}

func TestResolveCallerCancel(t *testing.T) {
	path, _ := fakeSbx(t, "sleep 1\n"+listOutput)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := NewLister(context.Background(), path).Resolve(ctx, idA); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
}

func TestResolveShutdownKillsListing(t *testing.T) {
	path, _ := fakeSbx(t, "exec sleep 30\n")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err := NewLister(ctx, path).Resolve(context.Background(), idA)
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}
