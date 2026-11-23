package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/issei-m/sbx-hostcall/internal/config"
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

// setup writes a fake sbx that, like the real one, keeps one custom secret per
// sandbox keyed by its placeholder: "secret ls --json --sandbox <name>" lists
// dir/<name>.placeholder, and "secret set-custom" fails if a different
// placeholder is already registered, generates one if none is given, and
// stores the token in dir/<name>.token. It fails for the sandbox "broken".
func setup(t *testing.T, port int) (configPath, dir string) {
	t.Helper()
	dir = t.TempDir()
	sbxPath := filepath.Join(dir, "sbx")
	writeScript(t, sbxPath, `echo "$@" >> '`+dir+`/sbx.log'
if [ "$2" = ls ]; then
	name=$5
	[ "$name" = broken ] && { echo "no such sandbox" >&2; exit 1; }
	if [ -f '`+dir+`/'"$name.placeholder" ]; then
		printf '{"secrets":[],"custom_secrets":[{"scope":"global","env":"SBX_HOSTCALL_TOKEN","placeholder":"ph-global"},{"scope":"%s","targets":["localhost"],"env":"SBX_HOSTCALL_TOKEN","placeholder":"%s","secret":"abc***"}]}' "$name" "$(cat '`+dir+`/'"$name.placeholder")"
	else
		printf '{"secrets":[],"custom_secrets":[]}'
	fi
	exit 0
fi
name=$4 ph=${11}
[ "$name" = broken ] && { echo "no such sandbox" >&2; exit 1; }
if [ -f '`+dir+`/'"$name.placeholder" ]; then
	old=$(cat '`+dir+`/'"$name.placeholder")
	[ "$ph" = "$old" ] || { echo "custom secret env \"SBX_HOSTCALL_TOKEN\" already exists in scope \"$name\" with placeholder \"$old\"" >&2; exit 1; }
fi
[ -n "$ph" ] || ph=sbx-cs-gen-$name
printf '%s' "$ph" > '`+dir+`/'"$name.placeholder"
cat > '`+dir+`/'"$name.token"
`)
	tool := filepath.Join(dir, "tool")
	writeScript(t, tool, `[ "$1" = sleep ] && { touch '`+dir+`/slow.started'; exec sleep 30; }
printf '%s:%s' "$1" "$GREETING"`)

	configPath = filepath.Join(dir, "config.json")
	cfg := `{
		"port": ` + strconv.Itoa(port) + `,
		"sbx_path": "` + sbxPath + `",
		"env": {"GREETING": "hello"},
		"sandboxes": [
			{"name": "alpha", "calls": {"get": ["` + tool + `", "alpha"], "slow": ["` + tool + `", "sleep"]}},
			{"name": "beta", "placeholder": "ph-beta", "calls": {"get": ["` + tool + `", "beta"]}},
			{"name": "broken", "calls": {"get": ["` + tool + `", "broken"]}}
		]
	}`
	if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath, dir
}

