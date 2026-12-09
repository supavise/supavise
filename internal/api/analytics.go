package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	plat "github.com/supavise/supavise/internal/api/gen/platform"
	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/registry"
	"github.com/supavise/supavise/internal/reqstats"
)

// Analytics endpoints. On hosted Supabase they answer from Logflare and ClickHouse. Here the log
// queries and the function invocation chart are answered by Deps.Logs (internal/logs), which reads
// the records the node collects; no SQL reaches a database. The two usage endpoints that a request
// count can answer are answered from internal/reqstats.
//
// An endpoint that nothing here can answer (every log endpoint of a node that collects no logs, and
// the others that need data a node does not keep) says so in the body's "error" field instead of
// answering an empty "result", which Studio, the MCP server and the CLI read as "no log lines" and
// "no errors". A log query is answered the same way when it is refused: HTTP 200, a "result" array
// and the reason, which ends with where `supavise logs` reads the service logs.
//
// The "error" of a 200 answer is the spec's string-or-object union. Studio renders a string in the
// logs explorer, on the per-product log pages, in the API report and in the Auth overview
// (docs/reference/studio-platform-calls.md, "Logs and analytics").

func (s *Server) routesAnalytics(add func(string, handlerFunc)) {
	const p = "/platform/projects/{ref}/analytics/endpoints/"
	// Log queries in the ClickHouse dialect: the explorer, the per-product log pages and the MCP
	// server's get_logs and query_logs.
	for _, path := range []string{p + "logs.all.otel", p + "logs", "/v1/projects/{ref}/analytics/endpoints/logs"} {
		add("GET "+path, s.logQuery)
		add("POST "+path, s.logQuery)
	}
	// The invocation chart of one Edge Function.
	add("GET "+p+"functions.combined-stats", s.functionStats)
	add("GET /v1/projects/{ref}/analytics/endpoints/functions.combined-stats", s.functionStats)
	// logs.all takes BigQuery SQL (Reports sends it), which nothing here reads.
	add("GET "+p+"logs.all", s.logsUnavailable)
	add("POST "+p+"logs.all", s.logsUnavailable)
	// Endpoints whose rows Hosted derives from logs or metrics that a node does not keep (function
	// resource use, the last use of an API key, service health). auth.metrics is a refusal
	// (unsupported.go): Studio's Auth overview shows zero sign-ups for an empty answer.
	for _, name := range []string{
		"functions.req-stats", "functions.resource-usage",
		"api_keys.last_used.otel", "project.metrics", "project.metrics.otel", "service-health",
	} {
		add("GET "+p+name, s.logsUnavailable)
	}
	// Hosted removed logs.all from the Management API on 2026-09-23 (its spec lists only 410).
	add("GET /v1/projects/{ref}/analytics/endpoints/logs.all", func(http.ResponseWriter, *http.Request) error {
		return errf(http.StatusGone, "This endpoint has been removed")
	})

	for _, base := range []string{p, "/v1/projects/{ref}/analytics/endpoints/"} {
		add("GET "+base+"usage.api-counts", s.usageAPICounts)
		add("GET "+base+"usage.api-requests-count", s.usageAPIRequestsCount)
	}
	// The chart blocks of Reports that pick a daily metric (ChartBlock.tsx).
	add("GET /platform/projects/{ref}/daily-stats", s.dailyStats)
}

// dailyStatsAttributes are the daily metrics a node counts, with the service counts that make each: the requests
// the edge proxy served (internal/reqstats). The spec lists twenty attributes; egress, MAU, log-drain bytes and
// the rest need counters or logs that a node does not keep.
var dailyStatsAttributes = map[string][]reqstats.Service{
	"total_requests":          {reqstats.Rest, reqstats.GraphQL, reqstats.Auth, reqstats.Storage, reqstats.Realtime, reqstats.Functions},
	"total_rest_requests":     {reqstats.Rest},
	"total_auth_requests":     {reqstats.Auth},
	"total_storage_requests":  {reqstats.Storage},
	"total_realtime_requests": {reqstats.Realtime},
	"total_func_invocations":  {reqstats.Functions},
}

// dailyStats answers GET /platform/projects/{ref}/daily-stats for the attributes a node counts, one point
// for each UTC day of the range that the counter still holds (eight days, counted from the daemon's start). For
// any other attribute it says there is no data (hasNoData), which Studio draws as an empty chart and not as a
// row of zeros.
func (s *Server) dailyStats(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	q := r.URL.Query()
	attr := q.Get("attribute")
	if attr == "" {
		return errf(http.StatusBadRequest, "attribute is required")
	}
	parse := func(name string) (time.Time, error) {
		t, err := time.Parse(time.RFC3339Nano, q.Get(name))
		if err != nil {
			return time.Time{}, errf(http.StatusBadRequest, "%s must be an ISO 8601 timestamp", name)
		}
		return t.UTC(), nil
	}
	from, err := parse("startDate")
	if err != nil {
		return err
	}
	to, err := parse("endDate")
	if err != nil {
		return err
	}
	services, counted := dailyStatsAttributes[attr]
	if !counted || s.requests == nil || to.Before(from) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{}, "format": "", "total": 0, "yAxisLimit": 0, "hasNoData": true})
		return nil
	}
	rows := make([]any, 0, 8)
	var total, peak uint64
	for _, b := range s.requests.Series(p.Ref, from, to, reqstats.Day) {
		var n uint64
		for _, svc := range services {
			n += b.Counts.Of(svc)
		}
		total += n
		peak = max(peak, n)
		rows = append(rows, map[string]any{"period_start": ts(b.Start), attr: n})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": rows, "format": "", "total": total, "yAxisLimit": peak})
	return nil
}

