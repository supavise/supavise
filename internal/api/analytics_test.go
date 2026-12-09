package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	plat "github.com/supavise/supavise/internal/api/gen/platform"
	v1 "github.com/supavise/supavise/internal/api/gen/v1"
	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/metrics"
	"github.com/supavise/supavise/internal/oauth"
	"github.com/supavise/supavise/internal/registry"
	"github.com/supavise/supavise/internal/reqstats"
)

// On a node that collects no logs, the endpoints that need logs answer a 200 with an empty result
// and a string error that names `supavise logs <ref>`: never a bare empty result, which reads as
// "no errors". The body satisfies the spec's string-or-object union for every one of them.
func TestLogEndpointsSayThereAreNoLogs(t *testing.T) {
	f := newFixture(t)
	const pp = "/platform/projects/" + testRef + "/analytics/endpoints/"
	cases := []struct{ method, path, key string }{
		{"GET", pp + "logs.all?sql=select+1", "GET /platform/projects/{ref}/analytics/endpoints/logs.all"},
		{"POST", pp + "logs.all", "POST /platform/projects/{ref}/analytics/endpoints/logs.all"},
		{"GET", pp + "logs.all.otel", "GET /platform/projects/{ref}/analytics/endpoints/logs.all.otel"},
		{"POST", pp + "logs.all.otel", "POST /platform/projects/{ref}/analytics/endpoints/logs.all.otel"},
		{"GET", pp + "logs", "GET /platform/projects/{ref}/analytics/endpoints/logs"},
		{"POST", pp + "logs", "POST /platform/projects/{ref}/analytics/endpoints/logs"},
		{"GET", pp + "functions.combined-stats", "GET /platform/projects/{ref}/analytics/endpoints/functions.combined-stats"},
		{"GET", pp + "functions.req-stats", "GET /platform/projects/{ref}/analytics/endpoints/functions.req-stats"},
		{"GET", pp + "functions.resource-usage", "GET /platform/projects/{ref}/analytics/endpoints/functions.resource-usage"},
		{"GET", pp + "api_keys.last_used.otel", "GET /platform/projects/{ref}/analytics/endpoints/api_keys.last_used.otel"},
		{"GET", pp + "project.metrics", "GET /platform/projects/{ref}/analytics/endpoints/project.metrics"},
		{"GET", pp + "project.metrics.otel", "GET /platform/projects/{ref}/analytics/endpoints/project.metrics.otel"},
		{"GET", pp + "service-health", "GET /platform/projects/{ref}/analytics/endpoints/service-health"},
		{"GET", "/v1/projects/" + testRef + "/analytics/endpoints/logs", "GET /v1/projects/{ref}/analytics/endpoints/logs"},
		{"POST", "/v1/projects/" + testRef + "/analytics/endpoints/logs", "POST /v1/projects/{ref}/analytics/endpoints/logs"},
		{"GET", "/v1/projects/" + testRef + "/analytics/endpoints/functions.combined-stats", "GET /v1/projects/{ref}/analytics/endpoints/functions.combined-stats"},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			rec := f.do(c.method, c.path, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			if rec.Header().Get("X-Supavise-Stub") != "" {
				t.Error("served by the stub")
			}
			validateAgainstSpec(t, c.key, rec.Body.Bytes())
			var out plat.AnalyticsResponseOutput
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if out.Result == nil || len(*out.Result) != 0 {
				t.Errorf("result = %v, want an empty array", out.Result)
			}
			if out.Error == nil {
				t.Fatalf("no error in %s", rec.Body)
			}
			msg, err := out.Error.AsAnalyticsResponseOutputError0()
			if err != nil || !strings.Contains(msg, "does not collect logs") || !strings.Contains(msg, "`supavise logs "+testRef+"`") {
				t.Errorf("error = %q (%v), want a string that says logs are not collected and names `supavise logs %s`", msg, err, testRef)
			}
			if !strings.Contains(rec.Body.String(), `"result":[]`) {
				t.Errorf("body %s has no empty result array", rec.Body)
			}
		})
	}
	if rec := f.do("GET", "/platform/projects/bbbbbbbbbbbbbbbbbbbb/analytics/endpoints/logs.all", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown project: %d, want 404", rec.Code)
	}
}

// Hosted removed the v1 logs.all endpoint; its spec answers 410.
func TestV1LogsAllIsGone(t *testing.T) {
	f := newFixture(t)
	rec := f.do("GET", "/v1/projects/"+testRef+"/analytics/endpoints/logs.all", nil)
	if rec.Code != http.StatusGone || !strings.Contains(rec.Body.String(), "removed") {
		t.Errorf("v1 logs.all: %d %s, want 410", rec.Code, rec.Body)
	}
}

