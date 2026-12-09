// Package logs holds what the parts of the dashboard's log feature share: the streams, the stored
// record, the interfaces between the writers, the store and the query engine, and the two files the
// daemon and the log collector exchange.
//
// The daemon records what its proxy serves (internal/logs/edge); the collector, a process of its
// own (`supavise logs-collect`), follows the journal of the services (internal/logs/collect). Both
// write through internal/logs/store, and internal/logs/query answers Studio's SQL over what they
// wrote with the evaluator of internal/logs/logql. No SQL runs in a database.
package logs

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"slices"
	"time"
)

// Stream is the source of a record, named as Studio names it (`source = '<stream>'`).
type Stream string

// The collected streams. The first three are written by the daemon from what its proxy served, the
// others by the collector from the journal.
const (
	Edge         Stream = "edge_logs"
	FunctionEdge Stream = "function_edge_logs"
	Realtime     Stream = "realtime_logs"
	Postgres     Stream = "postgres_logs"
	Auth         Stream = "auth_logs"
	PostgREST    Stream = "postgrest_logs"
	Storage      Stream = "storage_logs"
	Supavisor    Stream = "supavisor_logs"
)

var streams = []Stream{Edge, FunctionEdge, Realtime, Postgres, Auth, PostgREST, Storage, Supavisor}

// Streams returns the collected streams, as a copy the caller may change.
func Streams() []Stream { return slices.Clone(streams) }

// Collected reports whether s is a stream some part of Supavise writes. Studio also asks for
// sources nothing here collects (function_logs, auth_audit_logs and others).
func Collected(s Stream) bool { return slices.Contains(streams, s) }

// FromJournal reports whether the collector writes s from the journal. A collected stream for
// which it is false is written by the daemon from the requests of the proxy.
func FromJournal(s Stream) bool {
	switch s {
	case Postgres, Auth, PostgREST, Storage, Supavisor:
		return true
	}
	return false
}

// The severities of a record. Every producer sets one of these, uppercase: Studio compares them
// with a case-sensitive IN.
const (
	Debug   = "DEBUG"
	Log     = "LOG"
	Info    = "INFO"
	Notice  = "NOTICE"
	Warning = "WARNING"
	Error   = "ERROR"
	Fatal   = "FATAL"
	Panic   = "PANIC"
)

// Record is one log row, as it is stored: one JSON object per line.
type Record struct {
	Time int64  `json:"t"` // unix microseconds
	ID   string `json:"i"`
	// Stream is not in the line: the directory the line is in names it.
	Stream   Stream            `json:"-"`
	Severity string            `json:"s,omitempty"`
	Message  string            `json:"m,omitempty"`
	Attrs    map[string]string `json:"a,omitempty"`
}

// NewID returns the id of a record: 32 hex digits, 16 of the time in unix microseconds and 16 of
// tail. The collector's tail is the first 8 bytes of SHA-256 over the node id and the journal
// cursor, so that a line it reads twice gets the same id; the proxy's is random. A client-chosen
// value is never part of an id.
func NewID(t time.Time, tail uint64) string {
	return fmt.Sprintf("%016x%016x", uint64(t.UnixMicro()), tail)
}

// IDTime returns the time inside an id that NewID made.
func IDTime(id string) (time.Time, bool) {
	var b [16]byte
	if len(id) != hex.EncodedLen(len(b)) {
		return time.Time{}, false
	}
	if _, err := hex.Decode(b[:], []byte(id)); err != nil {
		return time.Time{}, false
	}
	us := int64(binary.BigEndian.Uint64(b[:8]))
	if us < 0 {
		return time.Time{}, false
	}
	return time.UnixMicro(us).UTC(), true
}

// Sink takes records for a project. Append never fails: a record that cannot be kept is dropped
// and counted by the implementation. It may do disk I/O, so call it from background goroutines
// only, never from a request.
type Sink interface {
	Append(ref string, r Record)
}

