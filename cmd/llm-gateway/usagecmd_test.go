package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sungwoonpk/llm-gateway/internal/mock"
)

// A report as the gateway sends it, trimmed to what the table reads: two teams, a key that was taken out of the
// configuration, two days and three models (one of them the requests that named none). Every part adds up to the same
// totals, except that the team lines carry only the figures that the table prints for them.
const sampleReport = `{
  "object": "usage_report", "from": "2026-12-01", "to": "2026-12-02",
  "totals": {"requests": 1330, "ok": 1200, "refused": 30, "failed": 20, "prompt_tokens": 1500000, "completion_tokens": 250000, "cost_usd": 12.5},
  "teams": [
    {"team": "search", "totals": {"requests": 1280, "ok": 1170, "refused": 20, "failed": 10, "prompt_tokens": 1450000, "completion_tokens": 240000, "cost_usd": 12}, "keys": [
      {"key": "web", "configured": true, "totals": {"requests": 1080, "ok": 980, "refused": 10, "failed": 10, "prompt_tokens": 1200000, "completion_tokens": 200000, "cost_usd": 10}},
      {"key": "old-batch", "configured": false, "totals": {"requests": 200, "ok": 190, "refused": 10, "failed": 0, "prompt_tokens": 250000, "completion_tokens": 40000, "cost_usd": 2}}
    ]},
    {"team": "ads", "totals": {"requests": 50, "ok": 30, "refused": 10, "failed": 10, "prompt_tokens": 50000, "completion_tokens": 10000, "cost_usd": 0.5}, "keys": [
      {"key": "b1", "configured": true, "totals": {"requests": 50, "ok": 30, "refused": 10, "failed": 10, "prompt_tokens": 50000, "completion_tokens": 10000, "cost_usd": 0.5}}
    ]}
  ],
  "days": [
    {"date": "2026-12-01", "team": "ads", "key": "b1", "usage": {"requests": 50, "ok": 30, "refused": 10, "failed": 10, "prompt_tokens": 50000, "completion_tokens": 10000, "cost_usd": 0.5}},
    {"date": "2026-12-01", "team": "search", "key": "old-batch", "usage": {"requests": 200, "ok": 190, "refused": 10, "failed": 0, "prompt_tokens": 250000, "completion_tokens": 40000, "cost_usd": 2}},
    {"date": "2026-12-01", "team": "search", "key": "web", "usage": {"requests": 680, "ok": 590, "refused": 5, "failed": 5, "prompt_tokens": 700000, "completion_tokens": 100000, "cost_usd": 6}},
    {"date": "2026-12-02", "team": "search", "key": "web", "usage": {"requests": 400, "ok": 390, "refused": 5, "failed": 5, "prompt_tokens": 500000, "completion_tokens": 100000, "cost_usd": 4}}
  ],
  "models": [
    {"team": "ads", "key": "b1", "model": "smart", "usage": {"requests": 50, "ok": 30, "refused": 10, "failed": 10, "prompt_tokens": 50000, "completion_tokens": 10000, "cost_usd": 0.5}},
    {"team": "search", "key": "old-batch", "model": "smart", "usage": {"requests": 200, "ok": 190, "refused": 10, "failed": 0, "prompt_tokens": 250000, "completion_tokens": 40000, "cost_usd": 2}},
    {"team": "search", "key": "web", "model": "fast", "usage": {"requests": 500, "ok": 500, "refused": 0, "failed": 0, "prompt_tokens": 500000, "completion_tokens": 80000, "cost_usd": 4}},
    {"team": "search", "key": "web", "model": "none", "usage": {"requests": 100, "ok": 0, "refused": 10, "failed": 10, "prompt_tokens": 0, "completion_tokens": 0, "cost_usd": 0}},
    {"team": "search", "key": "web", "model": "smart", "usage": {"requests": 480, "ok": 480, "refused": 0, "failed": 0, "prompt_tokens": 700000, "completion_tokens": 120000, "cost_usd": 6}}
  ]
}`

func render(t *testing.T, by, team string) string {
	t.Helper()
	var r operatorReport
	if err := json.Unmarshal([]byte(sampleReport), &r); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	renderUsage(&out, r, by, team)
	return out.String()
}

