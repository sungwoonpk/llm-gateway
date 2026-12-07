package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"

	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/gateway"
	"github.com/sungwoonpk/llm-gateway/internal/httpserve"
	"github.com/sungwoonpk/llm-gateway/internal/provider"
)

func newLogger(w io.Writer, level string) (*slog.Logger, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("-log-level %q: use debug, info, warn or error", level)
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: l})), nil
}

func serveCmd(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "", "path of the JSON configuration file (required)")
	level := fs.String("log-level", "info", "debug, info, warn or error")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *path == "" {
		fmt.Fprintln(stderr, "serve: -config is required")
		return 2
	}
	log, err := newLogger(stderr, *level)
	if err != nil {
		fmt.Fprintln(stderr, "serve:", err)
		return 2
	}
	cfg, err := config.Load(*path)
	if err != nil {
		fmt.Fprintln(stderr, "serve:", err)
		return 1
	}
	providers, err := provider.Build(cfg.Providers, getenv)
	if err != nil {
		fmt.Fprintln(stderr, "serve:", err)
		return 1
	}
	gw, err := gateway.New(cfg, providers, log)
	if err != nil {
		fmt.Fprintln(stderr, "serve:", err)
		return 1
	}
	lim, closer, err := buildLimiter(cfg, getenv, log)
	if err != nil {
		fmt.Fprintln(stderr, "serve:", err)
		return 1
	}
	defer func() { _ = closer.Close() }()
	gw.SetLimiter(lim)
	ledger, ledgerCloser, err := buildUsage(cfg, getenv, log)
	if err != nil {
		fmt.Fprintln(stderr, "serve:", err)
		return 1
	}
	defer func() { _ = ledgerCloser.Close() }()
	gw.SetUsage(ledger)
	// The ledger writes its totals in the background. When serving ends it writes the last ones, and the connection is
	// closed only after that.
	uctx, stopUsage := context.WithCancel(ctx)
	usageDone := make(chan struct{})
	go func() { defer close(usageDone); ledger.Run(uctx) }()
	defer func() { stopUsage(); <-usageDone }()
	stopTelemetry, err := startTelemetry(ctx, cfg, gw, log)
	if err != nil {
		fmt.Fprintln(stderr, "serve:", err)
		return 1
	}
	defer stopTelemetry()
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		fmt.Fprintln(stderr, "serve:", err)
		return 1
	}
	// SIGHUP makes the gateway read the configuration file again. The reload loop is done before serve returns, so that
	// it cannot log after "stopped".
	rctx, stopReload := context.WithCancel(ctx)
	reloads := make(chan struct{}, 1)
	stopSignal := reloadSignal(reloads)
	reloadDone := make(chan struct{})
	go func() { defer close(reloadDone); reloadOnRequest(rctx, reloads, *path, gw, log) }()
	defer func() { stopSignal(); stopReload(); <-reloadDone }()
	log.Info("listening", "addr", ln.Addr().String(), "providers", len(cfg.Providers), "models", len(cfg.Models), "teams", len(cfg.Teams), "limiter", limiterMode(cfg))
	if err := httpserve.Serve(ctx, ln, gw, cfg.ShutdownTimeout.Duration); err != nil {
		log.Error("stopped with an error", "error", err.Error())
		return 1
	}
	log.Info("stopped")
	return 0
}
