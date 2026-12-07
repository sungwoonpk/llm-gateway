package config

import (
	"fmt"
	"reflect"
	"sort"
)

// What a running gateway can change without a restart is the teams (their keys, limits and model lists) and the models
// (their chains and prices). Everything else is read when the process starts, and holds resources that were made from
// it: a listening socket, provider clients, the circuit breakers, the connection to Redis, the exporters.

// RestartSections lists the settings that differ between c and next and need a restart to change. It is empty when
// next differs from c only in what can be reloaded, or not at all.
func (c *Config) RestartSections(next *Config) []string {
	var out []string
	for _, s := range []struct {
		name string
		a, b any
	}{
		{"listen", c.Listen, next.Listen},
		{"max_body_bytes", c.MaxBodyBytes, next.MaxBodyBytes},
		{"shutdown_timeout", c.ShutdownTimeout, next.ShutdownTimeout},
		{"routing", c.Routing, next.Routing},
		{"limiter", c.Limiter, next.Limiter},
		{"observability", c.Observability, next.Observability},
		{"providers", c.Providers, next.Providers},
	} {
		if !reflect.DeepEqual(s.a, s.b) {
			out = append(out, s.name)
		}
	}
	return out
}

// Changes describes, one line each, what reloading next in place of c changes among the teams and models. It names
// teams, keys and models and never prints a key's hash. The lines are sorted, so the same change reads the same way.
func (c *Config) Changes(next *Config) []string {
	var out []string

	oldModels, newModels := map[string]Model{}, map[string]Model{}
	for _, m := range c.Models {
		oldModels[m.Alias] = m
	}
	for _, m := range next.Models {
		newModels[m.Alias] = m
	}
	for alias, m := range newModels {
		switch old, ok := oldModels[alias]; {
		case !ok:
			out = append(out, fmt.Sprintf("model %q added", alias))
		case !reflect.DeepEqual(old, m):
			out = append(out, fmt.Sprintf("model %q changed (its chain or its prices)", alias))
		}
	}
	for alias := range oldModels {
		if _, ok := newModels[alias]; !ok {
			out = append(out, fmt.Sprintf("model %q removed", alias))
		}
	}

	oldTeams, newTeams := map[string]Team{}, map[string]Team{}
	for _, t := range c.Teams {
		oldTeams[t.Name] = t
	}
	for _, t := range next.Teams {
		newTeams[t.Name] = t
	}
	for name, t := range newTeams {
		old, ok := oldTeams[name]
		if !ok {
			out = append(out, fmt.Sprintf("team %q added with %d keys", name, len(t.Keys)))
			continue
		}
		if !reflect.DeepEqual(old.Models, t.Models) {
			out = append(out, fmt.Sprintf("team %q: its list of models changed", name))
		}
		if !reflect.DeepEqual(old.Limits, t.Limits) {
			out = append(out, fmt.Sprintf("team %q: its limits changed", name))
		}
		oldKeys, newKeys := map[string]Key{}, map[string]Key{}
		for _, k := range old.Keys {
			oldKeys[k.ID] = k
		}
		for _, k := range t.Keys {
			newKeys[k.ID] = k
		}
		for id, k := range newKeys {
			o, had := oldKeys[id]
			switch {
			case !had:
				out = append(out, fmt.Sprintf("team %q: key %q added", name, id))
			default:
				if o.SHA256 != k.SHA256 {
					out = append(out, fmt.Sprintf("team %q: key %q has a new secret", name, id))
				}
				if !reflect.DeepEqual(o.Limits, k.Limits) {
					out = append(out, fmt.Sprintf("team %q: key %q has new limits", name, id))
				}
			}
		}
		for id := range oldKeys {
			if _, ok := newKeys[id]; !ok {
				out = append(out, fmt.Sprintf("team %q: key %q removed", name, id))
			}
		}
	}
	for name := range oldTeams {
		if _, ok := newTeams[name]; !ok {
			out = append(out, fmt.Sprintf("team %q removed", name))
		}
	}
	sort.Strings(out)
	return out
}
