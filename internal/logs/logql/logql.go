// Package logql parses and evaluates the subset of ClickHouse SQL that Studio and the MCP server
// send to the log endpoints, over records in memory (internal/logs). Nothing runs in a database.
//
// A query is SELECTs over the one table "logs", joined by UNION ALL, each with WHERE, GROUP BY,
// HAVING, ORDER BY and LIMIT. The columns are id, timestamp, event_message, source, severity_text
// and the map log_attributes. There are no joins, subqueries, CTEs or SELECT *.
//
// Parse checks names, types and the limits below; a Query is not changed afterwards and may be
// shared. An Exec runs it once: it is the logs.Visitor of a scan, takes the Partials of other
// nodes with Merge, and gives the answer with Rows. A query's work is bounded: every pattern
// and program is limited at parse time, the context is checked per record and before each LIKE or
// regular expression, and one byte budget covers everything an Exec keeps.
package logql

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/supavise/supavise/internal/logs"
)

// The hard limits of a query text.
const (
	maxSQLBytes     = 128 << 10
	maxTokens       = 32 << 10
	maxStringBytes  = 16 << 10 // as long as a stored field, so a pattern never reads more
	maxDepth        = 64
	maxItems        = 64
	maxArms         = 16
	maxGroupBy      = 8
	maxOrderBy      = 64
	maxInValues     = 2000
	maxArrayJoin    = 64
	maxPatternBytes = 1 << 10
	maxPatterns     = 16 // LIKE, ILIKE and match of one SELECT
	maxRegexps      = 8  // match of one SELECT
	maxProgram      = 1000
	// maxTieRows is how many rows past LIMIT a page keeps so that it ends on a whole millisecond.
	maxTieRows = 1000
)

// supported is the last line of every refusal.
const supported = "Supported: SELECT ... FROM logs [WHERE] [GROUP BY] [HAVING] [ORDER BY] [LIMIT], " +
	"joined by UNION ALL; no joins, subqueries, CTEs or SELECT *."

// Error is a refused query. Pos is the 1-based byte position in the SQL.
type Error struct {
	Pos int
	Msg string
}

func (e *Error) Error() string {
	return fmt.Sprintf("position %d: %s\n%s", e.Pos, e.Msg, supported)
}

var (
	// ErrTooMuch ends a run that passed one of the Limits and may not be cut silently. It comes
	// from Visit, Merge and Rows.
	ErrTooMuch = errors.New("too much to group; narrow the time range or filter")
	// ErrBadPartial is a Partial that does not fit the query. Merge has then changed nothing.
	ErrBadPartial = errors.New("logql: the partial result does not fit the query")
)

// Limits bound the result and the memory of one query.
type Limits struct{ DefaultRows, MaxRows, MaxGroups, MaxDistinct, MaxResultBytes, MaxStateBytes int }

// DefaultLimits are the limits of a query.
func DefaultLimits() Limits { return Limits{100, 1000, 20000, 100000, 8 << 20, 32 << 20} }

// Query is a parsed query.
type Query struct {
	arms    []*arm
	aliases int // memo slots an Exec needs
}

// Parse parses and checks a query. The error is an *Error.
func Parse(sql string) (*Query, error) {
	parsed, err := parseSQL(sql)
	if err != nil {
		return nil, err
	}
	return check(sql, parsed)
}

// Plan is what a query needs from the store.
type Plan struct {
	// Streams are the sources the query can match; nil means it does not restrict them. Empty and
	// not nil means that no source can match (source = 'a' AND source = 'b'). That is not to be
	// passed to a Scan, where empty means every stream, nor does it name a stream whose absence is
	// an error.
	Streams []logs.Stream
	// From and To bound the scan: From inclusive, To exclusive, zero open.
	From, To time.Time
	// Aggregate: some SELECT groups, aggregates or is DISTINCT, so that a scan cut short gives
	// wrong values. ListStreams: the query asks only which sources have records, so that it can
	// run over one empty record per present stream. ByID: every SELECT looks rows up by id.
	Aggregate, ListStreams, ByID bool
}

// Exec runs one query over the records it visits. It is a logs.Visitor. It is not safe for
// concurrent use.
type Exec struct {
	q      *Query
	limits Limits
	env    env
	arms   []*armState

	matched  int64
	state    int // bytes held: rows, group keys, sets
	result   int // estimated bytes of the rows of the SELECTs without aggregation
	groups   int
	distinct int
	err      error
	keys     []Value // scratch for the key of a row
	buf      []byte  // scratch for hashing
}

var _ logs.Visitor = (*Exec)(nil)

// NewExec starts a run of q. ctx is checked per record and before each LIKE or regex.
func (q *Query) NewExec(ctx context.Context, now time.Time, l Limits) *Exec {
	e := &Exec{q: q, limits: l, env: env{ctx: ctx, now: now.UnixMicro(), memo: make([]memo, q.aliases)}}
	for _, a := range q.arms {
		s := &armState{arm: a}
		if a.aggregate {
			s.groups = map[hash128]*group{}
		} else {
			s.keep = rowLimit(a.limit, l)
			s.next = 2*s.keep + 128
		}
		e.arms = append(e.arms, s)
	}
	return e
}

// rowLimit is the LIMIT of a SELECT without aggregation.
func rowLimit(written int, l Limits) int {
	if written < 0 {
		return l.DefaultRows
	}
	return min(written, l.MaxRows)
}

// Kind is the type of a Value.
type Kind uint8

// The kinds of a Value.
const (
	KindNull Kind = iota
	KindInt
	KindString
	KindTime // Int holds unix microseconds
	KindMap

	// kindFloat is an average. It exists only after grouping and is never in a Partial; Int
	// holds the bits.
	kindFloat
)

// Value is one value of a Partial.
type Value struct {
	Kind Kind              `json:"k,omitempty"`
	Int  int64             `json:"i,omitempty"`
	Str  string            `json:"s,omitempty"`
	Map  map[string]string `json:"m,omitempty"`
}

// Partial is the part of a result one node computed.
type Partial struct {
	Branches []Branch `json:"b"`
	Matched  int64    `json:"m"`
}

// Branch is the part of one UNION ALL arm.
type Branch struct {
	Rows   []Row   `json:"r,omitempty"`
	Groups []Group `json:"g,omitempty"`
	// Floor is set when the node dropped rows for size: it has no complete answer older than
	// this time (unix microseconds), so neither may the merged result.
	Floor int64 `json:"f,omitempty"`
}

// Row is a row of a query without aggregation.
type Row struct {
	Order []Value `json:"o,omitempty"`
	Cols  []Value `json:"c,omitempty"`
}

// Group is one group of an aggregating query. Every column of a grouped result follows from Key
// and Aggs, so Cols stays empty.
type Group struct {
	Key  []Value `json:"k,omitempty"`
	Cols []Value `json:"c,omitempty"`
	Aggs []Agg   `json:"a,omitempty"`
}

// Agg is the state of one aggregate. Min and Max are ignored when N is 0; Set holds hashes.
type Agg struct {
	N   int64    `json:"n,omitempty"`
	Sum int64    `json:"s,omitempty"`
	Min Value    `json:"min"`
	Max Value    `json:"max"`
	Set []string `json:"set,omitempty"`
}
