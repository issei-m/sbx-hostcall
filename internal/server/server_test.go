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
	"time"

	"github.com/issei-m/sbx-hostcall/internal/config"
	"github.com/issei-m/sbx-hostcall/internal/runner"
	"github.com/issei-m/sbx-hostcall/internal/sbx"
)

const (
	port      = 18080
	idAlpha   = "ce950d47-9b4c-4620-a264-b46782644db1"
	idBeta    = "0f6c1e2a-3b4d-4e5f-8a9b-0c1d2e3f4a5b"
	idStopped = "11111111-2222-4333-8444-555555555555"
	idOther   = "99999999-2222-4333-8444-555555555555"
	idUnknown = "00000000-0000-4000-8000-000000000000"
)

type fakeRunner struct {
	mu    sync.Mutex
	calls [][]string
	res   runner.Result
	err   error
	// gate, if set, blocks every run until it is closed.
	gate chan struct{}
}

func (f *fakeRunner) Run(ctx context.Context, argv []string) (runner.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, argv)
	gate := f.gate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return f.res, f.err
}

func (f *fakeRunner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type fakeResolver struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (f *fakeResolver) Resolve(ctx context.Context, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return "", f.err
	}
	switch strings.ToLower(id) {
	case idAlpha:
		return "alpha", nil
	case idBeta:
		return "beta", nil
	case idStopped:
		return "alpha", sbx.ErrNotRunning
	case idOther:
		return "unconfigured", nil
	}
	return "", sbx.ErrNotFound
}

type fixture struct {
	srv    *Server
	run    *fakeRunner
	res    *fakeResolver
	log    *syncBuffer
	cancel context.CancelFunc
}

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

