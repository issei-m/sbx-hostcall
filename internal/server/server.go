// Package server implements the sbx-hostcall HTTP handler.
package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/issei-m/sbx-hostcall/internal/config"
	"github.com/issei-m/sbx-hostcall/internal/runner"
	"github.com/issei-m/sbx-hostcall/internal/sbx"
)

// IDHeader carries the caller's SANDBOX_ID.
const IDHeader = "Sbx-Sandbox-Id"

const maxLoggedCall = 64

var uuidRE = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

// Runner runs a configured argv.
type Runner interface {
	Run(ctx context.Context, argv []string) (runner.Result, error)
}

// Resolver maps a sandbox id to the name of a running sandbox. It returns
// sbx.ErrNotFound or sbx.ErrNotRunning for ids that must be refused, with
// the sandbox name when it is known.
type Resolver interface {
	Resolve(ctx context.Context, id string) (string, error)
}

// Server serves POST /<call> for running, configured sandboxes.
type Server struct {
	ctx       context.Context
	hosts     []string
	sandboxes map[string]*config.Sandbox
	resolver  Resolver
	runner    Runner
	logger    *slog.Logger

	mu      sync.Mutex
	flights map[string]*flight
}

// flight is a run shared by every request for the same sandbox and call
// that arrives while it is in progress.
type flight struct {
	done   chan struct{}
	status int
}

// New returns a Server for the given port. ctx is canceled when the daemon
// shuts down; running commands are then killed and requests get 503.
func New(ctx context.Context, port int, sandboxes []config.Sandbox, res Resolver, r Runner, logger *slog.Logger) *Server {
	p := strconv.Itoa(port)
	byName := make(map[string]*config.Sandbox, len(sandboxes))
	for i := range sandboxes {
		byName[sandboxes[i].Name] = &sandboxes[i]
	}
	return &Server{
		ctx:       ctx,
		hosts:     []string{"host.docker.internal:" + p, "localhost:" + p},
		sandboxes: byName,
		resolver:  res,
		runner:    r,
		logger:    logger,
		flights:   map[string]*flight{},
	}
}

// outcome describes a request for the log. reason is set only for
// refusals and never contains request data.
type outcome struct {
	status  int
	sandbox string
	reason  string
	shared  bool
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	call := strings.TrimPrefix(r.URL.Path, "/")
	o := s.handle(r, call)

	h := w.Header()
	h.Set("Cache-Control", "no-store")
	if o.status == http.StatusMethodNotAllowed {
		h.Set("Allow", http.MethodPost)
	}
	// Every response is a bare status code without a body.
	w.WriteHeader(o.status)

	if len(call) > maxLoggedCall {
		call = call[:maxLoggedCall] + "..."
	}
	if o.sandbox == "" {
		o.sandbox = "-"
	}
	attrs := []any{
		"sandbox", o.sandbox,
		"call", call,
		"status", o.status,
		"duration", time.Since(start).Round(time.Millisecond),
	}
	if o.reason != "" {
		attrs = append(attrs, "reason", o.reason)
	}
	if o.shared {
		attrs = append(attrs, "shared", true)
	}
	s.logger.Info("request", attrs...)
}

func (s *Server) handle(r *http.Request, call string) outcome {
	if !s.allowedHost(r.Host) {
		return outcome{status: http.StatusForbidden, reason: "host not allowed"}
	}
	if fromBrowser(r.Header) {
		return outcome{status: http.StatusForbidden, reason: "browser request"}
	}
	if r.Method != http.MethodPost {
		return outcome{status: http.StatusMethodNotAllowed}
	}

	// From here on every refusal is the same 404, so a caller cannot tell an
	// unknown id from a stopped sandbox or a missing call.
	ids := r.Header.Values(IDHeader)
	if len(ids) != 1 || !uuidRE.MatchString(ids[0]) {
		return outcome{status: http.StatusNotFound, reason: "missing or malformed sandbox id"}
	}
	name, err := s.resolver.Resolve(r.Context(), ids[0])
	switch {
	case errors.Is(err, sbx.ErrNotFound):
		return outcome{status: http.StatusNotFound, reason: "unknown sandbox id"}
	case errors.Is(err, sbx.ErrNotRunning):
		return outcome{status: http.StatusNotFound, sandbox: name, reason: "sandbox not running"}
	case r.Context().Err() != nil:
		return outcome{status: http.StatusServiceUnavailable, reason: "request canceled"}
	case err != nil:
		s.logger.Warn("cannot resolve the sandbox id", "err", err)
		return outcome{status: http.StatusBadGateway, reason: "sbx ls failed"}
	}
	sb := s.sandboxes[name]
	if sb == nil {
		return outcome{status: http.StatusNotFound, sandbox: name, reason: "sandbox not configured"}
	}
	argv, ok := sb.Calls[call]
	if !ok {
		return outcome{status: http.StatusNotFound, sandbox: name, reason: "no such call"}
	}
	if s.ctx.Err() != nil {
		return outcome{status: http.StatusServiceUnavailable, sandbox: name}
	}

	status, shared := s.runShared(sb.Name, call, argv)
	return outcome{status: status, sandbox: name, shared: shared}
}

// runShared runs argv unless a run for the same sandbox and call is already
// in progress, in which case it waits for that run and returns its status.
// The run is bound to the daemon's lifetime rather than to the request, so a
// client that gives up does not kill a command others may be waiting for.
func (s *Server) runShared(sandbox, call string, argv []string) (status int, shared bool) {
	key := sandbox + "\x00" + call
	s.mu.Lock()
	if f, ok := s.flights[key]; ok {
		s.mu.Unlock()
		<-f.done
		return f.status, true
	}
	f := &flight{done: make(chan struct{})}
	s.flights[key] = f
	s.mu.Unlock()

	f.status = s.run(sandbox, call, argv)

	s.mu.Lock()
	delete(s.flights, key)
	s.mu.Unlock()
	close(f.done)
	return f.status, false
}

func (s *Server) run(sandbox, call string, argv []string) int {
	res, err := s.runner.Run(s.ctx, argv)
	if len(res.Stderr) > 0 {
		s.logger.Debug("command stderr", "sandbox", sandbox, "call", call, "stderr", string(res.Stderr))
	}
	switch {
	case err == nil:
		return http.StatusNoContent
	case errors.Is(err, runner.ErrCoolingDown):
		return http.StatusTooManyRequests
	case errors.Is(err, runner.ErrTimeout):
		s.logger.Warn("command timed out", "sandbox", sandbox, "call", call)
		return http.StatusGatewayTimeout
	case errors.Is(err, runner.ErrCanceled):
		return http.StatusServiceUnavailable
	default:
		s.logger.Warn("command failed", "sandbox", sandbox, "call", call, "err", err)
		return http.StatusBadGateway
	}
}

func (s *Server) allowedHost(host string) bool {
	for _, h := range s.hosts {
		if strings.EqualFold(host, h) {
			return true
		}
	}
	return false
}

// fromBrowser reports whether the request carries headers that browsers add
// and scripts cannot remove: Origin, sent on every POST, and the Fetch
// Metadata headers.
func fromBrowser(h http.Header) bool {
	for k := range h {
		if k == "Origin" || strings.HasPrefix(k, "Sec-Fetch-") {
			return true
		}
	}
	return false
}
