// Package query answers log queries: it scans this node's records, asks the other nodes for
// theirs, merges the parts and decides when a result would mislead.
//
// Studio drops the rows of an answer that has an error, so an answer has one only when its rows
// would mislead: a count over part of the records, an empty list for a stream nothing collects, or
// a project's own logs missing because the server that hosts it did not answer. Everything a query
// can see has first been through this package's view of a record (view.go): the project's own
// secrets are replaced and, for a caller who may not read them, statement text is removed, so that
// neither a search nor a count can probe what is hidden.
package query

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/logql"
	"github.com/supavise/supavise/internal/mesh/peerapi"
	"github.com/supavise/supavise/internal/secrets"
)

// The bounds of one query on one node. logql.DefaultLimits bounds what it holds and returns. A
// row list that reaches the first two ends with the newest rows and a Notice; a count or a chart
// answers with an error.
const (
	queryTimeout   = 20 * time.Second
	peerTimeout    = 15 * time.Second
	maxScanRecords = 1_000_000
	maxScanBytes   = 512 << 20
)

// The errors of a query that could not be answered whole. Each ends up before the caller's Hint.
const (
	msgBusy        = "log queries are busy on this server; try again."
	msgTooLong     = "the log query took too long; narrow the time range or filter."
	msgTooMuchScan = "too much to scan; narrow the time range or filter."
	msgReadFailed  = "the logs on this server could not be read."
	msgNoSecrets   = "the project's secrets could not be loaded to redact them, so no logs are shown."
	msgInternal    = "the log query failed."
)

// Node is another node of the cluster.
type Node struct {
	ID, Name, State   string
	Connected, Leader bool
}

// Peers reaches the other nodes.
type Peers interface {
	Nodes(ctx context.Context) ([]Node, error) // other nodes
	Query(ctx context.Context, node, ref string, in peerapi.LogsRequest) (*peerapi.LogsResult, error)
}

// Options configures an Engine.
type Options struct {
	Source logs.Source
	Avail  logs.Availability // nil: this node collects every stream
	Self   string
	Peers  Peers // nil: a server of its own
	// Secrets returns the project's secret values, for exact redaction. A query fails when it
	// does; without it every query that reads records does.
	Secrets   func(ctx context.Context, ref string) ([]string, error)
	Retention time.Duration
	Running   int // 0: clamp(NumCPU-1, 1, 4)
	Now       func() time.Time
	Log       *slog.Logger
}

// Engine answers log queries.
type Engine struct {
	o Options

	// own admits the queries of this node's callers, remote those of the leader: separate, so that
	// neither can keep the other waiting.
	own, remote *limiter

	timeout, peerTimeout time.Duration
	maxRecords           int
	maxBytes             int64
}

var _ logs.Querier = (*Engine)(nil)