func newFixture(t *testing.T) *fixture {
	t.Helper()
	sandboxes := []config.Sandbox{
		{Name: "alpha", Calls: map[string][]string{
			"aws": {"/bin/deliver-aws", "alpha"},
			"foo": {"/bin/fnox-sync", "alpha"},
		}},
		{Name: "beta", Calls: map[string][]string{
			"foo": {"/bin/fnox-sync", "beta"},
		}},
	}
	f := &fixture{run: &fakeRunner{}, res: &fakeResolver{}, log: &syncBuffer{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f.cancel = cancel
	logger := slog.New(slog.NewTextHandler(f.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.srv = New(ctx, port, sandboxes, f.res, f.run, logger)
	return f
}

type req struct {
	method, host, path, id string
	header                 http.Header
	body                   io.Reader
}

func (f *fixture) do(r req) *httptest.ResponseRecorder {
	if r.method == "" {
		r.method = http.MethodPost
	}
	if r.host == "" {
		r.host = "host.docker.internal:18080"
	}
	hr := httptest.NewRequest(r.method, "http://"+r.host+r.path, r.body)
	if r.id != "" {
		hr.Header.Set(IDHeader, r.id)
	}
	for k, vs := range r.header {
		for _, v := range vs {
			hr.Header.Add(k, v)
		}
	}
	w := httptest.NewRecorder()
	f.srv.ServeHTTP(w, hr)
	return w
}

func TestSuccess(t *testing.T) {
	f := newFixture(t)
	for _, host := range []string{"host.docker.internal:18080", "localhost:18080", "LOCALHOST:18080"} {
		w := f.do(req{host: host, path: "/aws", id: idAlpha})
		if w.Code != http.StatusNoContent {
			t.Fatalf("host %s: status = %d", host, w.Code)
		}
		if w.Body.Len() != 0 {
			t.Errorf("body = %q", w.Body.String())
		}
		if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q", cc)
		}
	}
	if got := strings.Join(f.run.calls[0], " "); got != "/bin/deliver-aws alpha" {
		t.Errorf("argv = %q", got)
	}
	// The id is matched regardless of case.
	if w := f.do(req{path: "/foo", id: strings.ToUpper(idBeta)}); w.Code != http.StatusNoContent {
		t.Errorf("upper-case id: %d", w.Code)
	}
	if got := strings.Join(f.run.calls[3], " "); got != "/bin/fnox-sync beta" {
		t.Errorf("argv = %q", got)
	}
}

func TestRequestDataIsNotPassed(t *testing.T) {
	f := newFixture(t)
	w := f.do(req{path: "/aws?profile=prod&x=--evil", id: idAlpha, body: strings.NewReader("--evil"),
		header: http.Header{"X-Args": {"--evil"}}})
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d", w.Code)
	}
	if got := strings.Join(f.run.calls[0], " "); got != "/bin/deliver-aws alpha" {
		t.Errorf("argv = %q", got)
	}
}

func TestRejections(t *testing.T) {
	tests := []struct {
		name     string
		r        req
		want     int
		resolved bool
	}{
		{"bad host", req{host: "example.com:18080", path: "/aws", id: idAlpha}, 403, false},
		{"wrong port", req{host: "localhost:18081", path: "/aws", id: idAlpha}, 403, false},
		{"no port", req{host: "localhost", path: "/aws", id: idAlpha}, 403, false},
		{"ip host", req{host: "127.0.0.1:18080", path: "/aws", id: idAlpha}, 403, false},
		{"origin", req{path: "/aws", id: idAlpha, header: http.Header{"Origin": {"https://evil.test"}}}, 403, false},
		{"null origin", req{path: "/aws", id: idAlpha, header: http.Header{"Origin": {"null"}}}, 403, false},
		{"same origin", req{path: "/aws", id: idAlpha, header: http.Header{"Origin": {"http://localhost:18080"}}}, 403, false},
		{"empty origin", req{path: "/aws", id: idAlpha, header: http.Header{"Origin": {""}}}, 403, false},
		{"sec-fetch-site", req{path: "/aws", id: idAlpha, header: http.Header{"Sec-Fetch-Site": {"cross-site"}}}, 403, false},
		{"sec-fetch-mode", req{path: "/aws", id: idAlpha, header: http.Header{"Sec-Fetch-Mode": {"no-cors"}}}, 403, false},
		{"bad host beats method", req{method: "GET", host: "evil.test", path: "/aws"}, 403, false},
		{"browser beats method", req{method: "OPTIONS", path: "/aws", header: http.Header{"Origin": {"https://evil.test"}}}, 403, false},
		{"get", req{method: "GET", path: "/aws", id: idAlpha}, 405, false},
		{"head", req{method: "HEAD", path: "/aws", id: idAlpha}, 405, false},
		{"options", req{method: "OPTIONS", path: "/aws", id: idAlpha}, 405, false},
		{"put", req{method: "PUT", path: "/aws", id: idAlpha}, 405, false},
		{"no id", req{path: "/aws"}, 404, false},
		{"malformed id", req{path: "/aws", id: "alpha"}, 404, false},
		{"id with suffix", req{path: "/aws", id: idAlpha + "x"}, 404, false},
		{"two ids", req{path: "/aws", id: idAlpha, header: http.Header{IDHeader: {idBeta}}}, 404, false},
		{"unknown id", req{path: "/aws", id: idUnknown}, 404, true},
		{"stopped sandbox", req{path: "/aws", id: idStopped}, 404, true},
		{"unconfigured sandbox", req{path: "/aws", id: idOther}, 404, true},
		{"other sandbox's call", req{path: "/aws", id: idBeta}, 404, true},
		{"unknown call", req{path: "/nope", id: idAlpha}, 404, true},
		{"root", req{path: "/", id: idAlpha}, 404, true},
		{"nested path", req{path: "/aws/x", id: idAlpha}, 404, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			w := f.do(tt.r)
			if w.Code != tt.want {
				t.Errorf("status = %d, want %d", w.Code, tt.want)
			}
			if w.Body.Len() != 0 {
				t.Errorf("body = %q", w.Body.String())
			}
			if w.Code == 405 && w.Header().Get("Allow") != "POST" {
				t.Errorf("Allow = %q", w.Header().Get("Allow"))
			}
			if (f.res.calls > 0) != tt.resolved {
				t.Errorf("resolver called %d times", f.res.calls)
			}
			if n := f.run.count(); n != 0 {
				t.Errorf("runner called %d times", n)
			}
		})
	}
}

func TestNotFoundResponsesAreIdentical(t *testing.T) {
	f := newFixture(t)
	var first *httptest.ResponseRecorder
	for _, r := range []req{
		{path: "/aws"},
		{path: "/aws", id: "bogus"},
		{path: "/aws", id: idUnknown},
		{path: "/aws", id: idStopped},
		{path: "/aws", id: idOther},
		{path: "/nope", id: idAlpha},
	} {
		w := f.do(r)
		if first == nil {
			first = w
			continue
		}
		if w.Code != first.Code || w.Body.String() != first.Body.String() || !sameHeaders(w.Header(), first.Header()) {
			t.Errorf("%+v: %d %v %q differs from %d %v %q", r, w.Code, w.Header(), w.Body, first.Code, first.Header(), first.Body)
		}
	}
}

func sameHeaders(a, b http.Header) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if strings.Join(a[k], ",") != strings.Join(b[k], ",") {
			return false
		}
	}
	return true
}

