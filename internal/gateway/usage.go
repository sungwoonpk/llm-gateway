package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/usage"
)

// maxKeyRangeDays is the longest range a key may ask for in one call. Reading a day costs the store a command, and any
// key can ask, so the range a client chooses is kept small. The operator's report may go back the whole retention.
const maxKeyRangeDays = 31

// SetUsage replaces the ledger, which is a memory-only one when the gateway is built. It must be called before the
// gateway serves requests.
func (g *Gateway) SetUsage(l *usage.Ledger) { g.usage = l }

// recordUsage adds a finished chat request to the ledger. Only requests with a valid key count: a request that did not
// say who it is has no one to count it for. The request belongs to the UTC day it started in.
func (g *Gateway) recordUsage(r *http.Request, in *info, began time.Time) {
	if !isChat(r) || in.team == "" {
		return
	}
	c := usage.Counts{Requests: 1, CostMicros: in.snap.costMicros(in)}
	switch in.outcome {
	case "ok":
		c.OK = 1
	case "rate_limited", "budget_exceeded":
		c.Refused = 1
	case "upstream_error", "stream_error", "limiter_unavailable":
		c.Failed = 1
	}
	if in.usage != nil {
		c.PromptTokens, c.CompletionTokens = int64(in.usage.PromptTokens), int64(in.usage.CompletionTokens)
	}
	g.usage.Record(usage.Entry{Team: in.team, Key: in.keyID, At: began, Counts: c})
}

// usageRange reads the from and to query parameters, days written as 2026-12-01 in UTC. Without them a report covers
// the month so far.
func (g *Gateway) usageRange(r *http.Request, maxDays int) (from, to time.Time, err error) {
	now := g.now().UTC()
	to = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	from = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	q := r.URL.Query()
	for _, p := range []struct {
		name string
		into *time.Time
	}{{"from", &from}, {"to", &to}} {
		if v := q.Get(p.name); v != "" {
			t, perr := time.Parse(usage.DayFormat, v)
			if perr != nil {
				return from, to, fmt.Errorf("%s must be a day such as 2026-12-01 (UTC), not %q", p.name, v)
			}
			*p.into = t
		}
	}
	if to.Before(from) {
		return from, to, errors.New("to must not be before from")
	}
	if days := int(to.Sub(from).Hours()/24) + 1; days > maxDays {
		return from, to, fmt.Errorf("a report covers at most %d days, and this one asks for %d", maxDays, days)
	}
	return from, to, nil
}

// limitsFor finds the limits written in the configuration for a team and, when key is not empty, for one of its keys.
func (s *snapshot) limitsFor(teamName, key string) *config.Limits {
	for _, t := range s.cfg.Teams {
		if t.Name != teamName {
			continue
		}
		if key == "" {
			return t.Limits
		}
		for _, k := range t.Keys {
			if k.ID == key {
				return k.Limits
			}
		}
	}
	return nil
}

func usageFailed(w http.ResponseWriter, err error) {
	if errors.Is(err, usage.ErrRange) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	writeError(w, http.StatusServiceUnavailable, "usage_unavailable", "the usage totals could not be read right now")
}