// fakeLogs is a logs.Querier that records what the API asked of it and answers res.
type fakeLogs struct {
	mu      sync.Mutex
	res     logs.QueryResult
	queries []logs.QueryRequest
	stats   []string // "<function id> <interval>"
}

func (l *fakeLogs) Query(_ context.Context, q logs.QueryRequest) logs.QueryResult {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.queries = append(l.queries, q)
	return l.res
}

func (l *fakeLogs) FunctionStats(_ context.Context, q logs.QueryRequest, functionID, interval string) logs.QueryResult {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.queries = append(l.queries, q)
	l.stats = append(l.stats, functionID+" "+interval)
	return l.res
}

// take returns the requests since the last take.
func (l *fakeLogs) take() []logs.QueryRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	q := l.queries
	l.queries = nil
	return q
}

// logsFixture is a server whose Deps.Logs is a fake.
func logsFixture(t *testing.T) (*fixture, *fakeLogs) {
	t.Helper()
	f := newFixture(t)
	l := &fakeLogs{res: logs.QueryResult{Rows: []map[string]any{{"id": "a", "count": 2}}}}
	srv, err := NewServer(Deps{Registry: f.reg, Secrets: f.mgr.sec, Manager: f.mgr, Config: f.cfg, PGMetaURL: f.meta.URL, Logs: l})
	if err != nil {
		t.Fatal(err)
	}
	f.srv = srv
	f.ownerOn(srv)
	return f, l
}

// logAnswer is the body of a log endpoint's answer: a 200 that satisfies the spec, with a "result"
// array and the error string, if any.
func logAnswer(t *testing.T, rec *httptest.ResponseRecorder, key string) (rows []any, msg string) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status %d: %s", key, rec.Code, rec.Body)
	}
	if rec.Header().Get("X-Supavise-Stub") != "" {
		t.Errorf("%s: served by the stub", key)
	}
	validateAgainstSpec(t, key, rec.Body.Bytes())
	var out struct {
		Result []any  `json:"result"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s: %v: %s", key, err, rec.Body)
	}
	if out.Result == nil {
		t.Fatalf("%s: no result array in %s", key, rec.Body)
	}
	return out.Result, out.Error
}

const logsHintOneServer = "On the server, `supavise logs " + testRef + "` reads the service logs."

// logQueryRoutes are the routes that run a log query.
var logQueryRoutes = []string{
	"/platform/projects/{ref}/analytics/endpoints/logs.all.otel",
	"/platform/projects/{ref}/analytics/endpoints/logs",
	"/v1/projects/{ref}/analytics/endpoints/logs",
}

func TestLogQueriesReachTheEngine(t *testing.T) {
	f, l := logsFixture(t)
	const sql = "select id, count() as count from logs where source = 'edge_logs' and event_message like '%a+b&c%'"
	start := time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 8, 11, 42, 17, 123_000_000, time.UTC)
	p, err := f.reg.GetProject(t.Context(), testRef)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		start, end string
		from, to   time.Time
	}{
		{"both bounds", "2026-12-08T11:00:00.000Z", "2026-12-08T11:42:17.123Z", start, end},
		{"an offset", "2026-12-08T13:00:00+02:00", "", start, time.Time{}},
		{"empty end, as Studio's default ranges send it", "2026-12-08T11:00:00.000Z", "", start, time.Time{}},
		{"no bounds", "", "", time.Time{}, time.Time{}},
	}
	for _, path := range logQueryRoutes {
		real := strings.Replace(path, "{ref}", testRef, 1)
		for _, c := range cases {
			for _, method := range []string{"GET", "POST"} {
				name := method + " " + path + ", " + c.name
				params := map[string]string{"sql": sql, "iso_timestamp_start": c.start, "iso_timestamp_end": c.end}
				var rec *httptest.ResponseRecorder
				if method == "GET" {
					q := url.Values{}
					for k, v := range params {
						q.Set(k, v)
					}
					rec = f.do(method, real+"?"+q.Encode(), nil)
				} else {
					// Studio adds ?key= to its POSTs.
					rec = f.do(method, real+"?key=last-hour-stats", params)
				}
				rows, msg := logAnswer(t, rec, method+" "+path)
				if len(rows) != 1 || msg != "" || strings.Contains(rec.Body.String(), `"error"`) {
					t.Errorf("%s: %s, want the engine's row and no error", name, rec.Body)
				}
				got := l.take()
				if len(got) != 1 {
					t.Fatalf("%s: %d queries", name, len(got))
				}
				q := got[0]
				if q.Ref != testRef || q.Home != p.NodeID || q.User != f.userID || q.SQL != sql || q.Withhold {
					t.Errorf("%s: request %+v", name, q)
				}
				if !q.From.Equal(c.from) || !q.To.Equal(c.to) || q.From.IsZero() != c.from.IsZero() || q.To.IsZero() != c.to.IsZero() {
					t.Errorf("%s: from %v to %v, want %v to %v", name, q.From, q.To, c.from, c.to)
				}
				if q.Hint != logsHintOneServer {
					t.Errorf("%s: hint %q, want %q", name, q.Hint, logsHintOneServer)
				}
			}
		}
	}
}

// The engine's answer is passed on as it is: an error string with an empty result, and an empty
// result without an error. "result" is an array even when the engine returns no slice.
func TestLogQueryAnswersOfTheEngine(t *testing.T) {
	f, l := logsFixture(t)
	const path = "/v1/projects/" + testRef + "/analytics/endpoints/logs?sql=select+1"
	const key = "GET /v1/projects/{ref}/analytics/endpoints/logs"
	l.res = logs.QueryResult{Error: "function_logs is not collected. " + logsHintOneServer}
	rows, msg := logAnswer(t, f.do("GET", path, nil), key)
	if len(rows) != 0 || msg != l.res.Error {
		t.Errorf("rows %v error %q", rows, msg)
	}
	l.res = logs.QueryResult{Rows: []map[string]any{}}
	rec := f.do("GET", path, nil)
	if got := strings.TrimSpace(rec.Body.String()); got != `{"result":[]}` {
		t.Errorf("body %s, want an empty result and no error", got)
	}
}

// A notice of the engine reaches callers of the v1 API, and not Studio's platform endpoints.
func TestLogQueryNoticeIsForV1(t *testing.T) {
	f, l := logsFixture(t)
	l.res = logs.QueryResult{Rows: []map[string]any{{"id": "a"}}, Notice: "The search reached a limit of this server."}
	notice := func(path string) string {
		t.Helper()
		rec := f.do("GET", path+"?sql=select+1", nil)
		var out struct {
			Result []any  `json:"result"`
			Notice string `json:"notice"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Result) != 1 {
			t.Fatalf("%s: %v %s", path, err, rec.Body)
		}
		return out.Notice
	}
	if got := notice("/v1/projects/" + testRef + "/analytics/endpoints/logs"); got != l.res.Notice {
		t.Errorf("v1: %q", got)
	}
	for _, p := range []string{"logs", "logs.all.otel"} {
		if got := notice("/platform/projects/" + testRef + "/analytics/endpoints/" + p); got != "" {
			t.Errorf("%s: %q", p, got)
		}
	}
}

