package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/issei-m/sbx-hostcall/internal/auth"
	"github.com/issei-m/sbx-hostcall/internal/config"
	"github.com/issei-m/sbx-hostcall/internal/runner"
)

const port = 18080

type fakeRunner struct {
	mu    sync.Mutex
	calls [][]string
	res   runner.Result
	err   error
}

func (f *fakeRunner) Run(ctx context.Context, argv []string) (runner.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, argv)
	return f.res, f.err
}

type fixture struct {
	srv    *Server
	run    *fakeRunner
	log    *bytes.Buffer
	tokA   string
	tokB   string
	cancel context.CancelFunc
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	a := &config.Sandbox{Name: "alpha", Calls: map[string][]string{
		"aws": {"/bin/aws-vault", "export", "--format=json", "dev"},
	}}
	b := &config.Sandbox{Name: "beta", Calls: map[string][]string{
		"foo": {"/bin/fnox", "get", "FOO"},
	}}
	f := &fixture{run: &fakeRunner{res: runner.Result{Stdout: []byte("secret-output")}}, log: &bytes.Buffer{}}
	f.tokA, f.tokB = auth.NewToken(), auth.NewToken()
	tokens := &auth.Registry{}
	tokens.Add(f.tokA, a)
	tokens.Add(f.tokB, b)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f.cancel = cancel
	logger := slog.New(slog.NewTextHandler(f.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.srv = New(ctx, port, tokens, f.run, logger)
	return f
}

type req struct {
	method, host, path, auth string
	body                     io.Reader
}

func (f *fixture) do(r req) *httptest.ResponseRecorder {
	if r.method == "" {
		r.method = http.MethodGet
	}
	if r.host == "" {
		r.host = "host.docker.internal:18080"
	}
	hr := httptest.NewRequest(r.method, "http://"+r.host+r.path, r.body)
	if r.auth != "" {
		hr.Header.Set("Authorization", r.auth)
	}
	w := httptest.NewRecorder()
	f.srv.ServeHTTP(w, hr)
	return w
}

func TestSuccess(t *testing.T) {
	f := newFixture(t)
	for _, host := range []string{"host.docker.internal:18080", "localhost:18080", "LOCALHOST:18080"} {
		w := f.do(req{host: host, path: "/aws", auth: "Bearer " + f.tokA})
		if w.Code != http.StatusOK {
			t.Fatalf("host %s: status = %d", host, w.Code)
		}
		if w.Body.String() != "secret-output" {
			t.Errorf("body = %q", w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/octet-stream" {
			t.Errorf("Content-Type = %q", ct)
		}
		if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q", cc)
		}
	}
	if got := strings.Join(f.run.calls[0], " "); got != "/bin/aws-vault export --format=json dev" {
		t.Errorf("argv = %q", got)
	}
}

func TestRequestDataIsNotPassed(t *testing.T) {
	f := newFixture(t)
	w := f.do(req{path: "/aws?profile=prod&x=--evil", auth: "Bearer " + f.tokA, body: strings.NewReader("--evil")})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if got := strings.Join(f.run.calls[0], " "); got != "/bin/aws-vault export --format=json dev" {
		t.Errorf("argv = %q", got)
	}
}

func TestRejections(t *testing.T) {
	f := newFixture(t)
	tests := []struct {
		name string
		r    req
		want int
	}{
		{"bad host", req{host: "example.com:18080", path: "/aws", auth: "Bearer " + f.tokA}, 403},
		{"wrong port", req{host: "localhost:18081", path: "/aws", auth: "Bearer " + f.tokA}, 403},
		{"no port", req{host: "localhost", path: "/aws", auth: "Bearer " + f.tokA}, 403},
		{"ip host", req{host: "127.0.0.1:18080", path: "/aws", auth: "Bearer " + f.tokA}, 403},
		{"bad host beats method", req{method: "POST", host: "evil.test", path: "/aws"}, 403},
		{"post", req{method: "POST", path: "/aws", auth: "Bearer " + f.tokA}, 405},
		{"head", req{method: "HEAD", path: "/aws", auth: "Bearer " + f.tokA}, 405},
		{"method beats auth", req{method: "PUT", path: "/aws"}, 405},
		{"no token", req{path: "/aws"}, 401},
		{"no token, unknown call", req{path: "/nope"}, 401},
		{"wrong token", req{path: "/aws", auth: "Bearer " + auth.NewToken()}, 401},
		{"wrong scheme", req{path: "/aws", auth: "Basic " + f.tokA}, 401},
		{"bare token", req{path: "/aws", auth: f.tokA}, 401},
		{"empty bearer", req{path: "/aws", auth: "Bearer "}, 401},
		{"other sandbox's call", req{path: "/foo", auth: "Bearer " + f.tokA}, 404},
		{"unknown call", req{path: "/nope", auth: "Bearer " + f.tokA}, 404},
		{"root", req{path: "/", auth: "Bearer " + f.tokA}, 404},
		{"nested path", req{path: "/aws/x", auth: "Bearer " + f.tokA}, 404},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := f.do(tt.r)
			if w.Code != tt.want {
				t.Errorf("status = %d, want %d", w.Code, tt.want)
			}
			if w.Code == 405 && w.Header().Get("Allow") != "GET" {
				t.Errorf("Allow = %q", w.Header().Get("Allow"))
			}
		})
	}
	if len(f.run.calls) != 0 {
		t.Errorf("runner called %d times", len(f.run.calls))
	}
}

