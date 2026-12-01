// Command sbx-hostcall lets Docker Sandboxes trigger host commands that are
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

	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.Port)))
	if err != nil {
		logger.Error("cannot listen", "err", err)
		return 1
	}
	defer ln.Close()

	runCtx, killRuns := context.WithCancel(context.Background())
	defer killRuns()
	env := runner.MergeEnv(os.Environ(), cfg.Env)
	handler := server.New(runCtx, cfg.Port, cfg.Sandboxes,
		sbx.NewLister(runCtx, cfg.SbxPath),
		runner.New(env, cfg.Timeout, cfg.Cooldown, *debug),
		logger)
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	logger.Info("serving", "addr", ln.Addr().String(), "sandboxes", len(cfg.Sandboxes))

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