// What the API refuses itself never reaches the engine, answers 200 with an empty result and ends
// with where the logs can be read.
func TestLogQueryRefusals(t *testing.T) {
	f, l := logsFixture(t)
	huge := `{"sql":"` + strings.Repeat("a", maxLogQueryBody) + `"}`
	cases := []struct {
		name, method, query string
		body                any
		want                string
	}{
		{"no sql", "GET", "", nil, "`sql`"},
		{"blank sql", "GET", "?sql=+%20", nil, "`sql`"},
		{"no body", "POST", "", nil, "`sql`"},
		{"an empty object", "POST", "", "{}", "`sql`"},
		{"null", "POST", "", "null", "`sql`"},
		{"sql in the query string of a POST", "POST", "?sql=select+1", nil, "`sql`"},
		{"lql", "GET", "?lql=s:event_message", nil, "LQL"},
		{"lql beside sql", "POST", "", map[string]any{"sql": "select 1", "lql": "x"}, "LQL"},
		{"a bad start", "GET", "?sql=select+1&iso_timestamp_start=yesterday", nil, "`iso_timestamp_start`"},
		{"a bad end", "POST", "", map[string]any{"sql": "select 1", "iso_timestamp_end": "2026-12-08"}, "`iso_timestamp_end`"},
		{"not JSON", "POST", "", "{", "JSON"},
		{"a number for sql", "POST", "", `{"sql":1}`, "JSON"},
		{"an array", "POST", "", `[]`, "JSON"},
		{"a body over the limit", "POST", "", huge, "256 KiB"},
	}
	for _, path := range logQueryRoutes {
		real := strings.Replace(path, "{ref}", testRef, 1)
		for _, c := range cases {
			rows, msg := logAnswer(t, f.do(c.method, real+c.query, c.body), c.method+" "+path)
			if len(rows) != 0 || !strings.Contains(msg, c.want) || !strings.HasSuffix(msg, " "+logsHintOneServer) {
				t.Errorf("%s %s, %s: rows %v error %q, want %q and the hint", c.method, path, c.name, rows, msg, c.want)
			}
			if q := l.take(); len(q) != 0 {
				t.Errorf("%s %s, %s: reached the engine: %+v", c.method, path, c.name, q)
			}
		}
	}
}

