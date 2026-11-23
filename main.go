// Command sbx-hostcall lets Docker Sandboxes run host commands that are
// fixed in advance by the host's configuration.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/issei-m/sbx-hostcall/internal/auth"
	"github.com/issei-m/sbx-hostcall/internal/config"
	"github.com/issei-m/sbx-hostcall/internal/runner"
	"github.com/issei-m/sbx-hostcall/internal/sbx"
	"github.com/issei-m/sbx-hostcall/internal/server"
)

const (
	usage           = "usage: sbx-hostcall serve -config <path> [-debug]"
	shutdownTimeout = 10 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "serve" {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	return serve(ctx, args[1:], stderr)
}

func serve(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to the JSON configuration file")
	debug := fs.Bool("debug", false, "log the stderr of commands")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *configPath == "" || fs.NArg() > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

	cfg, err := config.Load(*configPath)
	if err != nil {
		logger.Error("invalid configuration", "err", err)
		return 1
	}

	// Bind before registering anything so that a second instance on the same
	// port cannot overwrite the tokens of the running one.
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.Port)))
	if err != nil {
		logger.Error("cannot listen", "err", err)
		return 1
	}
	defer ln.Close()

	tokens := register(ctx, cfg, logger)
	if ctx.Err() != nil {
		logger.Info("interrupted during registration")
		return 0
	}
	if tokens.Len() == 0 {
		logger.Error("no sandbox could be registered")
		return 1
	}

	runCtx, killRuns := context.WithCancel(context.Background())
	defer killRuns()
	env := runner.MergeEnv(os.Environ(), cfg.Env)
	handler := server.New(runCtx, cfg.Port, tokens, runner.New(env, cfg.Timeout, *debug), logger)
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	logger.Info("serving", "addr", ln.Addr().String(), "sandboxes", tokens.Len())

	select {
	case <-ctx.Done():
	case err := <-errc:
		logger.Error("server failed", "err", err)
		return 1
	}

	logger.Info("shutting down")
	killRuns()
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		srv.Close()
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server failed", "err", err)
	}
	return 0
}

// register gives every configured sandbox a fresh token. Sandboxes whose
// registration fails are logged and left out.
func register(ctx context.Context, cfg *config.Config, logger *slog.Logger) *auth.Registry {
	tokens := &auth.Registry{}
	for i := range cfg.Sandboxes {
		sb := &cfg.Sandboxes[i]
		if ctx.Err() != nil {
			break
		}
		token := auth.NewToken()
		placeholder, err := registerSandbox(ctx, cfg, sb, token, logger)
		if err != nil {
			logger.Error("cannot register sandbox", "sandbox", sb.Name, "err", err)
			continue
		}
		tokens.Add(token, sb)
		logger.Info("registered sandbox", "sandbox", sb.Name, "placeholder", placeholder)
	}
	return tokens
}

// registerSandbox registers token for sb under a placeholder that stays the
// same across restarts, because sbx refuses to register the same env under a
// different placeholder and sets the placeholder variable in a sandbox only
// when the sandbox is created. The placeholder is the configured one, else
// the one already registered, else one sbx generates on first registration.
// It returns the placeholder, or "-" if a generated one could not be read
// back; the token is registered either way.
func registerSandbox(ctx context.Context, cfg *config.Config, sb *config.Sandbox, token string, logger *slog.Logger) (string, error) {
	existing, err := sbx.Placeholder(ctx, cfg.SbxPath, sb.Name)
	if err != nil {
		return "", err
	}
	placeholder := sb.Placeholder
	switch {
	case placeholder == "":
		placeholder = existing
	case existing != "" && existing != placeholder:
		return "", fmt.Errorf("%s is already registered with placeholder %q, not the configured %q: "+
			"remove placeholder from the configuration to keep the registered one, or remove the registered secret with sbx secret rm",
			sbx.TokenEnv, existing, placeholder)
	}
	if err := sbx.SetToken(ctx, cfg.SbxPath, sb.Name, cfg.SecretHost, placeholder, token); err != nil {
		return "", err
	}
	if placeholder == "" {
		placeholder, err = sbx.Placeholder(ctx, cfg.SbxPath, sb.Name)
		if err == nil && placeholder == "" {
			err = fmt.Errorf("no custom secret sets %s after registration", sbx.TokenEnv)
		}
		if err != nil {
			logger.Warn("cannot read back the generated placeholder", "sandbox", sb.Name, "err", err)
			return "-", nil
		}
	}
	return placeholder, nil
}
