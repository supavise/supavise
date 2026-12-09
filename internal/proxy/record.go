package proxy

import (
	"net/http"
	"strings"
	"time"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/edge"
)

// storageRequestIDHeader carries the request id to Storage, which logs it.
const storageRequestIDHeader = "Sb-Request-Id"

// errorCodeHeader is where GoTrue and the other services name the error of a refusal.
const errorCodeHeader = "X-Sb-Error-Code"

// The bounds of what a request hands to the recorder. The listeners set no MaxHeaderBytes, so a
// request head can be about 1 MiB, and the recorder keeps what it is given in a queue.
const (
	maxRecordPath      = 4 << 10
	maxRecordQuery     = 8 << 10
	maxRecordUserAgent = 1 << 10
	maxRecordReferer   = 2 << 10
	maxRecordHost      = 255
	maxRecordMethod    = 16
	maxRecordRequestID = 128
	maxRecordErrorCode = 64
	maxRecordClientIP  = 64
	// A longer bearer token is left out: a cut token could not be verified.
	maxRecordBearer = 8 << 10
)

// statusClientClosed is recorded for a request whose client left before there was an answer (nginx's
// 499): nothing was sent, so the 200 that statusWriter.code gives would count it as served.
const statusClientClosed = 499

// requestInfo is what serveProject learns about a request that the recorder wants to know.
type requestInfo struct {
	path    string // the cleaned path, empty when the path was refused
	service string

	keyKind, role, keyID string
}

// routed notes the path the request was routed by and the service of its route.
func (i *requestInfo) routed(pth string, trailing bool, rt *route) {
	if trailing && !strings.HasSuffix(pth, "/") {
		pth += "/"
	}
	i.path = pth
	if rt == nil {
		return
	}
	switch rt.svc {
	case svcRest:
		i.service = "rest"
		if rt.name == "graphql-v1" {
			i.service = "graphql"
		}
	case svcAuth:
		i.service = "auth"
	case svcRealtime:
		i.service = "realtime"
	case svcStorage:
		i.service = "storage"
	case svcFunctions:
		i.service = "functions"
	}
}

// serveRecorded is serveProject for a request on a project, replica or balancer host: whatever
// becomes of it (a preflight, an unknown path, a refused key, a project that is not ready, an answer
// from upstream, a panic), the recorder is told once it ends. A WebSocket ends when it closes.
func (s *Server) serveRecorded(w *statusWriter, r *http.Request, m hostMatch, start time.Time) (route string) {
	info := &requestInfo{}
	if s.opts.Recorder == nil {
		return s.serveProject(w, r, m, info)
	}
	completed := false
	// No recover: a panic goes on to net/http as before. completed says whether there was one.
	defer func() { s.record(w, r, m, info, route, start, completed) }()
	route = s.serveProject(w, r, m, info)
	completed = true
	return route
}

// record hands one request to the recorder. Every string it takes from the request is a bounded copy:
// nothing of the request stays referenced once it returns. Of the headers only the user agent, the
// referer and a JWT-shaped bearer token (which the recorder verifies and never stores) are read.
func (s *Server) record(w *statusWriter, r *http.Request, m hostMatch, info *requestInfo, balancedTo string, start time.Time, completed bool) {
	status := w.code()
	switch {
	case w.status != 0 || w.hijacked:
	case !completed:
		status = http.StatusInternalServerError // net/http closes the connection without an answer
	case r.Context().Err() != nil: // the handler has not returned, so it is the client that left
		status = statusClientClosed
	}
	end := time.Now()
	at := start
	if w.hijacked {
		// An upgraded connection is recorded as of its end: it can have lasted for days, and a row
		// dated at its start would appear far in the past, or beyond the retention.
		at = end
	}
	database := m.project.ref
	switch {
	case m.kind == kindReplica:
		database = m.replica.identifier
	case m.kind == kindBalancer && balancedTo != "":
		database = balancedTo
	}
	pth := info.path
	if pth == "" {
		pth = r.URL.Path
	}
	// The referer's query and fragment say what another page was asked: they are not kept.
	referer := r.Referer()
	if i := strings.IndexAny(referer, "?#"); i >= 0 {
		referer = referer[:i]
	}
	req := logs.Request{
		Time:      at,
		Duration:  end.Sub(start),
		Ref:       m.project.ref,
		Database:  database,
		RequestID: clip(r.Header.Get(requestIDHeader), maxRecordRequestID),
		Method:    clip(r.Method, maxRecordMethod),
		Host:      clip(normalizeHost(r.Host), maxRecordHost),
		Path:      clipPath(pth, maxRecordPath),
		RawQuery:  clip(r.URL.RawQuery, maxRecordQuery),
		Status:    status,
		Bytes:     w.bytes,
		ClientIP:  clip(clientIP(r), maxRecordClientIP),
		UserAgent: clip(r.UserAgent(), maxRecordUserAgent),
		Referer:   clipPath(referer, maxRecordReferer),
		Service:   info.service,
		KeyKind:   info.keyKind,
		Role:      info.role,
		KeyID:     strings.Clone(info.keyID),
		ErrorCode: clip(w.Header().Get(errorCodeHeader), maxRecordErrorCode),
	}
	if b := bearerToken(r.Header.Get("Authorization")); len(b) <= maxRecordBearer && strings.Count(b, ".") == 2 && !strings.HasPrefix(b, "sb_") {
		req.Bearer = strings.Clone(b)
	}
	s.opts.Recorder.RecordRequest(req)
}

// clip is a copy of s cut to n bytes. logs.Cut drops the token characters before a cut, so that no
// part of a key or JWT survives it, and the copy lets go of the request's memory.
func clip(s string, n int) string { return strings.Clone(logs.Cut(s, n)) }

// clipPath is clip for a path or a URL without its query: it keeps the leading segments (edge.CutPath).
func clipPath(s string, n int) string { return strings.Clone(edge.CutPath(s, n)) }
