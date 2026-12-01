package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	idAlpha   = "ce950d47-9b4c-4620-a264-b46782644db1"
	idBeta    = "0f6c1e2a-3b4d-4e5f-8a9b-0c1d2e3f4a5b"
	idStopped = "11111111-2222-4333-8444-555555555555"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// setup writes a fake sbx whose "ls --json" lists alpha and beta as running
// and gamma as stopped, and a tool that records its argument and the
// configured environment in dir/<arg>.out, or with "sleep" blocks.
func setup(t *testing.T, port int) (configPath, dir string) {
	t.Helper()
	dir = t.TempDir()
	sbxPath := filepath.Join(dir, "sbx")
	writeScript(t, sbxPath, `echo "$@" >> '`+dir+`/sbx.log'
[ "$*" = "ls --json" ] || exit 2
printf '%s' '[{"id": "`+idAlpha+`", "name": "alpha", "agent": "claude", "status": "running"},
 {"id": "`+idBeta+`", "name": "beta", "agent": "codex", "status": "running"},
 {"id": "`+idStopped+`", "name": "gamma", "agent": "codex", "status": "stopped"}]'
`)
	tool := filepath.Join(dir, "tool")
	writeScript(t, tool, `[ "$1" = sleep ] && { touch '`+dir+`/slow.started'; exec sleep 30; }
printf '%s:%s' "$1" "$GREETING" > '`+dir+`/'"$1.out"
echo "stdout is discarded"
`)

	configPath = filepath.Join(dir, "config.json")
	cfg := `{
		"port": ` + strconv.Itoa(port) + `,
		"sbx_path": "` + sbxPath + `",
		"env": {"GREETING": "hello"},
		"sandboxes": [
			{"name": "alpha", "calls": {"get": ["` + tool + `", "alpha"], "slow": ["` + tool + `", "sleep"]}},
			{"name": "beta", "calls": {"get": ["` + tool + `", "beta"]}},
			{"name": "gamma", "calls": {"get": ["` + tool + `", "gamma"]}}
		]
	}`
	if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath, dir
}

func post(t *testing.T, port int, path, id string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+strconv.Itoa(port)+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "host.docker.internal:" + strconv.Itoa(port)
	if id != "" {
		req.Header.Set("Sbx-Sandbox-Id", id)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestServe(t *testing.T) {
	port := freePort(t)
	configPath, dir := setup(t, port)
	logs := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- run(ctx, []string{"serve", "-config", configPath}, logs) }()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if code, _ := post(t, port, "/get", ""); code == http.StatusNotFound {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not start:\n%s", logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(dir, "sbx.log")); !os.IsNotExist(err) {
		t.Error("sbx was called at startup or for a request without an id")
	}

	if code, body := post(t, port, "/get", idAlpha); code != 204 || body != "" {
		t.Errorf("alpha: %d %q", code, body)
	}
	if got := readFile(t, filepath.Join(dir, "alpha.out")); got != "alpha:hello" {
		t.Errorf("alpha ran with %q", got)
	}
	if code, _ := post(t, port, "/get", idBeta); code != 204 {
		t.Errorf("beta: %d", code)
	}
	if code, _ := post(t, port, "/slow", idBeta); code != 404 {
		t.Errorf("beta calling alpha's call: %d", code)
	}
	if code, _ := post(t, port, "/get", idStopped); code != 404 {
		t.Errorf("stopped gamma: %d", code)
	}
	if _, err := os.Stat(filepath.Join(dir, "gamma.out")); !os.IsNotExist(err) {
		t.Error("a call ran for a stopped sandbox")
	}
	if sbxLog := readFile(t, filepath.Join(dir, "sbx.log")); sbxLog != strings.Repeat("ls --json\n", 4) {
		t.Errorf("sbx calls:\n%s", sbxLog)
	}

	// A command in flight is killed on shutdown and its request gets 503.
	slow := make(chan int, 1)
	go func() {
		code, _ := post(t, port, "/slow", idAlpha)
		slow <- code
	}()
	for {
		if _, err := os.Stat(filepath.Join(dir, "slow.started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("slow command did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()

	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit code = %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not exit")
	}
	if code := <-slow; code != http.StatusServiceUnavailable {
		t.Errorf("in-flight request: %d, want 503", code)
	}
	if code, _ := post(t, port, "/get", idAlpha); code != 0 {
		t.Errorf("still serving after shutdown: %d", code)
	}

	out := logs.String()
	for _, want := range []string{"sandbox=alpha call=get status=204", "sandbox=gamma call=get status=404"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{idAlpha, idBeta, "stdout is discarded"} {
		if strings.Contains(out, secret) {
			t.Errorf("log contains %q", secret)
		}
	}
}

func TestServePortInUse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	configPath, _ := setup(t, ln.Addr().(*net.TCPAddr).Port)
	if code := run(context.Background(), []string{"serve", "-config", configPath}, io.Discard); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"bogus"}, {"serve"}, {"serve", "-config", "x", "extra"}, {"serve", "-nope"}} {
		if code := run(context.Background(), args, io.Discard); code != 2 {
			t.Errorf("%q: exit code = %d, want 2", args, code)
		}
	}
	if code := run(context.Background(), []string{"serve", "-config", "/nonexistent.json"}, io.Discard); code != 1 {
		t.Errorf("missing config: exit code = %d, want 1", code)
	}
}
