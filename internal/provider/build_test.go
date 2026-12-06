package provider

import (
	"strings"
	"testing"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/config"
)

func TestBuild(t *testing.T) {
	env := map[string]string{"KEY_A": "secret-a"}
	getenv := func(k string) string { return env[k] }
	cfgs := []config.Provider{
		{Name: "a", Type: "openai", BaseURL: "http://x/v1", APIKeyEnv: "KEY_A", RequestTimeout: config.Duration{Duration: time.Second}, StreamIdleTimeout: config.Duration{Duration: time.Second}},
		{Name: "local", Type: "openai", BaseURL: "http://localhost:11434/v1"},
	}
	got, err := Build(cfgs, getenv)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["a"].Name() != "a" || got["local"].Name() != "local" {
		t.Fatalf("%v", got)
	}
	if got["a"].(*OpenAI).apiKey != "secret-a" || got["local"].(*OpenAI).apiKey != "" {
		t.Fatal("keys were not read from the environment as configured")
	}
}

func TestBuildFailsWhenAKeyIsMissing(t *testing.T) {
	cfgs := []config.Provider{
		{Name: "a", Type: "openai", BaseURL: "http://x", APIKeyEnv: "KEY_A"},
		{Name: "b", Type: "openai", BaseURL: "http://x", APIKeyEnv: "KEY_B"},
	}
	_, err := Build(cfgs, func(string) string { return "" })
	if err == nil || !strings.Contains(err.Error(), "KEY_A") || !strings.Contains(err.Error(), "KEY_B") {
		t.Fatalf("every missing variable should be named: %v", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatal("an error must never carry a key")
	}
}

func TestBuildRejectsUnknownType(t *testing.T) {
	_, err := Build([]config.Provider{{Name: "a", Type: "smoke-signals"}}, func(string) string { return "" })
	if err == nil || !strings.Contains(err.Error(), "unknown type") {
		t.Fatal(err)
	}
}