func TestFunctionStats(t *testing.T) {
	f, l := logsFixture(t)
	const id = "11111111-2222-3333-4444-555555555555"
	for _, path := range []string{
		"/platform/projects/{ref}/analytics/endpoints/functions.combined-stats",
		"/v1/projects/{ref}/analytics/endpoints/functions.combined-stats",
	} {
		real := strings.Replace(path, "{ref}", testRef, 1)
		l.stats = nil
		rows, msg := logAnswer(t, f.do("GET", real+"?function_id="+id+"&interval=1hr", nil), "GET "+path)
		if len(rows) != 1 || msg != "" {
			t.Errorf("%s: rows %v error %q", path, rows, msg)
		}
		if q := l.take(); len(q) != 1 || q[0].Ref != testRef || q[0].User != f.userID || q[0].SQL != "" || q[0].Withhold || q[0].Hint != logsHintOneServer {
			t.Errorf("%s: request %+v", path, q)
		}
		if len(l.stats) != 1 || l.stats[0] != id+" 1hr" {
			t.Errorf("%s: stats %v", path, l.stats)
		}
		for _, query := range []string{"", "?interval=1hr", "?function_id=" + id} {
			rows, msg := logAnswer(t, f.do("GET", real+query, nil), "GET "+path)
			if len(rows) != 0 || !strings.HasSuffix(msg, " "+logsHintOneServer) || !strings.Contains(msg, "required") {
				t.Errorf("%s%s: rows %v error %q", path, query, rows, msg)
			}
			if q := l.take(); len(q) != 0 {
				t.Errorf("%s%s: reached the engine", path, query)
			}
		}
	}
}

// With logs on, the endpoints that logs cannot answer still refuse, and no longer say that no logs
// are collected.
func TestEndpointsThatLogsDoNotAnswer(t *testing.T) {
	f, l := logsFixture(t)
	const pp = "/platform/projects/{ref}/analytics/endpoints/"
	want := "Supavise does not collect this for the dashboard. " + logsHintOneServer
	for _, c := range []struct{ method, name string }{
		{"GET", "logs.all"}, {"POST", "logs.all"}, {"GET", "functions.req-stats"}, {"GET", "functions.resource-usage"},
		{"GET", "api_keys.last_used.otel"}, {"GET", "project.metrics"}, {"GET", "project.metrics.otel"}, {"GET", "service-health"},
	} {
		path := strings.Replace(pp+c.name, "{ref}", testRef, 1)
		rows, msg := logAnswer(t, f.do(c.method, path+"?sql=select+1", nil), c.method+" "+pp+c.name)
		if len(rows) != 0 || msg != want {
			t.Errorf("%s %s: rows %v error %q, want %q", c.method, c.name, rows, msg, want)
		}
	}
	if q := l.take(); len(q) != 0 {
		t.Errorf("reached the engine: %+v", q)
	}
}