func get(t *testing.T, port int, path, token string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(port)+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "host.docker.internal:" + strconv.Itoa(port)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func readToken(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name+".token"))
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
		if code, _ := get(t, port, "/get", ""); code == http.StatusUnauthorized {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not start:\n%s", logs)
		}
		time.Sleep(20 * time.Millisecond)
	}

	tokA, tokB := readToken(t, dir, "alpha"), readToken(t, dir, "beta")
	if tokA == tokB || len(tokA) != 43 {
		t.Fatalf("tokens %q %q", tokA, tokB)
	}
	if code, body := get(t, port, "/get", tokA); code != 200 || body != "alpha:hello" {
		t.Errorf("alpha: %d %q", code, body)
	}
	if code, body := get(t, port, "/get", tokB); code != 200 || body != "beta:hello" {
		t.Errorf("beta: %d %q", code, body)
	}
	if code, _ := get(t, port, "/slow", tokB); code != 404 {
		t.Errorf("beta calling alpha's call: %d", code)
	}

	sbxLog, _ := os.ReadFile(filepath.Join(dir, "sbx.log"))
	for _, call := range []string{
		"secret ls --json --sandbox alpha\n",
		"secret set-custom --sandbox alpha --host localhost --env SBX_HOSTCALL_TOKEN --value-stdin\n",
		"secret set-custom --sandbox beta --host localhost --env SBX_HOSTCALL_TOKEN --value-stdin --placeholder ph-beta\n",
	} {
		if !strings.Contains(string(sbxLog), call) {
			t.Errorf("missing sbx call %q:\n%s", call, sbxLog)
		}
	}
	if out := logs.String(); !strings.Contains(out, "sandbox=alpha placeholder=sbx-cs-gen-alpha") ||
		!strings.Contains(out, "sandbox=beta placeholder=ph-beta") {
		t.Errorf("placeholders not logged:\n%s", out)
	}
	if strings.Contains(string(sbxLog), tokA) {
		t.Error("token passed through argv")
	}

	// A command in flight is killed on shutdown and its request gets 503.
	slow := make(chan int, 1)
	go func() {
		code, _ := get(t, port, "/slow", tokA)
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
	if code, _ := get(t, port, "/get", tokA); code != 0 {
		t.Errorf("still serving after shutdown: %d", code)
	}

	out := logs.String()
	if !strings.Contains(out, "cannot register sandbox") || !strings.Contains(out, "sandbox=broken") {
		t.Errorf("registration failure not logged:\n%s", out)
	}
	for _, secret := range []string{tokA, tokB, "alpha:hello"} {
		if strings.Contains(out, secret) {
			t.Errorf("log contains %q", secret)
		}
	}
}

func TestRegisterKeepsPlaceholder(t *testing.T) {
	configPath, dir := setup(t, freePort(t))
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		logs := &syncBuffer{}
		logger := slog.New(slog.NewTextHandler(logs, nil))
		if n := register(context.Background(), cfg, logger).Len(); n != 2 {
			t.Fatalf("start %d: %d sandboxes registered:\n%s", i+1, n, logs)
		}
		if !strings.Contains(logs.String(), "sandbox=alpha placeholder=sbx-cs-gen-alpha") {
			t.Errorf("start %d:\n%s", i+1, logs)
		}
	}
	sbxLog, _ := os.ReadFile(filepath.Join(dir, "sbx.log"))
	if !strings.Contains(string(sbxLog), "--sandbox alpha --host localhost --env SBX_HOSTCALL_TOKEN --value-stdin --placeholder sbx-cs-gen-alpha\n") {
		t.Errorf("second start did not reuse the placeholder:\n%s", sbxLog)
	}
}

func TestRegisterPlaceholderMismatch(t *testing.T) {
	configPath, dir := setup(t, freePort(t))
	if err := os.WriteFile(filepath.Join(dir, "beta.placeholder"), []byte("sbx-cs-old"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	if n := register(context.Background(), cfg, slog.New(slog.NewTextHandler(logs, nil))).Len(); n != 1 {
		t.Errorf("%d sandboxes registered, want only alpha", n)
	}
	if out := logs.String(); !strings.Contains(out, "sandbox=beta") || !strings.Contains(out, `already registered with placeholder \"sbx-cs-old\", not the configured \"ph-beta\"`) {
		t.Errorf("mismatch not explained:\n%s", out)
	}
	sbxLog, _ := os.ReadFile(filepath.Join(dir, "sbx.log"))
	if strings.Contains(string(sbxLog), "set-custom --sandbox beta") {
		t.Errorf("set-custom was called for beta:\n%s", sbxLog)
	}
}

func TestServePortInUse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	configPath, dir := setup(t, port)

	if code := run(context.Background(), []string{"serve", "-config", configPath}, io.Discard); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if _, err := os.Stat(filepath.Join(dir, "sbx.log")); !os.IsNotExist(err) {
		t.Error("sbx was called although the port could not be bound")
	}
}

func TestServeNothingRegistered(t *testing.T) {
	port := freePort(t)
	configPath, dir := setup(t, port)
	writeScript(t, filepath.Join(dir, "sbx"), "exit 1\n")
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
