// Package edge turns the requests the proxy served (logs.Request) into log records: one edge_logs
// row for every request, and a function_edge_logs or realtime_logs row beside it for a call of an
// Edge Function or of Realtime.
//
// RecordRequest runs on the request's goroutine and only puts the request in a bounded queue; one
// worker (Run) redacts, verifies, looks up and writes. Anyone who knows a project's URL can make
// requests, so each project has its own rate and its own share of the queue, and nothing a client
// chooses adds an entry to a cache that is not bounded.
package edge

import (
	"context"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/redact"
	"github.com/supavise/supavise/internal/secrets"
)

// Function is a deployed Edge Function.
type Function struct {
	ID, Slug string
	Version  int
}

// Options configures a Recorder.
type Options struct {
	// Sink takes the records. It is required.
	Sink logs.Sink
	// Functions lists the deployed functions of a project. Nil writes no function_edge_logs.
	Functions func(ctx context.Context, ref string) ([]Function, error)
	// Keys returns a project's credentials, to verify bearer tokens. Nil records no token claims.
	Keys func(ctx context.Context, ref string) (*secrets.ProjectKeys, error)

	// Queue and QueueBytes bound the requests waiting for the worker; zero means 8192 and 16 MiB.
	// One project holds at most a quarter of either.
	Queue, QueueBytes int

	Now func() time.Time
	Log *slog.Logger
}

const (
	defaultQueue      = 8192
	defaultQueueBytes = 16 << 20
	// requestOverhead is what a queued request costs besides the bytes of its strings.
	requestOverhead = 384

	// Each project may record ratePerSecond requests a second, and burst of them at once.
	ratePerSecond = 200
	burst         = 1000

	// noticeEvery is how often at most a project is told how many records were dropped, and
	// noticeTick how often the worker looks.
	noticeEvery = time.Minute
	noticeTick  = 5 * time.Second

	// lookupTimeout bounds one read of a project's functions or keys, and drainTimeout the writing
	// of what is still queued when Run ends.
	lookupTimeout = 2 * time.Second
	drainTimeout  = 2 * time.Second
)

// The caps of the recorded fields, applied after redaction: the smaller ones for a refused request,
// which costs its sender nothing.
type caps struct{ path, search, userAgent, referer int }

var (
	servedCaps  = caps{path: 1 << 10, search: 2 << 10, userAgent: 512, referer: 512}
	refusedCaps = caps{path: 256, search: 256, userAgent: 128, referer: 128}
)

const functionsPrefix = "/functions/v1/"

// Recorder takes requests from the proxy and writes records.
type Recorder struct {
	o Options

	mu    sync.Mutex
	queue []logs.Request
	bytes int
	refs  map[string]*refState
	wake  chan struct{}

	// The caches belong to the worker.
	functions   map[string]*functionList
	keys        map[string]keysEntry
	claims      *claimsCache
	pausedUntil time.Time // no lookups before this (slowPause)
}

// refState is one project's rate, share of the queue and drops.
type refState struct {
	tokens   float64
	filled   time.Time // when tokens was last brought up to date
	queued   int
	bytes    int
	dropped  int64
	reported time.Time // when drops were last written
}

var _ logs.RequestRecorder = (*Recorder)(nil)

// New returns a Recorder.
func New(o Options) *Recorder {
	if o.Queue <= 0 {
		o.Queue = defaultQueue
	}
	if o.QueueBytes <= 0 {
		o.QueueBytes = defaultQueueBytes
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Recorder{
		o:         o,
		refs:      map[string]*refState{},
		wake:      make(chan struct{}, 1),
		functions: map[string]*functionList{},
		keys:      map[string]keysEntry{},
		claims:    newClaimsCache(claimsCacheSize),
	}
}

func size(r *logs.Request) int {
	return requestOverhead + len(r.Ref) + len(r.Database) + len(r.RequestID) + len(r.Method) + len(r.Host) +
		len(r.Path) + len(r.RawQuery) + len(r.ClientIP) + len(r.UserAgent) + len(r.Referer) + len(r.Service) +
		len(r.KeyKind) + len(r.Role) + len(r.KeyID) + len(r.ErrorCode) + len(r.Bearer)
}

// RecordRequest implements logs.RequestRecorder. A request over the project's rate, or one the queue
// has no room for, is counted and left out.
func (r *Recorder) RecordRequest(req logs.Request) {
	n := size(&req)
	now := r.o.Now()

	r.mu.Lock()
	st := r.refs[req.Ref]
	if st == nil {
		st = &refState{tokens: burst, filled: now}
		r.refs[req.Ref] = st
	}
	if d := now.Sub(st.filled); d > 0 {
		st.tokens = min(float64(burst), st.tokens+d.Seconds()*ratePerSecond)
		st.filled = now
	}
	fits := len(r.queue) < r.o.Queue && st.queued < max(1, r.o.Queue/4) &&
		r.bytes+n <= r.o.QueueBytes && st.bytes+n <= r.o.QueueBytes/4
	if st.tokens < 1 || !fits {
		st.dropped++
		r.mu.Unlock()
		return
	}
	st.tokens--
	st.queued++
	st.bytes += n
	r.bytes += n
	r.queue = append(r.queue, req)
	r.mu.Unlock()

	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// pop takes the oldest queued request.
func (r *Recorder) pop() (logs.Request, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.queue) == 0 {
		return logs.Request{}, false
	}
	req := r.queue[0]
	r.queue[0] = logs.Request{} // let go of its strings
	r.queue = r.queue[1:]
	n := size(&req)
	r.bytes -= n
	if st := r.refs[req.Ref]; st != nil {
		st.queued--
		st.bytes -= n
	}
	return req, true
}

// Run writes records until ctx ends, then what is still queued for as long as drainTimeout allows.
// It returns nil. Call it once.
func (r *Recorder) Run(ctx context.Context) error {
	tick := time.NewTicker(noticeTick)
	defer tick.Stop()
	for ctx.Err() == nil {
		select {
		case <-tick.C:
			r.notices(false)
		default:
		}
		if req, ok := r.pop(); ok {
			// Not ctx: a request taken from the queue is written even if ctx ends meanwhile.
			r.process(context.WithoutCancel(ctx), req)
			continue
		}
		select {
		case <-ctx.Done():
		case <-r.wake:
		case <-tick.C:
			r.notices(false)
		}
	}
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainTimeout)
	defer cancel()
	for drain.Err() == nil {
		req, ok := r.pop()
		if !ok {
			break
		}
		r.process(drain, req)
	}
	r.notices(true)
	return nil
}