// The hint names the project's node on a cluster, and the request names it as the project's home.
func TestLogsHintAndHomeOnACluster(t *testing.T) {
	f, l := logsFixture(t)
	n2 := f.addNode(t, "east", "eu-west-1", "east.example.com", registry.NodeActive)
	cl, err := f.reg.GetCluster(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.reg.SetProjectNode(t.Context(), testRef, n2, cl.Epoch); err != nil {
		t.Fatal(err)
	}
	logAnswer(t, f.do("GET", "/v1/projects/"+testRef+"/analytics/endpoints/logs?sql=select+1", nil), "GET /v1/projects/{ref}/analytics/endpoints/logs")
	q := l.take()
	want := "On the server that hosts this project (node east), `supavise logs " + testRef + "` reads the service logs."
	if len(q) != 1 || q[0].Home != n2 || q[0].Hint != want {
		t.Errorf("request %+v, want home %s and hint %q", q, n2, want)
	}
}

// Statement text is withheld from the Read-only role, which may not read the project's service key
// and JWT secret. The query names the project of the URL and no other, whatever it says itself; a
// caller without a role on that project, or without any, does not reach the engine.
func TestLogQueryRolesAndProjects(t *testing.T) {
	rf := newRolesFixture(t)
	l := &fakeLogs{}
	rf.srv.logs = l
	body := map[string]any{"sql": "select 1 from logs where project = '" + secondRef + "'", "ref": secondRef}
	for _, c := range []struct {
		role, ref string
		status    int
		withhold  bool
	}{
		{"owner", testRef, 200, false}, {"admin", testRef, 200, false}, {"dev", testRef, 200, false},
		{"ro", testRef, 200, true}, {"scoped", testRef, 200, false}, {"stranger", testRef, 403, false},
		{"owner", secondRef, 200, false}, {"ro", secondRef, 200, true}, {"scoped", secondRef, 403, false},
		{"owner", "cccccccccccccccccccc", 404, false}, {"owner", "system", 404, false},
	} {
		for _, req := range []struct {
			method, path string
			body         any
		}{
			{"POST", "/v1/projects/" + c.ref + "/analytics/endpoints/logs?ref=" + secondRef, body},
			{"GET", "/platform/projects/" + c.ref + "/analytics/endpoints/logs.all.otel?sql=select+1&ref=" + secondRef, nil},
			{"GET", "/v1/projects/" + c.ref + "/analytics/endpoints/functions.combined-stats?function_id=x&interval=1hr", nil},
		} {
			rec := rf.as(c.role, req.method, req.path, req.body)
			q := l.take()
			if rec.Code != c.status {
				t.Errorf("%s %s %s: %d %s, want %d", c.role, req.method, req.path, rec.Code, rec.Body, c.status)
				continue
			}
			if c.status != 200 {
				if len(q) != 0 {
					t.Errorf("%s %s %s: reached the engine: %+v", c.role, req.method, req.path, q)
				}
				continue
			}
			if len(q) != 1 || q[0].Ref != c.ref || q[0].User != rf.ids[c.role] || q[0].Withhold != c.withhold {
				t.Errorf("%s %s %s: request %+v, want ref %s, user %s, withhold %v", c.role, req.method, req.path, q, c.ref, rf.ids[c.role], c.withhold)
			}
		}
	}
}

// The MCP server and the CLI call the Management API with OAuth and personal access tokens. Their
// owner's role decides whether statement text is withheld; an OAuth token needs analytics:read and
// stays inside the organization it was issued for.
func TestLogQueryTokens(t *testing.T) {
	x := newOAuthAuthzFixture(t)
	l := &fakeLogs{}
	x.srv.logs = l
	const base = "/v1/projects/"
	routes := []struct {
		method, path string
		body         any
	}{
		{"GET", "/analytics/endpoints/logs?sql=select+1", nil},
		{"POST", "/analytics/endpoints/logs", map[string]any{"sql": "select 1"}},
		{"GET", "/analytics/endpoints/functions.combined-stats?function_id=x&interval=1hr", nil},
	}
	for _, r := range routes {
		for _, role := range []string{"owner", "ro"} {
			for kind, tok := range map[string]string{"PAT": x.pat(role), "OAuth": x.token(role, oauth.ScopeAnalyticsRead)} {
				rec := x.req(tok, r.method, base+testRef+r.path, r.body)
				q := l.take()
				// The v1 spec gives the function chart no scope, so no OAuth token may call it.
				if kind == "OAuth" && strings.Contains(r.path, "combined-stats") {
					if rec.Code != http.StatusForbidden || len(q) != 0 {
						t.Errorf("OAuth token of %s, %s: %d %s, want 403", role, r.path, rec.Code, rec.Body)
					}
					continue
				}
				if rec.Code != http.StatusOK || len(q) != 1 || q[0].Ref != testRef || q[0].User != x.ids[role] || q[0].Withhold != (role == "ro") {
					t.Errorf("%s token of %s, %s %s: %d %s, request %+v", kind, role, r.method, r.path, rec.Code, rec.Body, q)
				}
			}
		}
		for name, c := range map[string]struct{ token, ref string }{
			"without analytics:read":  {x.token("owner", oauth.ScopeProjectsRead, oauth.ScopeSecretsRead), testRef},
			"of another organization": {x.token("owner", oauth.ScopeAnalyticsRead), authzOtherRef},
			"PAT without a role":      {x.pat("stranger"), testRef},
		} {
			rec := x.req(c.token, r.method, base+c.ref+r.path, r.body)
			if q := l.take(); rec.Code != http.StatusForbidden || len(q) != 0 {
				t.Errorf("token %s, %s %s: %d %s, request %+v, want 403", name, r.method, r.path, rec.Code, rec.Body, q)
			}
		}
	}
}

// usageFixture is a server whose clock stands at a fixed time and that has a request counter.
func usageFixture(t *testing.T, now time.Time) (*fixture, *reqstats.Counter) {
	f := newFixture(t)
	stats := reqstats.New()
	srv, err := NewServer(Deps{Registry: f.reg, Secrets: f.mgr.sec, Manager: f.mgr, Config: f.cfg, PGMetaURL: f.meta.URL,
		Requests: stats, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	f.srv = srv
	f.ownerOn(srv)
	return f, stats
}

func TestUsageAPICounts(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 30, 20, 0, time.UTC)
	f, stats := usageFixture(t, now)
	stats.Add(testRef, reqstats.Rest, now)
	stats.Add(testRef, reqstats.Rest, now.Add(-time.Second))
	stats.Add(testRef, reqstats.GraphQL, now) // not in the chart: hosted's rest counter matches /rest only
	stats.Add(testRef, reqstats.Auth, now.Add(-10*time.Minute))
	stats.Add(testRef, reqstats.Storage, now.Add(-3*time.Hour))
	stats.Add(testRef, reqstats.Realtime, now.Add(-2*24*time.Hour))
	stats.Add(testRef, reqstats.Rest, now.Add(-6*24*time.Hour))
	stats.Add("bbbbbbbbbbbbbbbbbbbb", reqstats.Rest, now) // another project

	get := func(path, key, interval string) []v1.V1GetUsageApiCountResponseOutput {
		t.Helper()
		rec := f.do("GET", path+"?interval="+interval, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", interval, rec.Code, rec.Body)
		}
		validateAgainstSpec(t, key, rec.Body.Bytes())
		var out v1.V1GetUsageApiCountResponseOutput
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.Error != nil || out.Result == nil {
			t.Fatalf("%s: error %v result %v", interval, out.Error, out.Result)
		}
		return []v1.V1GetUsageApiCountResponseOutput{out}
	}
	type sums struct{ rows, rest, auth, storage, realtime int }
	sum := func(o v1.V1GetUsageApiCountResponseOutput) (s sums) {
		for _, r := range *o.Result {
			s.rows++
			s.rest += int(r.TotalRestRequests)
			s.auth += int(r.TotalAuthRequests)
			s.storage += int(r.TotalStorageRequests)
			s.realtime += int(r.TotalRealtimeRequests)
		}
		return s
	}
	for _, base := range []string{"/platform/projects/" + testRef + "/analytics/endpoints/usage.api-counts", "/v1/projects/" + testRef + "/analytics/endpoints/usage.api-counts"} {
		key := "GET " + strings.Replace(base, testRef, "{ref}", 1)
		// 1hr: 61 minute buckets (12:30 back to 11:30), the minute of "now" last.
		o := get(base, key, "1hr")[0]
		rows := *o.Result
		if got := sum(o); got != (sums{rows: 61, rest: 2, auth: 1}) {
			t.Errorf("%s 1hr = %+v, want 61 rows, rest 2, auth 1", base, got)
		}
		if !sameInstant(rows[0].Timestamp, time.Date(2026, 10, 10, 11, 30, 0, 0, time.UTC)) || !sameInstant(rows[60].Timestamp, time.Date(2026, 10, 10, 12, 30, 0, 0, time.UTC)) {
			t.Errorf("1hr runs from %v to %v, want 11:30 to 12:30", rows[0].Timestamp, rows[60].Timestamp)
		}
		if rows[60].TotalRestRequests != 2 || rows[50].TotalAuthRequests != 1 {
			t.Errorf("1hr: last minute rest = %v, ten minutes back auth = %v, want 2 and 1", rows[60].TotalRestRequests, rows[50].TotalAuthRequests)
		}
		// 1day: hour buckets, 25 of them; the storage request three hours ago is in.
		if got := sum(get(base, key, "1day")[0]); got != (sums{rows: 25, rest: 2, auth: 1, storage: 1}) {
			t.Errorf("%s 1day = %+v", base, got)
		}
		// 7day: UTC day buckets, 8 of them; the realtime request two days back and the rest six days back are in.
		if got := sum(get(base, key, "7day")[0]); got != (sums{rows: 8, rest: 3, auth: 1, storage: 1, realtime: 1}) {
			t.Errorf("%s 7day = %+v", base, got)
		}
		// No interval, or one the spec does not list: the day chart.
		if rec := f.do("GET", base, nil); rec.Code != 200 || strings.Count(rec.Body.String(), `"timestamp"`) != 25 {
			t.Errorf("%s without interval: %d, %d rows", base, rec.Code, strings.Count(rec.Body.String(), `"timestamp"`))
		}
	}
	if rec := f.do("GET", "/platform/projects/bbbbbbbbbbbbbbbbbbbb/analytics/endpoints/usage.api-counts?interval=1hr", nil); rec.Code != 404 {
		t.Errorf("unknown project: %d, want 404", rec.Code)
	}
}

func TestUsageAPIRequestsCount(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 30, 20, 0, time.UTC)
	f, stats := usageFixture(t, now)
	stats.Add(testRef, reqstats.Rest, now)
	stats.Add(testRef, reqstats.Functions, now.Add(-5*time.Hour))
	stats.Add(testRef, reqstats.GraphQL, now.Add(-23*time.Hour))           // 13:00 yesterday: inside the 24 hourly buckets
	stats.Add(testRef, reqstats.Storage, now.Add(-24*time.Hour-time.Hour)) // outside
	for _, path := range []string{
		"/platform/projects/" + testRef + "/analytics/endpoints/usage.api-requests-count",
		"/v1/projects/" + testRef + "/analytics/endpoints/usage.api-requests-count",
	} {
		rec := f.do("GET", path, nil)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		validateAgainstSpec(t, "GET /v1/projects/{ref}/analytics/endpoints/usage.api-requests-count", rec.Body.Bytes())
		var out v1.V1GetUsageApiRequestsCountResponseOutput
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.Result == nil || len(*out.Result) != 1 || (*out.Result)[0].Count != 3 {
			t.Errorf("%s = %s, want a count of 3", path, rec.Body)
		}
	}
}

// A server without a request counter says so instead of charting zeros.
func TestUsageEndpointsWithoutACounter(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"usage.api-counts", "usage.api-requests-count"} {
		rec := f.do("GET", "/platform/projects/"+testRef+"/analytics/endpoints/"+name, nil)
		var out plat.AnalyticsResponseOutput
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Error == nil || out.Result == nil || len(*out.Result) != 0 {
			t.Errorf("%s: %d %s, want an empty result and an error", name, rec.Code, rec.Body)
		}
	}
}

