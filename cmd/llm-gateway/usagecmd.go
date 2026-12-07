package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// usageCounts is one set of totals in the operator's report.
type usageCounts struct {
	Requests         int64   `json:"requests"`
	OK               int64   `json:"ok"`
	Refused          int64   `json:"refused"`
	Failed           int64   `json:"failed"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	CostUSD          float64 `json:"cost_usd"`
}

func (c *usageCounts) add(o usageCounts) {
	c.Requests += o.Requests
	c.OK += o.OK
	c.Refused += o.Refused
	c.Failed += o.Failed
	c.PromptTokens += o.PromptTokens
	c.CompletionTokens += o.CompletionTokens
	c.CostUSD += o.CostUSD
}

// operatorReport is the part of GET /usage on the metrics listener that the table reads.
type operatorReport struct {
	From   string      `json:"from"`
	To     string      `json:"to"`
	Totals usageCounts `json:"totals"`
	Teams  []struct {
		Team   string      `json:"team"`
		Totals usageCounts `json:"totals"`
		Keys   []struct {
			Key        string      `json:"key"`
			Configured bool        `json:"configured"`
			Totals     usageCounts `json:"totals"`
		} `json:"keys"`
	} `json:"teams"`
	Days []struct {
		Date  string      `json:"date"`
		Usage usageCounts `json:"usage"`
	} `json:"days"`
	Models []struct {
		Model string      `json:"model"`
		Usage usageCounts `json:"usage"`
	} `json:"models"`
}

// usageCmd asks a running gateway for the operator's usage report and prints it as a table: who used how much, or what
// each model or day cost. It talks to the metrics listener, which is where the report is.
func usageCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("usage", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", "127.0.0.1:9464", "the gateway's metrics listener (observability.metrics_listen), as host:port or a URL")
	by := fs.String("by", "key", "one row for each: key, team, model or day")
	team := fs.String("team", "", "only this team")
	from := fs.String("from", "", "first day, such as 2026-12-01, in UTC (default: the first of this month)")
	to := fs.String("to", "", "last day, in UTC (default: today)")
	asJSON := fs.Bool("json", false, "print the report as the gateway sent it, for jq")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "usage: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	switch *by {
	case "key", "team", "model", "day":
	default:
		fmt.Fprintf(stderr, "usage: -by must be key, team, model or day, not %q\n", *by)
		return 2
	}

	base := *addr
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	q := url.Values{}
	for k, v := range map[string]string{"team": *team, "from": *from, "to": *to} {
		if v != "" {
			q.Set(k, v)
		}
	}
	target := strings.TrimRight(base, "/") + "/usage"
	if len(q) > 0 {
		target += "?" + q.Encode()
	}

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		fmt.Fprintln(stderr, "usage:", err)
		return 2
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintf(stderr, "usage: could not reach %s: %v\nThe report is on the metrics listener: set observability.metrics_listen in the configuration and pass its address with -addr.\n", base, err)
		return 1
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		fmt.Fprintln(stderr, "usage: reading the report:", err)
		return 1
	}
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(stderr, "usage: %s answered %d: %s\n", base, resp.StatusCode, errorMessage(body))
		return 1
	}
	if *asJSON {
		_, _ = stdout.Write(body)
		return 0
	}
	var r operatorReport
	if err := json.Unmarshal(body, &r); err != nil {
		fmt.Fprintf(stderr, "usage: %s did not answer with a usage report (is it the metrics listener?): %v\n", base, err)
		return 1
	}
	renderUsage(stdout, r, *by, *team)
	return 0
}

// errorMessage reads the message of the gateway's error body, or falls back to what was sent.
func errorMessage(body []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error.Message != "" {
		return e.Error.Message
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

var usageHeader = []string{"REQUESTS", "OK", "REFUSED", "FAILED", "PROMPT", "COMPLETION", "COST"}

func countCells(c usageCounts) []string {
	return []string{
		thousands(c.Requests), thousands(c.OK), thousands(c.Refused), thousands(c.Failed),
		thousands(c.PromptTokens), thousands(c.CompletionTokens), "$" + strconv.FormatFloat(c.CostUSD, 'f', 6, 64),
	}
}

// renderUsage prints the report as one table, one row for each team, key, model or day, and a total under it.
func renderUsage(w io.Writer, r operatorReport, by, team string) {
	title := "Usage " + r.From + " to " + r.To + " (UTC days)"
	if team != "" {
		title += ", team " + team
	}
	fmt.Fprintln(w, title)
	fmt.Fprintln(w)

	var head []string
	var rows [][]string
	var total usageCounts
	addRow := func(label []string, c usageCounts) {
		rows = append(rows, append(label, countCells(c)...))
	}
	note := ""
	switch by {
	case "team":
		head = []string{"TEAM"}
		for _, t := range r.Teams {
			addRow([]string{t.Team}, t.Totals)
			total.add(t.Totals)
		}
	case "model":
		head = []string{"MODEL"}
		// The gateway sends a row for each team, key and model, so the rows of one model are added up here.
		sums := map[string]usageCounts{}
		var order []string
		for _, m := range r.Models {
			if _, seen := sums[m.Model]; !seen {
				order = append(order, m.Model)
			}
			c := sums[m.Model]
			c.add(m.Usage)
			sums[m.Model] = c
		}
		sort.Strings(order)
		for _, m := range order {
			addRow([]string{m}, sums[m])
			total.add(sums[m])
		}
		if _, has := sums["none"]; has {
			note = "none: requests that did not ask for a model the gateway has (a malformed request, an unknown model)."
		}
	case "day":
		head = []string{"DAY"}
		sums := map[string]usageCounts{}
		var order []string
		for _, d := range r.Days {
			if _, seen := sums[d.Date]; !seen {
				order = append(order, d.Date)
			}
			c := sums[d.Date]
			c.add(d.Usage)
			sums[d.Date] = c
		}
		for _, d := range order { // the days come oldest first
			addRow([]string{d}, sums[d])
			total.add(sums[d])
		}
	default:
		head = []string{"TEAM", "KEY"}
		for _, t := range r.Teams {
			for _, k := range t.Keys {
				name := k.Key
				if !k.Configured {
					name += " (removed)"
				}
				addRow([]string{t.Team, name}, k.Totals)
				total.add(k.Totals)
			}
		}
	}
	if len(rows) == 0 {
		fmt.Fprintln(w, "Nothing was used in these days.")
		return
	}
	label := make([]string, len(head)-1)
	addRow(append(label, "TOTAL"), total)
	printTable(w, append(head, usageHeader...), rows, len(head))
	if note != "" {
		fmt.Fprintln(w)
		fmt.Fprintln(w, note)
	}
}

// printTable writes a table whose first textCols columns are left-aligned and the rest right-aligned, with a rule above
// the last row, which is the total.
func printTable(w io.Writer, head []string, rows [][]string, textCols int) {
	widths := make([]int, len(head))
	for i, h := range head {
		widths[i] = utf8.RuneCountInString(h)
	}
	for _, row := range rows {
		for i, cell := range row {
			if n := utf8.RuneCountInString(cell); n > widths[i] {
				widths[i] = n
			}
		}
	}
	line := func(cells []string) {
		var b strings.Builder
		for i, cell := range cells {
			pad := strings.Repeat(" ", widths[i]-utf8.RuneCountInString(cell))
			if i > 0 {
				b.WriteString("  ")
			}
			if i < textCols {
				b.WriteString(cell + pad)
			} else {
				b.WriteString(pad + cell)
			}
		}
		fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
	}
	line(head)
	for i, row := range rows {
		if i == len(rows)-1 {
			rule := make([]string, len(widths))
			for j, n := range widths {
				rule[j] = strings.Repeat("-", n)
			}
			line(rule)
		}
		line(row)
	}
}

// thousands writes n with a comma between each group of three digits.
func thousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		s = "-" + s
	}
	return s
}
