package config

import (
	"strings"
	"testing"
)

func parsed(t *testing.T, body string) *Config {
	t.Helper()
	c, err := Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAConfigurationDiffersFromItselfInNothing(t *testing.T) {
	a, b := parsed(t, valid()), parsed(t, valid())
	if got := a.RestartSections(b); len(got) != 0 {
		t.Fatalf("restart sections: %v", got)
	}
	if got := a.Changes(b); len(got) != 0 {
		t.Fatalf("changes: %v", got)
	}
}

func TestEverySettingThatIsReadOnlyAtStartUpNeedsARestart(t *testing.T) {
	base := parsed(t, valid())
	for name, tc := range map[string]struct{ from, to, want string }{
		"listen":                  {`"providers"`, `"listen": "127.0.0.1:9999", "providers"`, "listen"},
		"max_body_bytes":          {`"providers"`, `"max_body_bytes": 2048, "providers"`, "max_body_bytes"},
		"shutdown_timeout":        {`"providers"`, `"shutdown_timeout": "3s", "providers"`, "shutdown_timeout"},
		"routing":                 {`"providers"`, `"routing": {"max_attempts_per_target": 3}, "providers"`, "routing"},
		"limiter":                 {`"providers"`, `"limiter": {"default_max_output_tokens": 7}, "providers"`, "limiter"},
		"observability":           {`"providers"`, `"observability": {"metrics_listen": "127.0.0.1:9464"}, "providers"`, "observability"},
		"a provider's url":        {`http://127.0.0.1:9001/v1/`, `http://127.0.0.1:9002/v1/`, "providers"},
		"a provider's slow_after": {`"base_url"`, `"slow_after": "1s", "base_url"`, "providers"},
	} {
		t.Run(name, func(t *testing.T) {
			next := parsed(t, strings.Replace(valid(), tc.from, tc.to, 1))
			if got := base.RestartSections(next); len(got) != 1 || got[0] != tc.want {
				t.Fatalf("restart sections: %v, want [%s]", got, tc.want)
			}
		})
	}
}

func TestTeamsAndModelsNeedNoRestart(t *testing.T) {
	base := parsed(t, valid())
	for name, body := range map[string]string{
		"a team's limits":  strings.Replace(valid(), `"keys": [`, `"limits": {"requests_per_minute": 5}, "keys": [`, 1),
		"a key's limits":   strings.Replace(valid(), `"sha256"`, `"limits": {"requests_per_minute": 5}, "sha256"`, 1),
		"a new key":        strings.Replace(valid(), `"keys": [`, `"keys": [{"id": "k2", "sha256": "`+hashB+`"}, `, 1),
		"a new model":      strings.Replace(valid(), `"models": [{`, `"models": [{"alias": "extra", "targets": [{"provider": "p1", "model": "n"}]}, {`, 1),
		"a model's prices": strings.Replace(valid(), `"model": "m"`, `"model": "m", "price": {"input_per_million_usd": 1, "output_per_million_usd": 2}`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			next := parsed(t, body)
			if got := base.RestartSections(next); len(got) != 0 {
				t.Fatalf("restart sections: %v", got)
			}
			if got := base.Changes(next); len(got) != 1 {
				t.Fatalf("changes: %v", got)
			}
		})
	}
}

func TestChangesNameWhatChangedAndNeverAHash(t *testing.T) {
	price := `"price": {"input_per_million_usd": 1, "output_per_million_usd": 2}`
	base := parsed(t, `{
	  "providers": [{"name": "p1", "base_url": "http://127.0.0.1:9001/v1"}],
	  "models": [
	    {"alias": "smart", "targets": [{"provider": "p1", "model": "m"}]},
	    {"alias": "gone", "targets": [{"provider": "p1", "model": "m"}]}
	  ],
	  "teams": [
	    {"name": "kept", "keys": [
	      {"id": "same", "sha256": "`+hashA+`"},
	      {"id": "rotated", "sha256": "`+hashB+`"},
	      {"id": "limited", "sha256": "`+strings.Repeat("a", 64)+`", "limits": {"requests_per_minute": 1}},
	      {"id": "removed", "sha256": "`+strings.Repeat("b", 64)+`"}]},
	    {"name": "dropped", "keys": [{"id": "d", "sha256": "`+strings.Repeat("c", 64)+`"}]}
	  ]}`)
	next := parsed(t, `{
	  "providers": [{"name": "p1", "base_url": "http://127.0.0.1:9001/v1"}],
	  "models": [
	    {"alias": "smart", "targets": [{"provider": "p1", "model": "m", `+price+`}]},
	    {"alias": "fresh", "targets": [{"provider": "p1", "model": "m"}]}
	  ],
	  "teams": [
	    {"name": "kept", "models": ["smart"], "limits": {"budget_usd": 1}, "keys": [
	      {"id": "same", "sha256": "`+hashA+`"},
	      {"id": "rotated", "sha256": "`+strings.Repeat("d", 64)+`"},
	      {"id": "limited", "sha256": "`+strings.Repeat("a", 64)+`", "limits": {"requests_per_minute": 2}},
	      {"id": "added", "sha256": "`+strings.Repeat("e", 64)+`"}]},
	    {"name": "new", "keys": [{"id": "n1", "sha256": "`+strings.Repeat("f", 64)+`"}, {"id": "n2", "sha256": "`+strings.Repeat("9", 64)+`"}]}
	  ]}`)
	got := base.Changes(next)
	want := []string{
		`model "fresh" added`,
		`model "gone" removed`,
		`model "smart" changed (its chain or its prices)`,
		`team "dropped" removed`,
		`team "kept": its limits changed`,
		`team "kept": its list of models changed`,
		`team "kept": key "added" added`,
		`team "kept": key "limited" has new limits`,
		`team "kept": key "removed" removed`,
		`team "kept": key "rotated" has a new secret`,
		`team "new" added with 2 keys`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("changes:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, line := range got {
		for _, h := range []string{hashA, hashB, strings.Repeat("d", 64)} {
			if strings.Contains(line, h) {
				t.Fatalf("a key's hash is in %q", line)
			}
		}
	}
}
