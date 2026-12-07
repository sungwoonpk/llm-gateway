package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/gateway"
)

// reloadConfig reads the configuration file again and gives it to the running gateway. Whatever goes wrong, the gateway
// keeps serving with the configuration it has, and the log says which kind of thing it was.
func reloadConfig(path string, gw *gateway.Gateway, log *slog.Logger) {
	next, err := config.Load(path)
	if err != nil {
		gw.RejectReload()
		log.Error("configuration reload refused: the file cannot be used, nothing has changed", "error", err.Error())
		return
	}
	changes, err := gw.Reload(next)
	var restart *gateway.RestartError
	switch {
	case errors.As(err, &restart):
		log.Warn("configuration reload refused: it changes settings that are only read at start-up, nothing has changed",
			"needs_restart", restart.Sections, "error", err.Error())
	case err != nil:
		log.Error("configuration reload failed, nothing has changed", "error", err.Error())
	default:
		log.Info("configuration reloaded", "changes", changes)
	}
}

// reloadOnRequest reloads the configuration each time something arrives on requests, until ctx ends.
func reloadOnRequest(ctx context.Context, requests <-chan struct{}, path string, gw *gateway.Gateway, log *slog.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-requests:
			reloadConfig(path, gw, log)
		}
	}
}