// notices writes, for each project that had drops, one record that says how many: at most one a
// minute for each project, or for all of them at once when final. It also forgets the projects that
// have been idle long enough to be back to a full rate.
func (r *Recorder) notices(final bool) {
	defer r.recovered("writing the drop notices")
	now := r.o.Now()
	r.prune(now)
	dropped := map[string]int64{}
	r.mu.Lock()
	for ref, st := range r.refs {
		switch {
		case st.dropped > 0 && (final || now.Sub(st.reported) >= noticeEvery):
			dropped[ref] = st.dropped
			st.dropped, st.reported = 0, now
		case st.dropped == 0 && st.queued == 0 && now.Sub(st.filled) >= noticeEvery && now.Sub(st.reported) >= noticeEvery:
			delete(r.refs, ref)
		}
	}
	r.mu.Unlock()
	for ref, n := range dropped {
		rec := logs.Record{
			Time:     now.UnixMicro(),
			ID:       logs.NewID(now, rand.Uint64()),
			Stream:   logs.Edge,
			Severity: logs.Warning,
			Message:  "supavise: dropped " + strconv.FormatInt(n, 10) + " log records (rate limit)",
			Attrs:    map[string]string{"identifier": ref},
		}
		r.o.Sink.Append(ref, rec)
	}
}

func (r *Recorder) recovered(doing string) {
	if p := recover(); p != nil {
		r.o.Log.Error("edge logs: panic while "+doing, "panic", p)
	}
}

// process writes the records of one request. A panic loses that request's records and nothing else.
func (r *Recorder) process(ctx context.Context, req logs.Request) {
	defer r.recovered("recording a request")
	r.edge(ctx, &req)
	switch req.Service {
	case "functions":
		r.functionEdge(ctx, &req)
	case "realtime":
		r.realtime(&req)
	}
}

// identifier names the database the request went to.
func identifier(req *logs.Request) string {
	if req.Database != "" {
		return req.Database
	}
	return req.Ref
}

// capsOf is the caps of a request's fields.
func capsOf(req *logs.Request) caps {
	switch req.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		switch req.KeyKind {
		case "invalid", "none", "":
			return refusedCaps
		}
	}
	return servedCaps
}

func severity(status int) string {
	switch {
	case status >= 500:
		return logs.Error
	case status >= 400:
		return logs.Warning
	}
	return logs.Info
}

// record returns the record of a request in stream, without the empty attributes.
func record(req *logs.Request, stream logs.Stream, attrs map[string]string) logs.Record {
	for k, v := range attrs {
		if v == "" {
			delete(attrs, k)
		}
	}
	return logs.Record{
		Time:     req.Time.UnixMicro(),
		ID:       logs.NewID(req.Time, rand.Uint64()),
		Stream:   stream,
		Severity: severity(req.Status),
		Attrs:    attrs,
	}
}

// capAttr cuts the attribute name of rec to n bytes with cut. It runs after the redaction: a secret
// cut in two would no longer be recognized.
func capAttr(rec *logs.Record, name string, n int, cut func(string, int) string) {
	if v, ok := rec.Attrs[name]; ok {
		rec.Attrs[name] = cut(v, n)
	}
}