// maxLogQueryBody bounds the body of a log query sent with POST.
const maxLogQueryBody = 256 << 10

// logParams are the parameters of a log query: the query string of a GET, the JSON body of a POST.
// An empty or absent bound leaves that end of the range open; Studio sends an empty end on its
// default ranges.
type logParams struct {
	SQL   string `json:"sql"`
	LQL   string `json:"lql"`
	Start string `json:"iso_timestamp_start"`
	End   string `json:"iso_timestamp_end"`
}

// logQuery answers a log query from Deps.Logs. Every answer to a caller of an existing project is a
// 200 with a "result" array; what cannot be answered is said in "error".
func (s *Server) logQuery(w http.ResponseWriter, r *http.Request) error {
	if s.logs == nil {
		return s.logsUnavailable(w, r)
	}
	q, err := s.logRequest(r)
	if err != nil {
		return err
	}
	refuse := func(msg string) error {
		writeLogResult(w, logs.QueryResult{Error: msg + " " + q.Hint})
		return nil
	}
	var in logParams
	if r.Method == http.MethodPost {
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxLogQueryBody))
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return refuse("The request body of a log query is limited to 256 KiB.")
		}
		if err != nil {
			return refuse("The request body could not be read.")
		}
		if len(bytes.TrimSpace(b)) > 0 && json.Unmarshal(b, &in) != nil {
			return refuse("The request body is not a JSON object with string values.")
		}
	} else {
		v := r.URL.Query()
		in = logParams{SQL: v.Get("sql"), LQL: v.Get("lql"), Start: v.Get("iso_timestamp_start"), End: v.Get("iso_timestamp_end")}
	}
	if in.LQL != "" {
		return refuse("Supavise does not support LQL; send the query as `sql`.")
	}
	if strings.TrimSpace(in.SQL) == "" {
		return refuse("The `sql` parameter is required.")
	}
	q.SQL = in.SQL
	for _, bound := range []struct {
		name, value string
		to          *time.Time
	}{{"iso_timestamp_start", in.Start, &q.From}, {"iso_timestamp_end", in.End, &q.To}} {
		if bound.value == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, bound.value)
		if err != nil {
			return refuse("`" + bound.name + "` must be an ISO 8601 timestamp.")
		}
		*bound.to = t.UTC()
	}
	res := s.logs.Query(r.Context(), q)
	// The notice is for callers of the v1 API (the MCP server's tools), who read a short list as
	// the whole answer. Studio pages by itself and reads only "result" and "error".
	if !strings.HasPrefix(r.URL.Path, "/v1/") {
		res.Notice = ""
	}
	writeLogResult(w, res)
	return nil
}

// functionStats answers the invocation chart of one Edge Function from its gateway records. The
// engine checks the values of function_id and interval.
func (s *Server) functionStats(w http.ResponseWriter, r *http.Request) error {
	if s.logs == nil {
		return s.logsUnavailable(w, r)
	}
	q, err := s.logRequest(r)
	if err != nil {
		return err
	}
	id, interval := r.URL.Query().Get("function_id"), r.URL.Query().Get("interval")
	if id == "" || interval == "" {
		writeLogResult(w, logs.QueryResult{Error: "The `function_id` and `interval` parameters are required. " + q.Hint})
		return nil
	}
	writeLogResult(w, s.logs.FunctionStats(r.Context(), q, id, interval))
	return nil
}

// logRequest is what a log query takes from the caller and the project, before its parameters. The
// ref is the one of the URL path that the route's permission check covered, never one of the query.
// A caller who may not read the project's service key and JWT secret does not get statement text.
func (s *Server) logRequest(r *http.Request) (logs.QueryRequest, error) {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return logs.QueryRequest{}, err
	}
	canRead, err := s.canReadSecrets(r, p)
	if err != nil {
		return logs.QueryRequest{}, err
	}
	q := logs.QueryRequest{Ref: p.Ref, Home: p.NodeID, Withhold: !canRead, Hint: s.logsHint(r.Context(), p)}
	if u := principalFrom(r.Context()); u != nil {
		q.User = u.UserID
	}
	return q, nil
}

// writeLogResult writes the answer of a log query; "result" is an array also when it has no rows.
func writeLogResult(w http.ResponseWriter, res logs.QueryResult) {
	if res.Rows == nil {
		res.Rows = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, res)
}

// logsHint says where a project's service logs can be read; it ends every refusal of a log query.
func (s *Server) logsHint(ctx context.Context, p *registry.Project) string {
	return s.logsHost(ctx, p) + ", `supavise logs " + p.Ref + "` reads the service logs."
}