func TestUnauthenticatedResponsesAreIdentical(t *testing.T) {
	f := newFixture(t)
	known := f.do(req{path: "/aws"})
	unknown := f.do(req{path: "/nope"})
	if known.Code != unknown.Code || known.Body.String() != unknown.Body.String() {
		t.Errorf("known: %d %q, unknown: %d %q", known.Code, known.Body, unknown.Code, unknown.Body)
	}
}

func TestDuplicateAuthorizationHeader(t *testing.T) {
	f := newFixture(t)
	hr := httptest.NewRequest(http.MethodGet, "http://localhost:18080/aws", nil)
	hr.Header.Add("Authorization", "Bearer "+f.tokA)
	hr.Header.Add("Authorization", "Bearer "+f.tokB)
	w := httptest.NewRecorder()
	f.srv.ServeHTTP(w, hr)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d", w.Code)
	}
}

func TestRunnerErrors(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{runner.ErrFailed, 502},
		{runner.ErrOutputTooLarge, 502},
		{errors.New("exec: no such file"), 502},
		{runner.ErrTimeout, 504},
		{runner.ErrCanceled, 503},
	}
	for _, tt := range tests {
		f := newFixture(t)
		f.run.err = tt.err
		w := f.do(req{path: "/foo", auth: "Bearer " + f.tokB})
		if w.Code != tt.want {
			t.Errorf("%v: status = %d, want %d", tt.err, w.Code, tt.want)
		}
		if strings.Contains(w.Body.String(), "secret-output") {
			t.Errorf("%v: body leaks output", tt.err)
		}
	}
}

func TestShuttingDown(t *testing.T) {
	f := newFixture(t)
	f.cancel()
	if w := f.do(req{path: "/aws", auth: "Bearer " + f.tokA}); w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d", w.Code)
	}
	if len(f.run.calls) != 0 {
		t.Error("runner called during shutdown")
	}
}

func TestLogging(t *testing.T) {
	f := newFixture(t)
	f.run.res.Stderr = []byte("mfa prompt shown")
	f.do(req{path: "/aws", auth: "Bearer " + f.tokA})
	f.do(req{path: "/aws", auth: "Bearer " + f.tokB})
	f.do(req{path: "/aws", auth: "Bearer wrong"})
	logs := f.log.String()

	for _, want := range []string{
		"sandbox=alpha call=aws status=200",
		"sandbox=beta call=aws status=404",
		"sandbox=- call=aws status=401",
		`stderr="mfa prompt shown"`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}
	for _, secret := range []string{f.tokA, f.tokB, "secret-output", "wrong"} {
		if strings.Contains(logs, secret) {
			t.Errorf("log contains %q", secret)
		}
	}
	if n := strings.Count(logs, "msg=request"); n != 3 {
		t.Errorf("%d request lines, want 3", n)
	}
}