// CutPath is logs.Cut for a path or a URL without its query: it keeps the whole segments before the
// cut. "/" is a token character to Cut, which would reduce a long path to "…", so that anyone could
// keep what they asked for out of the logs by padding it. No key or JWT has a "/", so a cut right
// after one splits none.
func CutPath(s string, n int) string {
	c := logs.Cut(s, n)
	end := n - len("…")
	if c == s || end <= 0 {
		return c
	}
	if i := strings.LastIndexByte(s[:end], '/'); i >= 0 {
		if kept := s[:i+1] + "…"; len(kept) > len(c) {
			return kept
		}
	}
	return c
}

// edge writes the edge_logs row. Its message and request.url are not stored: logs.Hydrate derives
// them when the row is read, so the query string is stored once.
func (r *Recorder) edge(ctx context.Context, req *logs.Request) {
	search := req.RawQuery
	if search != "" {
		search = "?" + search
	}
	// The referer's own query and fragment say what another page was asked: not kept.
	referer := req.Referer
	if i := strings.IndexAny(referer, "?#"); i >= 0 {
		referer = referer[:i]
	}
	attrs := map[string]string{
		"identifier":                       identifier(req),
		"request_id":                       req.RequestID,
		"request.method":                   req.Method,
		"request.path":                     req.Path,
		"request.search":                   search,
		"request.host":                     req.Host,
		"request.headers.user_agent":       req.UserAgent,
		"request.headers.x_real_ip":        req.ClientIP,
		"request.headers.referer":          referer,
		"response.status_code":             strconv.Itoa(req.Status),
		"response.origin_time":             strconv.FormatInt(req.Duration.Milliseconds(), 10),
		"response.headers.x_sb_error_code": req.ErrorCode,
		"request.sb.apikey.kind":           req.KeyKind,
		"request.sb.apikey.role":           req.Role,
		"request.sb.apikey.id":             req.KeyID,
	}
	if c, ok := r.verified(ctx, req.Ref, req.Bearer); ok {
		attrs["request.sb.jwt.authorization.payload.subject"] = c.subject
		attrs["request.sb.jwt.authorization.payload.role"] = c.role
		attrs["request.sb.jwt.authorization.payload.session_id"] = c.session
	}
	rec := record(req, logs.Edge, attrs)
	redact.Record(&rec)
	c := capsOf(req)
	capAttr(&rec, "request.path", c.path, CutPath)
	capAttr(&rec, "request.search", c.search, logs.Cut)
	capAttr(&rec, "request.headers.user_agent", c.userAgent, logs.Cut)
	capAttr(&rec, "request.headers.referer", c.referer, CutPath)
	r.o.Sink.Append(req.Ref, rec)
}

// functionEdge writes the function_edge_logs row of a call of a function the project has. The
// pathname is the function's own, /functions/v1/<slug>, which is what Studio's invocations tab asks
// for; the whole path is in the message and in the edge_logs row.
func (r *Recorder) functionEdge(ctx context.Context, req *logs.Request) {
	rest, ok := strings.CutPrefix(req.Path, functionsPrefix)
	if !ok {
		return
	}
	slug, _, _ := strings.Cut(rest, "/")
	fn, ok := r.function(ctx, req.Ref, slug)
	if !ok {
		return
	}
	version := strconv.Itoa(fn.Version)
	rec := record(req, logs.FunctionEdge, map[string]string{
		"identifier":           identifier(req),
		"function_id":          fn.ID,
		"execution_id":         secrets.NewUUID(),
		"deployment_id":        req.Ref + "_" + fn.ID + "_" + version,
		"version":              version,
		"execution_time_ms":    strconv.FormatInt(req.Duration.Milliseconds(), 10),
		"request.method":       req.Method,
		"request.pathname":     functionsPrefix + fn.Slug,
		"request.host":         req.Host,
		"response.status_code": strconv.Itoa(req.Status),
		"request_id":           req.RequestID,
	})
	// The message is redacted with the record, then cut.
	rec.Message = req.Method + " | " + strconv.Itoa(req.Status) + " | https://" + req.Host + req.Path
	redact.Record(&rec)
	rec.Message = CutPath(rec.Message, capsOf(req).path)
	r.o.Sink.Append(req.Ref, rec)
}

// realtime writes the realtime_logs row of a request on /realtime/v1. It is what the gateway saw,
// which the message says: Realtime's own log is not collected.
func (r *Recorder) realtime(req *logs.Request) {
	rec := record(req, logs.Realtime, map[string]string{
		"identifier":           identifier(req),
		"request.method":       req.Method,
		"request.path":         req.Path,
		"response.status_code": strconv.Itoa(req.Status),
		"request_id":           req.RequestID,
	})
	redact.Record(&rec)
	capAttr(&rec, "request.path", capsOf(req).path, CutPath)
	rec.Message = "gateway: " + rec.Attrs["request.method"] + " " + rec.Attrs["request.path"] + " " +
		strconv.Itoa(req.Status) + " after " + req.Duration.Round(time.Millisecond).String()
	r.o.Sink.Append(req.Ref, rec)
}