// Scan says which records a Source reads.
type Scan struct {
	Ref string
	// Streams limits the scan to these; empty means every stream. A name nothing collects
	// matches no record.
	Streams []Stream
	// From is inclusive and To is exclusive; a zero time leaves that end open. Studio pages by
	// sending the time of the last row, cut to the millisecond, as the next To.
	From, To time.Time
	// MaxRecords and MaxBytes bound the work of one scan; zero means no bound. Bytes count the
	// lines of records in the time range.
	MaxRecords int
	MaxBytes   int64
}

// Visitor receives the records of a scan.
type Visitor interface {
	// Visit is called with each record, newest hour first and in no order inside an hour. The
	// record is the visitor's: it may keep it. An error ends the scan, which returns it.
	Visit(r *Record) error
	// Continue is called when every record at or after olderThan has been visited. False ends the
	// scan: nothing older can change the answer.
	Continue(olderThan time.Time) bool
}

// ScanStats says what a scan read.
type ScanStats struct {
	Records int
	Bytes   int64
	// Truncated reports that MaxRecords or MaxBytes ended the scan. A scan the visitor ended is
	// not truncated.
	Truncated bool
	// Horizon is set when Truncated: every record at or after it was visited.
	Horizon time.Time
}

// Source reads stored records. The records a Source hands out have their Stream set and have been
// through Hydrate.
type Source interface {
	Scan(ctx context.Context, s Scan, v Visitor) (ScanStats, error)
	// Present returns the streams that have records of ref in [from, to); a zero time leaves
	// that end open.
	Present(ctx context.Context, ref string, from, to time.Time) ([]Stream, error)
}

// Availability says whether this server collects a stream.
type Availability interface {
	// Unavailable returns "" when this node collects s now, and otherwise why it does not.
	Unavailable(s Stream) string
}

// QueryRequest is one log query of a caller the API has authorized.
type QueryRequest struct {
	// Ref comes from the authorized URL path only; Home is the node the project is homed on
	// (registry.Project.NodeID).
	Ref, Home string
	// User is the caller's id, for fairness between callers.
	User     string
	SQL      string
	From, To time.Time // zero leaves that end open
	// Withhold hides statement text from a caller who may not read the project's secrets.
	Withhold bool
	// Hint says where the logs can still be read ("On <host>, `supavise logs <ref>` reads the
	// service logs.") and is appended to refusals.
	Hint string
}

// QueryResult is the answer of a query. Rows is never nil. Studio drops the rows of an answer
// that has an Error, so Error is set only when the rows would mislead.
type QueryResult struct {
	Rows  []map[string]any `json:"result"`
	Error string           `json:"error,omitempty"`
	// Notice says that the rows are right but stop short: a list that reached a bound of the scan
	// holds the newest matches and says how far back it searched. It does not discard the rows.
	Notice string `json:"notice,omitempty"`
}

// Querier answers log queries; internal/logs/query implements it.
type Querier interface {
	Query(ctx context.Context, q QueryRequest) QueryResult
	// FunctionStats answers the invocation chart of one Edge Function; interval is 15min, 1hr,
	// 3hr or 1day. It ignores q.SQL.
	FunctionStats(ctx context.Context, q QueryRequest, functionID, interval string) QueryResult
}

// Request is one request the proxy served, as the proxy hands it over. The strings are bounded
// and copied by the proxy; none is a substring of the request.
type Request struct {
	Time     time.Time
	Duration time.Duration

	Ref, Database, RequestID, Method, Host, Path, RawQuery string

	Status int
	Bytes  int64

	ClientIP, UserAgent, Referer, Service string

	// KeyKind, Role and KeyID describe the API key of the request; ErrorCode is the code of a
	// refusal.
	KeyKind, Role, KeyID, ErrorCode string
	// Bearer is the JWT-shaped bearer token. It stays in memory and is never stored.
	Bearer string
}

// RequestRecorder takes the requests of the proxy. RecordRequest never blocks.
type RequestRecorder interface {
	RecordRequest(r Request)
}