// New returns an Engine.
func New(o Options) *Engine {
	if o.Running <= 0 {
		// A core stays for the edge.
		o.Running = min(max(runtime.NumCPU()-1, 1), 4)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Engine{
		o:   o,
		own: newLimiter(o.Running), remote: newLimiter(o.Running),
		timeout: queryTimeout, peerTimeout: peerTimeout,
		maxRecords: maxScanRecords, maxBytes: maxScanBytes,
	}
}

// failed is an answer without rows; the hint says where the logs can still be read.
func failed(msg, hint string) logs.QueryResult {
	if hint != "" {
		msg += " " + hint
	}
	return logs.QueryResult{Rows: []map[string]any{}, Error: msg}
}

// Query implements logs.Querier.
func (e *Engine) Query(ctx context.Context, q logs.QueryRequest) (res logs.QueryResult) {
	defer func() {
		if p := recover(); p != nil {
			e.o.Log.Error("logs: a query panicked", "ref", q.Ref, "panic", p, "stack", stack())
			res = failed(msgInternal, q.Hint)
		}
	}()
	if !secrets.ValidRef(q.Ref) {
		return failed("not a project ref.", q.Hint)
	}
	parsed, err := logql.Parse(q.SQL)
	if err != nil {
		return failed(err.Error(), q.Hint)
	}
	now := e.o.Now()
	from := e.openFrom(q.From, now)
	plan := parsed.Plan(now, from, q.To)
	if names := uncollectedOnly(plan.Streams); names != "" {
		return failed("Supavise does not collect "+names+".", q.Hint)
	}
	release, err := e.own.acquire(ctx, q.Ref, q.User)
	if err != nil {
		return failed(msgBusy, q.Hint)
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()

	exec := parsed.NewExec(ctx, now, logql.DefaultLimits())
	// The other nodes are asked while this one scans: one slow disk or link does not add to the other.
	fan := e.fanOut(ctx, q.Ref, q.Home, peerapi.LogsRequest{
		V: peerapi.LogsVersion, SQL: q.SQL, From: q.From, To: q.To, Now: now, Withhold: q.Withhold,
	})
	local, msg := e.scan(ctx, exec, plan, q.Ref, q.Withhold)
	if msg != "" {
		return failed(msg, q.Hint)
	}
	cut := truncation{}
	if local.stats.Truncated {
		cut.add(local.stats.Horizon, now)
	}
	peers := fan.wait()
	if msg := e.merge(exec, peers, &cut, now); msg != "" {
		return failed(msg, q.Hint)
	}
	if msg := e.misleading(q, plan, exec.Matched(), peers); msg != "" {
		return failed(msg, q.Hint)
	}
	if cut.hit {
		if plan.Aggregate || !exec.Since(cut.horizon) {
			return failed(msgTooMuchScan, q.Hint)
		}
	}
	rows, err := exec.Rows()
	if err != nil {
		return failed(e.execError(ctx, q.Ref, err), q.Hint)
	}
	if cut.hit && len(rows) == 0 {
		return failed(msgTooMuchScan, q.Hint)
	}
	res = logs.QueryResult{Rows: rows}
	if cut.hit {
		// The rows are the newest matches, and Studio can page on; a caller that sends one query
		// reads a short list as the whole answer unless it is told.
		res.Notice = "The search reached a limit of this server and covers " + cut.horizon.UTC().Format(time.RFC3339) +
			" and later only; older records were not searched. Narrow the time range or the filter to search them."
	}
	return res
}

// openFrom is the lower bound of a query that has none: nothing older is kept.
func (e *Engine) openFrom(from, now time.Time) time.Time {
	if from.IsZero() && e.o.Retention > 0 {
		return now.Add(-e.o.Retention)
	}
	return from
}

// uncollectedOnly lists the sources a query names when none of them is collected, and is "" for a
// query that may match something. A query whose sources contradict each other names none.
func uncollectedOnly(streams []logs.Stream) string {
	if len(streams) == 0 || slices.ContainsFunc(streams, logs.Collected) {
		return ""
	}
	names := make([]string, 0, min(len(streams), 8))
	for _, s := range streams[:cap(names)] {
		names = append(names, logs.Cut(string(s), 64))
	}
	return strings.Join(names, ", ")
}

// requested are the collected streams a query can match.
func requested(p logql.Plan) []logs.Stream {
	if p.Streams == nil {
		return logs.Streams()
	}
	return slices.DeleteFunc(slices.Clone(p.Streams), func(s logs.Stream) bool { return !logs.Collected(s) })
}

// scanned is what this node read for a query.
type scanned struct {
	stats   logs.ScanStats
	present []logs.Stream // of a query that lists streams
}

// scan runs the query over this node's records into exec. A non-empty message is why it could
// not.
func (e *Engine) scan(ctx context.Context, exec *logql.Exec, plan logql.Plan, ref string, withhold bool) (scanned, string) {
	var out scanned
	streams := requested(plan)
	if len(streams) == 0 {
		return out, "" // sources that contradict each other: a Scan of no stream reads all
	}
	if plan.ListStreams {
		// Only the names are asked: one empty record for each stream that has any.
		present, err := e.o.Source.Present(ctx, ref, plan.From, plan.To)
		if err != nil {
			return out, e.execError(ctx, ref, err)
		}
		out.present = present
		for _, s := range present {
			if err := exec.Visit(&logs.Record{Stream: s}); err != nil {
				return out, e.execError(ctx, ref, err)
			}
		}
		return out, ""
	}
	if e.o.Secrets == nil {
		e.o.Log.Error("logs: no way to load a project's secrets")
		return out, msgNoSecrets
	}
	values, err := e.o.Secrets(ctx, ref)
	if err != nil {
		e.o.Log.Warn("logs: loading the secrets of a project failed", "ref", ref, "err", err)
		return out, msgNoSecrets
	}
	if plan.Streams == nil {
		streams = nil
	}
	out.stats, err = e.o.Source.Scan(ctx, logs.Scan{
		Ref: ref, Streams: streams, From: plan.From, To: plan.To,
		MaxRecords: e.maxRecords, MaxBytes: e.maxBytes,
	}, newView(exec, values, withhold))
	if err != nil {
		return out, e.execError(ctx, ref, err)
	}
	return out, ""
}

// execError is the message for an error of a scan, a merge or the evaluation.
func (e *Engine) execError(ctx context.Context, ref string, err error) string {
	switch {
	case errors.Is(err, logql.ErrTooMuch):
		return err.Error() + "."
	case ctx.Err() != nil, errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return msgTooLong
	}
	e.o.Log.Warn("logs: reading the logs of a project failed", "ref", ref, "err", err)
	return msgReadFailed
}

// truncation records that a scan bound was hit somewhere: the merged rows are complete only at or
// after the latest horizon.
type truncation struct {
	hit     bool
	horizon time.Time
}

func (t *truncation) add(horizon, now time.Time) {
	if horizon.IsZero() {
		horizon = now // nothing says what was read, so nothing counts as read
	}
	if !t.hit || horizon.After(t.horizon) {
		t.horizon = horizon
	}
	t.hit = true
}

// onHome are the streams of the units that run where the project is homed. The gateway streams,
// the pooler's and Storage's are those of the node that answers: the leader serves the requests,
// and the followers park Storage.
func onHome(s logs.Stream) bool {
	return s == logs.Postgres || s == logs.Auth || s == logs.PostgREST
}

func (e *Engine) unavailable(s logs.Stream) string {
	if e.o.Avail == nil {
		return ""
	}
	return e.o.Avail.Unavailable(s)
}

// misleading says why the merged result would mislead, or "". matched counts the records that
// passed WHERE on every node, so that an ungrouped count and a list behave alike.
func (e *Engine) misleading(q logs.QueryRequest, plan logql.Plan, matched int64, peers *answers) string {
	// A lookup by id that found its row is complete whatever else is missing.
	if plan.ByID && matched > 0 {
		return ""
	}
	streams := requested(plan)
	if len(streams) == 0 {
		return ""
	}
	remoteHome := peers.home != nil
	homeOnly := !slices.ContainsFunc(streams, func(s logs.Stream) bool { return !onHome(s) })
	if remoteHome && peers.home.missing != "" && slices.ContainsFunc(streams, onHome) && (matched == 0 || homeOnly) {
		return fmt.Sprintf("the server that hosts this project (node %s) %s, so its %s cannot be shown.",
			peers.home.name(), peers.home.missing, names(streams, onHome))
	}
	var down []logs.Stream
	reasons := map[logs.Stream]string{}
	for _, s := range streams {
		var why string
		switch {
		case !remoteHome || !onHome(s):
			why = e.unavailable(s)
		case peers.home.missing == "":
			// The home's own words about its collector.
			if why = peers.home.unavailable[string(s)]; why != "" {
				why = logs.Cut(why, 200) + " (node " + peers.home.name() + ")"
			}
		}
		if why != "" {
			down = append(down, s)
			reasons[s] = why
		}
	}
	if len(down) == 0 || (len(down) < len(streams) && matched > 0) {
		return ""
	}
	why := reasons[down[0]]
	same := slices.DeleteFunc(slices.Clone(down), func(s logs.Stream) bool { return reasons[s] != why })
	return fmt.Sprintf("%s cannot be shown: %s.", names(same, nil), strings.TrimRight(why, ". "))
}

// names lists the streams of s that keep accepts.
func names(s []logs.Stream, keep func(logs.Stream) bool) string {
	var out []string
	for _, x := range s {
		if keep == nil || keep(x) {
			out = append(out, string(x))
		}
	}
	return strings.Join(out, ", ")
}

var functionID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// statsIntervals are the intervals of the invocation chart: how far back it reaches and the
// bucket it counts in.
var statsIntervals = map[string]struct {
	back   time.Duration
	bucket string
	width  time.Duration
}{
	"15min": {15 * time.Minute, "toStartOfMinute", time.Minute},
	"1hr":   {time.Hour, "toStartOfMinute", time.Minute},
	"3hr":   {3 * time.Hour, "toStartOfMinute", time.Minute},
	"1day":  {24 * time.Hour, "toStartOfHour", time.Hour},
}

// functionStatsSQL has one verb for the bucket function and one for the function's id.
const functionStatsSQL = `SELECT %s(timestamp) AS timestamp,
 count() AS requests_count,
 countIf(toInt32OrZero(log_attributes['response.status_code']) BETWEEN 200 AND 299) AS success_count,
 countIf(toInt32OrZero(log_attributes['response.status_code']) BETWEEN 300 AND 399) AS redirect_count,
 countIf(toInt32OrZero(log_attributes['response.status_code']) BETWEEN 400 AND 499) AS client_err_count,
 countIf(toInt32OrZero(log_attributes['response.status_code']) >= 500) AS server_err_count,
 avg(toInt32OrZero(log_attributes['execution_time_ms'])) AS avg_execution_time,
 max(toInt32OrZero(log_attributes['execution_time_ms'])) AS max_execution_time
 FROM logs
 WHERE source = 'function_edge_logs' AND log_attributes['function_id'] = '%s'
 GROUP BY timestamp
 ORDER BY timestamp`

// FunctionStats implements logs.Querier. It answers the invocation chart from the gateway rows of
// the function, so CPU, memory and console counts are not in it. Bounds of q win over the
// interval's.
func (e *Engine) FunctionStats(ctx context.Context, q logs.QueryRequest, id, interval string) logs.QueryResult {
	if !functionID.MatchString(id) {
		return failed("`function_id` must be a UUID.", q.Hint)
	}
	iv, ok := statsIntervals[interval]
	if !ok {
		return failed("`interval` must be 15min, 1hr, 3hr or 1day.", q.Hint)
	}
	if q.From.IsZero() {
		q.From = e.o.Now().Add(-iv.back).UTC().Truncate(iv.width)
	}
	q.SQL = fmt.Sprintf(functionStatsSQL, iv.bucket, id)
	return e.Query(ctx, q)
}

func stack() string {
	b := make([]byte, 4<<10)
	return string(b[:runtime.Stack(b, false)])
}
