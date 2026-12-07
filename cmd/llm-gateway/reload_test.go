package main

import (
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/gateway"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
	"github.com/sungwoonpk/llm-gateway/internal/provider"
)

const secondKey = "lgw-second"

// withSecondTeam adds a team with one key to the configuration, as an operator would.
func withSecondTeam(cfg map[string]any) {
	cfg["teams"] = append(cfg["teams"].([]any), map[string]any{
		"name": "second", "keys": []any{map[string]any{"id": "s", "sha256": gateway.HashKey(secondKey)}},
	})
}

func TestReloadConfigSaysWhatItDidAndKeepsTheOldConfigurationWhenItCannot(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()
	path := writeConfig(t, up.URL)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	providers, err := provider.Build(cfg.Providers, upKey)
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, nil))
	gw, err := gateway.New(cfg, providers, log)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw)
	defer srv.Close()
	chat := func(key string) int { return chatWithKey(t, srv.Listener.Addr().String(), key) }

	if chat(secondKey) != 401 {
		t.Fatal("the second key should not work before it is in the file")
	}

	rewriteConfig(t, path, up.URL, withSecondTeam)
	reloadConfig(path, gw, log)
	if chat(secondKey) != 200 || chat("lgw-test") != 200 {
		t.Fatalf("after a reload both keys should work:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), `"msg":"configuration reloaded"`) || !strings.Contains(logs.String(), `team \"second\" added`) {
		t.Fatalf("the log should say what changed:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), gateway.HashKey(secondKey)) || strings.Contains(logs.String(), secondKey) {
		t.Fatal("a key or its hash reached the log")
	}

	// A file that is not valid: nothing changes, and the log says so.
	logs.reset()
	if err := writeFile(path, `{"teams": [`); err != nil {
		t.Fatal(err)
	}
	reloadConfig(path, gw, log)
	if chat(secondKey) != 200 || chat("lgw-test") != 200 {
		t.Fatal("a file that cannot be read took the gateway's configuration away")
	}
	if !strings.Contains(logs.String(), "the file cannot be used, nothing has changed") || !strings.Contains(logs.String(), `"level":"ERROR"`) {
		t.Fatalf("%s", logs.String())
	}

	// A file that wants something only a restart can change: refused whole, even though it also drops a team.
	logs.reset()
	rewriteConfig(t, path, up.URL, func(c map[string]any) { c["listen"] = "127.0.0.1:9" })
	reloadConfig(path, gw, log)
	if chat(secondKey) != 200 {
		t.Fatal("a reload that needs a restart was half applied: the team was dropped")
	}
	if !strings.Contains(logs.String(), `"needs_restart":["listen"]`) || !strings.Contains(logs.String(), `"level":"WARN"`) {
		t.Fatalf("%s", logs.String())
	}
}