func TestTheTablesAreExactlyAsDocumented(t *testing.T) {
	const title = "Usage 2026-12-01 to 2026-12-02 (UTC days)\n\n"
	for by, want := range map[string]string{
		"key": `TEAM    KEY                  REQUESTS     OK  REFUSED  FAILED     PROMPT  COMPLETION        COST
search  web                     1,080    980       10      10  1,200,000     200,000  $10.000000
search  old-batch (removed)       200    190       10       0    250,000      40,000   $2.000000
ads     b1                         50     30       10      10     50,000      10,000   $0.500000
------  -------------------  --------  -----  -------  ------  ---------  ----------  ----------
        TOTAL                   1,330  1,200       30      20  1,500,000     250,000  $12.500000
`,
		"team": `TEAM    REQUESTS     OK  REFUSED  FAILED     PROMPT  COMPLETION        COST
search     1,280  1,170       20      10  1,450,000     240,000  $12.000000
ads           50     30       10      10     50,000      10,000   $0.500000
------  --------  -----  -------  ------  ---------  ----------  ----------
TOTAL      1,330  1,200       30      20  1,500,000     250,000  $12.500000
`,
		"model": `MODEL  REQUESTS     OK  REFUSED  FAILED     PROMPT  COMPLETION        COST
fast        500    500        0       0    500,000      80,000   $4.000000
none        100      0       10      10          0           0   $0.000000
smart       730    700       20      10  1,000,000     170,000   $8.500000
-----  --------  -----  -------  ------  ---------  ----------  ----------
TOTAL     1,330  1,200       30      20  1,500,000     250,000  $12.500000

none: requests that did not ask for a model the gateway has (a malformed request, an unknown model).
`,
		"day": `DAY         REQUESTS     OK  REFUSED  FAILED     PROMPT  COMPLETION        COST
2026-12-01       930    810       25      15  1,000,000     150,000   $8.500000
2026-12-02       400    390        5       5    500,000     100,000   $4.000000
----------  --------  -----  -------  ------  ---------  ----------  ----------
TOTAL          1,330  1,200       30      20  1,500,000     250,000  $12.500000
`,
	} {
		t.Run(by, func(t *testing.T) {
			if got := render(t, by, ""); got != title+want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, title+want)
			}
		})
	}
}

func TestTheModelTableExplainsNone(t *testing.T) {
	if got := render(t, "model", ""); !strings.Contains(got, "none: requests that did not ask for a model the gateway has") {
		t.Fatalf("%s", got)
	}
	if got := render(t, "key", ""); strings.Contains(got, "none:") {
		t.Fatalf("the note belongs to the model table only:\n%s", got)
	}
}

func TestANarrowedReportNamesTheTeam(t *testing.T) {
	if got := render(t, "key", "search"); !strings.Contains(got, "(UTC days), team search\n") {
		t.Fatalf("%s", got)
	}
}

func TestAnEmptyReportSaysSo(t *testing.T) {
	var out bytes.Buffer
	renderUsage(&out, operatorReport{From: "2026-12-01", To: "2026-12-02"}, "model", "")
	if !strings.Contains(out.String(), "Nothing was used in these days.") || strings.Contains(out.String(), "TOTAL") {
		t.Fatalf("%s", out.String())
	}
}

func TestThousands(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 7: "7", 999: "999", 1000: "1,000", 12345: "12,345", 1234567: "1,234,567", -1234: "-1,234", 100000: "100,000"} {
		if got := thousands(n); got != want {
			t.Fatalf("%d: got %q, want %q", n, got, want)
		}
	}
}

func runUsage(t *testing.T, args ...string) (code int, out, errOut string) {
	t.Helper()
	var o, e bytes.Buffer
	code = run(context.Background(), append([]string{"usage"}, args...), noEnv, &o, &e)
	return code, o.String(), e.String()
}