// keyUsage is GET /v1/usage: what the calling key has used, and what its team has used in all, day by day. It never
// shows another key of the team. It is not counted in the usage it reports, and does not use up a limit.
func (g *Gateway) keyUsage(w http.ResponseWriter, r *http.Request) {
	in := infoOf(r)
	id, ok := in.snap.authenticate(r)
	if !ok {
		in.outcome = "unauthorized"
		w.Header().Set("WWW-Authenticate", `Bearer realm="llm-gateway"`)
		writeError(w, http.StatusUnauthorized, "invalid_api_key", "a valid API key is required: send it as 'Authorization: Bearer <key>'")
		return
	}
	in.team, in.keyID = id.team, id.keyID
	from, to, err := g.usageRange(r, maxKeyRangeDays)
	if err != nil {
		in.outcome = "bad_request"
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	rows, err := g.usage.Report(r.Context(), usage.Query{Teams: []string{id.team}, From: from, To: to})
	if err != nil {
		in.outcome = "usage_unavailable"
		usageFailed(w, err)
		return
	}

	type day struct {
		Date string       `json:"date"`
		Key  usage.Counts `json:"key"`
		Team usage.Counts `json:"team"`
	}
	var days []day
	var keyTotal, teamTotal usage.Counts
	for _, row := range rows {
		if len(days) == 0 || days[len(days)-1].Date != row.Day {
			days = append(days, day{Date: row.Day})
		}
		d := &days[len(days)-1]
		d.Team = d.Team.Add(row.Counts)
		teamTotal = teamTotal.Add(row.Counts)
		if row.Key == id.keyID {
			d.Key = d.Key.Add(row.Counts)
			keyTotal = keyTotal.Add(row.Counts)
		}
	}
	if days == nil {
		days = []day{}
	}
	// A struct, not a map, so that the fields come out in the order a person reads them.
	type limits struct {
		Key  *config.Limits `json:"key"`
		Team *config.Limits `json:"team"`
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, struct {
		Object     string       `json:"object"`
		Team       string       `json:"team"`
		Key        string       `json:"key"`
		From       string       `json:"from"`
		To         string       `json:"to"`
		Totals     usage.Counts `json:"totals"`
		TeamTotals usage.Counts `json:"team_totals"`
		Days       []day        `json:"days"`
		Limits     limits       `json:"limits"`
	}{"usage", id.team, id.keyID, from.Format(usage.DayFormat), to.Format(usage.DayFormat), keyTotal, teamTotal, days,
		limits{in.snap.limitsFor(id.team, id.keyID), in.snap.limitsFor(id.team, "")}})
}

// OperatorUsage is the report for the people who run the gateway: every team and every key, by day. It has no
// authentication of its own, because it is meant for a listener that clients cannot reach, like the metrics page. The
// parameters are from, to and team.
func (g *Gateway) OperatorUsage() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := g.snap.Load().cfg // one configuration for the whole report, even if a reload happens meanwhile
		from, to, err := g.usageRange(r, usage.Retention)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		var teams []string
		only := r.URL.Query().Get("team")
		for _, t := range cfg.Teams {
			if only == "" || t.Name == only {
				teams = append(teams, t.Name)
			}
		}
		if len(teams) == 0 {
			writeError(w, http.StatusNotFound, "team_not_found", fmt.Sprintf("there is no team %q", only))
			return
		}
		rows, err := g.usage.Report(r.Context(), usage.Query{Teams: teams, From: from, To: to})
		if err != nil {
			usageFailed(w, err)
			return
		}

		type keyTotals struct {
			Key        string       `json:"key"`
			Configured bool         `json:"configured"`
			Totals     usage.Counts `json:"totals"`
		}
		type teamTotals struct {
			Team   string       `json:"team"`
			Totals usage.Counts `json:"totals"`
			Keys   []keyTotals  `json:"keys"`
		}
		type dayRow struct {
			Date  string       `json:"date"`
			Team  string       `json:"team"`
			Key   string       `json:"key"`
			Usage usage.Counts `json:"usage"`
		}
		byTeam := map[string]map[string]usage.Counts{}
		days := []dayRow{}
		var total usage.Counts
		for _, row := range rows {
			if byTeam[row.Team] == nil {
				byTeam[row.Team] = map[string]usage.Counts{}
			}
			byTeam[row.Team][row.Key] = byTeam[row.Team][row.Key].Add(row.Counts)
			total = total.Add(row.Counts)
			days = append(days, dayRow{Date: row.Day, Team: row.Team, Key: row.Key, Usage: row.Counts})
		}
		out := []teamTotals{}
		for _, t := range cfg.Teams {
			if only != "" && t.Name != only {
				continue
			}
			tt := teamTotals{Team: t.Name, Keys: []keyTotals{}}
			configured := map[string]bool{}
			for _, k := range t.Keys {
				configured[k.ID] = true
				tt.Keys = append(tt.Keys, keyTotals{Key: k.ID, Configured: true, Totals: byTeam[t.Name][k.ID]})
			}
			// A key that was taken out of the configuration still has a history worth showing.
			var gone []string
			for k := range byTeam[t.Name] {
				if !configured[k] {
					gone = append(gone, k)
				}
			}
			sort.Strings(gone)
			for _, k := range gone {
				tt.Keys = append(tt.Keys, keyTotals{Key: k, Totals: byTeam[t.Name][k]})
			}
			for _, k := range tt.Keys {
				tt.Totals = tt.Totals.Add(k.Totals)
			}
			out = append(out, tt)
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, struct {
			Object string       `json:"object"`
			From   string       `json:"from"`
			To     string       `json:"to"`
			Totals usage.Counts `json:"totals"`
			Teams  []teamTotals `json:"teams"`
			Days   []dayRow     `json:"days"`
		}{"usage_report", from.Format(usage.DayFormat), to.Format(usage.DayFormat), total, out, days})
	})
}