// The log message says where `supavise logs` reads the journal. With one server that is "the
// server"; once a second node exists it names the node that hosts the project, so an operator who
// is on the leader does not conclude that a follower's project writes no logs.
func TestLogsMessageNamesTheProjectsNodeOnACluster(t *testing.T) {
	f := newFixture(t)
	errorOf := func(path string) string {
		t.Helper()
		rec := f.do("GET", path, nil)
		var out plat.AnalyticsResponseOutput
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Error == nil {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		msg, err := out.Error.AsAnalyticsResponseOutputError0()
		if err != nil {
			t.Fatalf("%s: error is not a string: %s", path, rec.Body)
		}
		return msg
	}
	const logs = "/platform/projects/" + testRef + "/analytics/endpoints/logs.all"
	if m := errorOf(logs); !strings.Contains(m, "On the server, run `supavise logs "+testRef+"`") || strings.Contains(m, "node ") {
		t.Errorf("one server: %q, want %q and no node", m, "On the server, run `supavise logs "+testRef+"`")
	}

	n2 := f.addNode(t, "east", "eu-west-1", "east.example.com", registry.NodeActive)
	cl, err := f.reg.GetCluster(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.reg.SetProjectNode(t.Context(), testRef, n2, cl.Epoch); err != nil {
		t.Fatal(err)
	}
	if m := errorOf(logs); !strings.Contains(m, "On the server that hosts this project (node east), run `supavise logs "+testRef+"`") {
		t.Errorf("two servers: %q, want the project's node named", m)
	}
	rec := f.do("GET", "/platform/projects/"+testRef+"/analytics/endpoints/auth.metrics", nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "On the server that hosts this project (node east), run `supavise logs "+testRef+" --service auth`") {
		t.Errorf("auth.metrics on a cluster: %d %s, want the node named", rec.Code, rec.Body)
	}
}

// forgetting is a MetricsSource that records the refs it was told to forget.
type forgetting struct{ refs []string }

func (*forgetting) Query(string, []string, time.Time, time.Time, time.Duration) (metrics.Result, error) {
	return metrics.Result{}, nil
}
func (*forgetting) Warnings(string) (metrics.Warnings, bool) { return metrics.Warnings{}, false }
func (f *forgetting) Forget(ref string)                      { f.refs = append(f.refs, ref) }

// Deleting a project through the API drops its request counts and its utilization history at once, so
// that a ref used again (the CLI's --ref) starts with nothing of the deleted project's.
func TestDeletingAProjectDropsItsUsage(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 30, 20, 0, time.UTC)
	f := newFixture(t)
	stats, mx := reqstats.New(), &forgetting{}
	srv, err := NewServer(Deps{Registry: f.reg, Secrets: f.mgr.sec, Manager: f.mgr, Config: f.cfg, PGMetaURL: f.meta.URL,
		Requests: stats, Metrics: mx, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	f.srv = srv
	f.ownerOn(srv)
	stats.Add(testRef, reqstats.Rest, now)
	stats.Add("bbbbbbbbbbbbbbbbbbbb", reqstats.Rest, now)

	if rec := f.do("DELETE", "/v1/projects/"+testRef, nil); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if stats.Len() != 1 {
		t.Errorf("%d projects still have request counts, want only the other one", stats.Len())
	}
	if len(mx.refs) != 1 || mx.refs[0] != testRef {
		t.Errorf("the collector was told to forget %v", mx.refs)
	}
}

// Reports' chart blocks pick daily metrics. The ones a node counts (requests by service) answer one point for
// each UTC day; the others say there is no data, which Studio draws as an empty chart and not as zeros.
func TestDailyStats(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 30, 20, 0, time.UTC)
	f, stats := usageFixture(t, now)
	stats.Add(testRef, reqstats.Rest, now)
	stats.Add(testRef, reqstats.Rest, now.Add(-time.Hour))
	stats.Add(testRef, reqstats.Rest, now.Add(-26*time.Hour)) // yesterday
	stats.Add(testRef, reqstats.Auth, now)
	stats.Add(testRef, reqstats.Functions, now)
	stats.Add("bbbbbbbbbbbbbbbbbbbb", reqstats.Rest, now) // another project
	get := func(attr string) map[string]any {
		t.Helper()
		path := "/platform/projects/" + testRef + "/daily-stats?attribute=" + attr +
			"&startDate=" + now.Add(-2*24*time.Hour).Format(time.RFC3339) + "&endDate=" + now.Format(time.RFC3339)
		rec := f.do("GET", path, nil)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", attr, rec.Code, rec.Body)
		}
		if rec.Header().Get("X-Supavise-Stub") != "" {
			t.Error("served by the stub")
		}
		return bodyMap(t, rec)
	}
	rest := get("total_rest_requests")
	points := rest["data"].([]any)
	if len(points) != 3 || rest["total"] != float64(3) || rest["yAxisLimit"] != float64(2) || rest["hasNoData"] != nil {
		t.Fatalf("rest requests: %v", rest)
	}
	last := points[2].(map[string]any)
	if last["period_start"] != "2026-10-10T00:00:00.000Z" || last["total_rest_requests"] != float64(2) {
		t.Errorf("today's point: %v", last)
	}
	if first := points[1].(map[string]any); first["total_rest_requests"] != float64(1) {
		t.Errorf("yesterday's point: %v", first)
	}
	if all := get("total_requests"); all["total"] != float64(5) {
		t.Errorf("total_requests: %v", all["total"])
	}
	if fn := get("total_func_invocations"); fn["total"] != float64(1) {
		t.Errorf("total_func_invocations: %v", fn["total"])
	}
	// A metric the node does not keep.
	none := get("total_egress")
	if none["hasNoData"] != true || len(none["data"].([]any)) != 0 {
		t.Errorf("total_egress: %v", none)
	}
	// Bad input.
	for _, q := range []string{"", "attribute=total_requests&startDate=yesterday&endDate=" + now.Format(time.RFC3339)} {
		if rec := f.do("GET", "/platform/projects/"+testRef+"/daily-stats?"+q, nil); rec.Code != 400 {
			t.Errorf("query %q: %d", q, rec.Code)
		}
	}
	if rec := f.do("GET", "/platform/projects/bbbbbbbbbbbbbbbbbbbb/daily-stats?attribute=total_requests&startDate="+now.Add(-time.Hour).Format(time.RFC3339)+"&endDate="+now.Format(time.RFC3339), nil); rec.Code != 404 {
		t.Errorf("an unknown project: %d", rec.Code)
	}
	// A server without a counter has no data.
	f.srv.requests = nil
	if got := get("total_requests"); got["hasNoData"] != true {
		t.Errorf("without a counter: %v", got)
	}
}

// sameInstant reports whether the RFC 3339 string s names the instant want;
// the refreshed spec types the usage timestamps as strings.
func sameInstant(s string, want time.Time) bool {
	t, err := time.Parse(time.RFC3339Nano, s)
	return err == nil && t.Equal(want)
}