func TestResolverFailure(t *testing.T) {
	f := newFixture(t)
	f.res.err = errors.New("sbx ls: exit status 1: not signed in")
	if w := f.do(req{path: "/aws", id: idAlpha}); w.Code != http.StatusBadGateway {
		t.Errorf("status = %d", w.Code)
	}
	if f.run.count() != 0 {
		t.Error("runner called")
	}
	if !strings.Contains(f.log.String(), "not signed in") {
		t.Errorf("error not logged:\n%s", f.log)
	}
}

func TestRunnerErrors(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{runner.ErrFailed, 502},
		{errors.New("exec: no such file"), 502},
		{runner.ErrCoolingDown, 429},
		{runner.ErrTimeout, 504},
		{runner.ErrCanceled, 503},
	}
	for _, tt := range tests {
		f := newFixture(t)
		f.run.err = tt.err
		w := f.do(req{path: "/foo", id: idBeta})
		if w.Code != tt.want {
			t.Errorf("%v: status = %d, want %d", tt.err, w.Code, tt.want)
		}
		if w.Body.Len() != 0 || w.Header().Get("Retry-After") != "" {
			t.Errorf("%v: response carries data: %v %q", tt.err, w.Header(), w.Body)
		}
	}
}

func TestShuttingDown(t *testing.T) {
	f := newFixture(t)
	f.cancel()
	if w := f.do(req{path: "/aws", id: idAlpha}); w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d", w.Code)
	}
	if f.run.count() != 0 {
		t.Error("runner called during shutdown")
	}
}

// waitRuns waits until the runner has been entered n times.
func waitRuns(t *testing.T, f *fixture, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for f.run.count() < n {
		if time.Now().After(deadline) {
			t.Fatalf("runner entered %d times, want %d", f.run.count(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestConcurrentRequestsShareARun(t *testing.T) {
	f := newFixture(t)
	f.run.gate = make(chan struct{})
	f.run.err = runner.ErrFailed

	codes := make(chan int, 10)
	send := func(r req) {
		go func() { codes <- f.do(r).Code }()
	}
	send(req{path: "/aws", id: idAlpha})
	waitRuns(t, f, 1)
	for i := 0; i < 5; i++ {
		send(req{path: "/aws", id: idAlpha})
	}
	// A different call, and the same call name for another sandbox, run on
	// their own.
	send(req{path: "/foo", id: idAlpha})
	send(req{path: "/foo", id: idBeta})
	waitRuns(t, f, 3)
	// Let every request get past the resolver and join its flight.
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.res.mu.Lock()
		n := f.res.calls
		f.res.mu.Unlock()
		if n == 8 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("resolver called %d times", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	close(f.run.gate)

	for i := 0; i < 8; i++ {
		if c := <-codes; c != http.StatusBadGateway {
			t.Errorf("status = %d", c)
		}
	}
	if n := f.run.count(); n != 3 {
		t.Errorf("runner called %d times, want 3", n)
	}
	logs := f.log.String()
	if n := strings.Count(logs, "shared=true"); n != 5 {
		t.Errorf("%d shared requests logged, want 5:\n%s", n, logs)
	}
	if n := strings.Count(logs, `msg="command failed"`); n != 3 {
		t.Errorf("%d failures logged, want 3", n)
	}

	// Once the run is over, the next request runs again.
	f.run.gate = nil
	f.run.err = nil
	if w := f.do(req{path: "/aws", id: idAlpha}); w.Code != http.StatusNoContent {
		t.Errorf("after the flight: %d", w.Code)
	}
	if n := f.run.count(); n != 4 {
		t.Errorf("runner called %d times, want 4", n)
	}
}

func TestLogging(t *testing.T) {
	f := newFixture(t)
	f.run.res.Stderr = []byte("mfa prompt shown")
	f.do(req{path: "/aws", id: idAlpha})
	f.do(req{path: "/aws", id: idBeta})
	f.do(req{path: "/aws", id: idUnknown})
	f.do(req{path: "/aws", id: idStopped})
	f.do(req{path: "/aws", header: http.Header{"Origin": {"https://evil.test"}}})
	logs := f.log.String()

	for _, want := range []string{
		"sandbox=alpha call=aws status=204",
		`sandbox=beta call=aws status=404`, `reason="no such call"`,
		`sandbox=- call=aws status=404`, `reason="unknown sandbox id"`,
		`sandbox=alpha call=aws status=404`, `reason="sandbox not running"`,
		`sandbox=- call=aws status=403`, `reason="browser request"`,
		`stderr="mfa prompt shown"`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}
	for _, secret := range []string{idAlpha, idBeta, idUnknown, idStopped, "evil.test"} {
		if strings.Contains(logs, secret) {
			t.Errorf("log contains %q", secret)
		}
	}
	if n := strings.Count(logs, "msg=request"); n != 5 {
		t.Errorf("%d request lines, want 5", n)
	}
}