func TestTheUsageCommandReadsARunningGateway(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()
	path := writeConfigWith(t, up.URL, withObservability("127.0.0.1:0", ""))
	api, logs, stop := startServe(t, path, upKey)
	defer stop()
	metrics := waitFor(t, logs, metricsAddr)
	for range 3 {
		if code := chatOnce(t, api); code != 200 {
			t.Fatalf("status %d", code)
		}
	}

	code, out, errOut := runUsage(t, "-addr", metrics)
	if code != 0 || errOut != "" {
		t.Fatalf("%d %q", code, errOut)
	}
	for _, want := range []string{"TEAM", "KEY", "REQUESTS", "COST", "TOTAL"} {
		if !strings.Contains(out, want) {
			t.Fatalf("%q missing in:\n%s", want, out)
		}
	}
	var row string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "t ") {
			row = l
		}
	}
	if f := strings.Fields(row); len(f) < 4 || f[0] != "t" || f[1] != "k" || f[2] != "3" || f[3] != "3" {
		t.Fatalf("the row of team t, key k should say 3 requests and 3 ok: %q in\n%s", row, out)
	}

	// By model: the alias the test configuration defines, and what it was asked for.
	_, byModel, _ := runUsage(t, "-addr", "http://"+metrics+"/", "-by", "model")
	if !strings.Contains(byModel, "MODEL") || !strings.Contains(byModel, "smart") {
		t.Fatalf("%s", byModel)
	}

	// -json is the gateway's own answer, and -team and the range are passed on.
	code, raw, _ := runUsage(t, "-addr", metrics, "-json", "-team", "t")
	var r struct {
		Object string `json:"object"`
		Totals struct{ Requests int64 }
		Models []struct{ Model string }
	}
	if err := json.Unmarshal([]byte(raw), &r); err != nil || code != 0 || r.Object != "usage_report" || r.Totals.Requests != 3 || len(r.Models) == 0 {
		t.Fatalf("%d %v\n%s", code, err, raw)
	}
	code, _, errOut = runUsage(t, "-addr", metrics, "-team", "nobody")
	if code != 1 || !strings.Contains(errOut, "answered 404") || !strings.Contains(errOut, `there is no team "nobody"`) {
		t.Fatalf("a team that does not exist: %d %q", code, errOut)
	}
	code, _, errOut = runUsage(t, "-addr", metrics, "-from", "yesterday")
	if code != 1 || !strings.Contains(errOut, "answered 400") || !strings.Contains(errOut, "must be a day such as 2026-12-01") {
		t.Fatalf("a bad day: %d %q", code, errOut)
	}
}

func TestTheUsageCommandSaysWhatWentWrong(t *testing.T) {
	// Nothing listens there.
	dead := httptest.NewServer(http.NotFoundHandler())
	addr := dead.Listener.Addr().String()
	dead.Close()
	code, _, errOut := runUsage(t, "-addr", addr)
	if code != 1 || !strings.Contains(errOut, "could not reach") || !strings.Contains(errOut, "observability.metrics_listen") {
		t.Fatalf("%d %q", code, errOut)
	}

	// Something that is not a gateway's metrics listener.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("hello")) }))
	defer other.Close()
	code, _, errOut = runUsage(t, "-addr", other.URL)
	if code != 1 || !strings.Contains(errOut, "did not answer with a usage report") {
		t.Fatalf("%d %q", code, errOut)
	}
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", 500) }))
	defer failing.Close()
	if code, _, errOut = runUsage(t, "-addr", failing.URL); code != 1 || !strings.Contains(errOut, "answered 500: boom") {
		t.Fatalf("%d %q", code, errOut)
	}

	if code, _, errOut = runUsage(t, "-by", "colour"); code != 2 || !strings.Contains(errOut, "-by must be key, team, model or day") {
		t.Fatalf("%d %q", code, errOut)
	}
	if code, _, errOut = runUsage(t, "extra"); code != 2 || !strings.Contains(errOut, `unexpected argument "extra"`) {
		t.Fatalf("%d %q", code, errOut)
	}
	if code, _, _ = runUsage(t, "-nope"); code != 2 {
		t.Fatalf("an unknown flag: %d", code)
	}
}

func TestTheModelTableHasNoNoteWhenEveryRequestNamedAModel(t *testing.T) {
	var r operatorReport
	if err := json.Unmarshal([]byte(sampleReport), &r); err != nil {
		t.Fatal(err)
	}
	kept := r.Models[:0]
	for _, m := range r.Models {
		if m.Model != "none" {
			kept = append(kept, m)
		}
	}
	r.Models = kept
	var out bytes.Buffer
	renderUsage(&out, r, "model", "")
	if strings.Contains(out.String(), "none") || !strings.Contains(out.String(), "smart") {
		t.Fatalf("%s", out.String())
	}
}

// Without -addr the command looks where the documentation says the metrics listener is. The test only runs when
// nothing else is using that port.
func TestTheUsageCommandLooksAtThePortTheDocsUseWhenNotTold(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:9464")
	if err != nil {
		t.Skipf("port 9464 is in use: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(sampleReport)) })}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	code, out, errOut := runUsage(t)
	if code != 0 || !strings.Contains(out, "old-batch (removed)") {
		t.Fatalf("%d %q\n%s", code, errOut, out)
	}
}