// logsUnavailable is the answer of an endpoint that needs logs and has none to answer from: every
// log endpoint of a node that collects no logs, and the endpoints that logs here cannot answer. The
// text names the command that does read them.
func (s *Server) logsUnavailable(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	var msg string
	if s.logs == nil {
		msg = logsUnavailableMessage(p.Ref, s.logsHost(r.Context(), p))
	} else {
		msg = "Supavise does not collect this for the dashboard. " + s.logsHint(r.Context(), p)
	}
	writeLogResult(w, logs.QueryResult{Error: msg})
	return nil
}

func logsUnavailableMessage(ref, host string) string {
	return "Supavise does not collect logs for the dashboard, so there is nothing to query here. " +
		host + ", run `supavise logs " + ref + "` to read this project's service logs."
}

// logsHost says where `supavise logs` finds a project's journal: on the node that hosts the project,
// because a node's journal holds the units that run there. With one server that is "the server"; on
// a cluster the text names the project's node so that an operator does not run the command on the
// leader and read "no log lines" for a project that lives on a follower.
func (s *Server) logsHost(ctx context.Context, p *registry.Project) string {
	nodes, err := s.reg.ListNodes(ctx)
	if err != nil {
		return "On the server that hosts this project"
	}
	active := 0
	name := ""
	for _, n := range nodes {
		if n.State != registry.NodeLeft {
			active++
		}
		if n.ID == p.NodeID {
			name = n.Name
		}
	}
	switch {
	case active < 2:
		return "On the server"
	case name != "":
		return "On the server that hosts this project (node " + name + ")"
	}
	return "On the server that hosts this project"
}

// intervals are the values of the "interval" parameter of usage.api-counts (both specs) with the
// width of the buckets and how far back they reach. The dashboard asks for 1hr, 1day and 7day: a
// chart of the last hour by minute, of the last day by hour and of the last week by day.
var intervals = map[string]struct {
	back time.Duration
	step reqstats.Step
}{
	"15min": {15 * time.Minute, reqstats.Minute},
	"30min": {30 * time.Minute, reqstats.Minute},
	"1hr":   {time.Hour, reqstats.Minute},
	"3hr":   {3 * time.Hour, reqstats.Minute},
	"1day":  {24 * time.Hour, reqstats.Hour},
	"3day":  {3 * 24 * time.Hour, reqstats.Hour},
	"7day":  {7 * 24 * time.Hour, reqstats.Day},
}

// usageAPICounts answers the project home's request chart: one row per bucket of the interval,
// oldest first, with the requests the edge proxy served on this node to the project's REST, Auth,
// Storage and Realtime APIs. The rows cover every bucket, empty ones included, as the dashboard
// draws them. A bucket is whole, so the first one counts from the start of its minute, hour or UTC
// day. The counts start at zero when the daemon starts and cover this server's proxy only.
func (s *Server) usageAPICounts(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	if s.requests == nil {
		return s.requestsUnavailable(w)
	}
	iv, ok := intervals[r.URL.Query().Get("interval")]
	if !ok {
		iv = intervals["1day"]
	}
	now := s.now()
	series := s.requests.Series(p.Ref, now.Add(-iv.back), now, iv.step)
	rows := make([]map[string]any, 0, len(series))
	for _, b := range series {
		rows = append(rows, map[string]any{
			"timestamp":               b.Start.Format(time.RFC3339),
			"total_auth_requests":     b.Counts.Of(reqstats.Auth),
			"total_realtime_requests": b.Counts.Of(reqstats.Realtime),
			"total_rest_requests":     b.Counts.Of(reqstats.Rest),
			"total_storage_requests":  b.Counts.Of(reqstats.Storage),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": rows}) // the shape of v1.V1GetUsageApiCountResponseOutput
	return nil
}

// usageAPIRequestsCount answers the total number of requests to the project's API over the last
// 24 hours: the current UTC hour and the 23 before it, every service the proxy counts (REST,
// GraphQL, Auth, Storage, Realtime and Functions). Hosted does not document the window; Studio
// does not call this endpoint.
func (s *Server) usageAPIRequestsCount(w http.ResponseWriter, r *http.Request) error {
	p, err := s.loadProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		return err
	}
	if s.requests == nil {
		return s.requestsUnavailable(w)
	}
	now := s.now()
	var total uint64
	for _, b := range s.requests.Series(p.Ref, now.Add(-23*time.Hour), now, reqstats.Hour) {
		total += b.Counts.Total()
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": []map[string]any{{"count": total}}}) // v1.V1GetUsageApiRequestsCountResponseOutput
	return nil
}

// requestsUnavailable answers a usage endpoint on a server whose process has no request counter
// (a Management API run without the edge proxy).
func (s *Server) requestsUnavailable(w http.ResponseWriter) error {
	var out plat.AnalyticsResponseOutput
	var e plat.AnalyticsResponseOutput_Error
	if err := e.FromAnalyticsResponseOutputError0("This server does not count requests."); err != nil {
		return err
	}
	result := []interface{}{}
	out.Result, out.Error = &result, &e
	writeJSON(w, http.StatusOK, out)
	return nil
}
