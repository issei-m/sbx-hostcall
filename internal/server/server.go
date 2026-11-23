// Package server implements the sbx-hostcall HTTP handler.
package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/issei-m/sbx-hostcall/internal/auth"
	"github.com/issei-m/sbx-hostcall/internal/config"
	"github.com/issei-m/sbx-hostcall/internal/runner"
)

const maxLoggedCall = 64

// Runner runs a configured argv.
type Runner interface {
	Run(ctx context.Context, argv []string) (runner.Result, error)
}

// Server serves GET /<call> for authenticated sandboxes.
type Server struct {
	ctx    context.Context
	hosts  []string
	tokens *auth.Registry
	runner Runner
	logger *slog.Logger
}

// New returns a Server for the given port. ctx is canceled when the daemon
// shuts down; running commands are then killed and requests get 503.
func New(ctx context.Context, port int, tokens *auth.Registry, r Runner, logger *slog.Logger) *Server {
	p := strconv.Itoa(port)
	return &Server{
		ctx:    ctx,
		hosts:  []string{"host.docker.internal:" + p, "localhost:" + p},
		tokens: tokens,
		runner: r,
		logger: logger,
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	call := strings.TrimPrefix(r.URL.Path, "/")
	sandbox, status := s.handle(w, r, call)

	if len(call) > maxLoggedCall {
		call = call[:maxLoggedCall] + "..."
	}
	name := "-"
	if sandbox != nil {
		name = sandbox.Name
	}
	s.logger.Info("request",
		"sandbox", name,
		"call", call,
		"status", status,
		"duration", time.Since(start).Round(time.Millisecond),
	)
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request, call string) (*config.Sandbox, int) {
	if !s.allowedHost(r.Host) {
		return nil, fail(w, http.StatusForbidden)
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		return nil, fail(w, http.StatusMethodNotAllowed)
	}
	token, ok := bearerToken(r)
	var sandbox *config.Sandbox
	if ok {
		sandbox = s.tokens.Lookup(token)
	}
	if sandbox == nil {
		w.Header().Set("WWW-Authenticate", "Bearer")
		return nil, fail(w, http.StatusUnauthorized)
	}
	argv, ok := sandbox.Calls[call]
	if !ok {
		return sandbox, fail(w, http.StatusNotFound)
	}
	if s.ctx.Err() != nil {
		return sandbox, fail(w, http.StatusServiceUnavailable)
	}

	res, err := s.runner.Run(s.ctx, argv)
	if len(res.Stderr) > 0 {
		s.logger.Debug("command stderr", "sandbox", sandbox.Name, "call", call, "stderr", string(res.Stderr))
	}
	switch {
	case err == nil:
		h := w.Header()
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Length", strconv.Itoa(len(res.Stdout)))
		w.WriteHeader(http.StatusOK)
		w.Write(res.Stdout)
		return sandbox, http.StatusOK
	case errors.Is(err, runner.ErrTimeout):
		return sandbox, fail(w, http.StatusGatewayTimeout)
	case errors.Is(err, runner.ErrCanceled):
		return sandbox, fail(w, http.StatusServiceUnavailable)
	default:
		s.logger.Warn("command failed", "sandbox", sandbox.Name, "call", call, "err", err)
		return sandbox, fail(w, http.StatusBadGateway)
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

func bearerToken(r *http.Request) (string, bool) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", false
	}
	return token, true
}

func fail(w http.ResponseWriter, status int) int {
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, http.StatusText(status), status)
	return status
}
