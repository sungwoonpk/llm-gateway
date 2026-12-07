//go:build unix

package main

import (
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

	"github.com/sungwoonpk/llm-gateway/internal/mock"
)

func hup(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
}

func TestSIGHUPReloadsTheConfigurationOfARunningGateway(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()
	path := writeConfigWith(t, up.URL, withObservability("127.0.0.1:0", ""))
	api, logs, stop := startServe(t, path, upKey)
	metrics := waitFor(t, logs, metricsAddr)

	if chatWithKey(t, api, secondKey) != 401 {
		t.Fatal("the second key should not work yet")
	}
	rewriteConfig(t, path, up.URL, func(c map[string]any) { withObservability("127.0.0.1:0", "")(c); withSecondTeam(c) })
	hup(t)
	eventually(t, "the new key to work", func() bool { return chatWithKey(t, api, secondKey) == 200 })
	if chatWithKey(t, api, "lgw-test") != 200 {
		t.Fatal("the old key stopped working")
	}

	// The next signal finds a file that is broken. The gateway keeps what it has and counts the refusal.
	if err := writeFile(path, "not json"); err != nil {
		t.Fatal(err)
	}
	hup(t)
	eventually(t, "the refusal to be logged", func() bool { return strings.Contains(logs.String(), "the file cannot be used") })
	if chatWithKey(t, api, secondKey) != 200 {
		t.Fatal("a broken file took the configuration away")
	}
	_, page := get(t, "http://"+metrics+"/metrics")
	for _, want := range []string{`llm_gateway_config_reloads_total{result="ok"} 1`, `llm_gateway_config_reloads_total{result="invalid"} 1`} {
		if !strings.Contains(page, want) {
			t.Fatalf("missing %s in:\n%s", want, page)
		}
	}

	stop()
}
