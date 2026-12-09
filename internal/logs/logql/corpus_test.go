package logql

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/logtest"
)

// corpusQuery is one query Studio or the MCP server sends (testdata/queries.jsonl, generated
// from their sources).
type corpusQuery struct {
	ID      string   `json:"id"`
	SQL     string   `json:"sql"`
	From    string   `json:"from"`
	To      string   `json:"to"`
	Columns []string `json:"columns"`
}

func corpus(t testing.TB) []corpusQuery {
	f, err := os.Open("testdata/queries.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []corpusQuery
	s := bufio.NewScanner(f)
	s.Buffer(nil, 1<<20)
	for s.Scan() {
		var q corpusQuery
		if err := json.Unmarshal(s.Bytes(), &q); err != nil {
			t.Fatal(err)
		}
		out = append(out, q)
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

const (
	testRef  = "abcdefghijklmnopqrst"
	testUUID = "0f8fad5b-d9cb-469f-a165-70867728950e"
	testFn   = "11111111-2222-3333-4444-555555555555"
	testUser = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
)

var testNow = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

// synthetic is records of every collected stream inside the hour before testNow.
func synthetic() []logs.Record {
	var out []logs.Record
	statuses := []string{"200", "301", "404", "500"}
	severities := []string{logs.Info, logs.Warning, logs.Error, logs.Log, logs.Fatal}
	for i := range 400 {
		stream := logs.Streams()[i%8]
		at := testNow.Add(-time.Duration(i) * 7 * time.Second).Add(-time.Second)
		status := statuses[(i/8)%4]
		attrs := map[string]string{
			"identifier": testRef, "request.method": []string{"GET", "POST"}[(i/8)%2],
			"request.path":   []string{"/rest/v1/todos", "/auth/v1/token", "/storage/v1/object/a/b"}[(i/8)%3],
			"request.search": "?a=1", "request.host": "x.example.com", "response.status_code": status,
			"response.origin_time": fmt.Sprint(i * 10), "response.headers.x_sb_error_code": "bad_jwt",
			"request.headers.x_real_ip": "192.0.2.1", "request.pathname": "/functions/v1/hello-world",
			"function_id": testFn, "level": []string{"info", "error", "warning"}[(i/8)%3], "status": status,
			"msg": "request completed", "path": "/token", "error": "boom", "worker_type": "apiworker_index_worker",
			"auth_event.actor_id": testUser, "parsed.error_severity": severities[(i/8)%5],
			"parsed.user_name": "postgres", "parsed.query": "select 1", "res.statusCode": status,
			"req.url": "/object/a", "req.method": "GET", "project": testRef,
			"request.sb.jwt.authorization.payload.subject": testUser,
		}
		r := logs.Record{
			Time: at.UnixMicro(), ID: logs.NewID(at, uint64(i)), Stream: stream,
			Severity: severities[(i/8)%5], Attrs: attrs,
			Message: []string{
				`{"level":"info","msg":"request completed"}`, "cron job 7 starting: COMMIT",
				"permission denied for table todos", "it's 50% \\ done " + testUser,
			}[(i/8)%4],
		}
		out = append(out, r)
	}
	// A row the single-log queries find.
	out = append(out, logs.Record{Time: testNow.Add(-time.Minute).UnixMicro(), ID: testUUID, Stream: logs.Edge,
		Severity: logs.Info, Message: "one", Attrs: map[string]string{"identifier": testRef}})
	return out
}

func store(recs []logs.Record) *logtest.Store {
	s := logtest.New()
	for _, r := range recs {
		s.Append(testRef, r)
	}
	return s
}

func mustParse(t testing.TB, sql string) *Query {
	t.Helper()
	q, err := Parse(sql)
	if err != nil {
		t.Fatalf("%v\nin: %s", err, sql)
	}
	return q
}

// scan feeds an Exec the way the engine does.
func scan(t testing.TB, q *Query, src logs.Source, from, to time.Time, l Limits) (*Exec, logs.ScanStats, error) {
	t.Helper()
	p := q.Plan(testNow, from, to)
	e := q.NewExec(context.Background(), testNow, l)
	if p.Streams != nil && len(p.Streams) == 0 {
		return e, logs.ScanStats{}, nil
	}
	st, err := src.Scan(context.Background(), logs.Scan{Ref: testRef, Streams: p.Streams, From: p.From, To: p.To}, e)
	return e, st, err
}

func run(t testing.TB, sql string, recs []logs.Record) []map[string]any {
	t.Helper()
	e, _, err := scan(t, mustParse(t, sql), store(recs), time.Time{}, time.Time{}, DefaultLimits())
	if err != nil {
		t.Fatalf("%v\nin: %s", err, sql)
	}
	rows, err := e.Rows()
	if err != nil {
		t.Fatalf("%v\nin: %s", err, sql)
	}
	return rows
}

func bounds(t testing.TB, c corpusQuery) (from, to time.Time) {
	parse := func(s string) time.Time {
		if s == "" {
			return time.Time{}
		}
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	return parse(c.From), parse(c.To)
}

func TestCorpus(t *testing.T) {
	all := corpus(t)
	if len(all) != 220 {
		t.Fatalf("corpus has %d queries", len(all))
	}
	src := store(synthetic())
	empty := 0
	for _, c := range all {
		t.Run(c.ID, func(t *testing.T) {
			q := mustParse(t, c.SQL)
			if got := q.arms[0].names; !reflect.DeepEqual(got, c.Columns) {
				t.Fatalf("columns %q, want %q", got, c.Columns)
			}
			from, to := bounds(t, c)
			e, _, err := scan(t, q, src, from, to, DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			rows, err := e.Rows()
			if err != nil {
				t.Fatal(err)
			}
			if rows == nil {
				t.Fatal("rows are nil")
			}
			if len(rows) == 0 {
				empty++
				t.Log("no rows")
			}
			for _, r := range rows {
				keys := slices.Sorted(maps.Keys(r))
				if want := slices.Sorted(slices.Values(c.Columns)); !slices.Equal(keys, want) {
					t.Fatalf("keys %q, want %q", keys, want)
				}
				if m, ok := r["log_attributes"]; ok {
					if _, ok := m.(map[string]string); !ok {
						t.Fatalf("log_attributes is %T", m)
					}
				}
			}
			if _, err := json.Marshal(rows); err != nil {
				t.Fatal(err)
			}
		})
	}
	// Queries over sources nothing collects and over attributes nothing writes find nothing;
	// everything else must have run over data.
	if empty > 45 {
		t.Errorf("%d queries found no row: the synthetic data is too thin to show anything", empty)
	}
}

// Three nodes' partials, sent as JSON, give what one run over all records gives.
func TestCorpusMerge(t *testing.T) {
	recs := synthetic()
	parts := make([][]logs.Record, 3)
	for i, r := range recs {
		parts[(i*7/3)%3] = append(parts[(i*7/3)%3], r)
	}
	whole := store(recs)
	nodes := []*logtest.Store{store(parts[0]), store(parts[1]), store(parts[2])}
	for _, c := range corpus(t) {
		q := mustParse(t, c.SQL)
		from, to := bounds(t, c)
		one, _, err := scan(t, q, whole, from, to, DefaultLimits())
		if err != nil {
			t.Fatal(c.ID, err)
		}
		want, err := one.Rows()
		if err != nil {
			t.Fatal(c.ID, err)
		}
		merged, _, err := scan(t, q, nodes[0], from, to, DefaultLimits())
		if err != nil {
			t.Fatal(c.ID, err)
		}
		for _, n := range nodes[1:] {
			peer, _, err := scan(t, q, n, from, to, DefaultLimits())
			if err != nil {
				t.Fatal(c.ID, err)
			}
			if err := merged.Merge(overWire(t, peer.Partial())); err != nil {
				t.Fatal(c.ID, err)
			}
		}
		got, err := merged.Rows()
		if err != nil {
			t.Fatal(c.ID, err)
		}
		if !reflect.DeepEqual(got, want) {
			g, _ := json.Marshal(got)
			w, _ := json.Marshal(want)
			t.Fatalf("%s: merged differs\n got %.2000s\nwant %.2000s", c.ID, g, w)
		}
		if merged.Matched() != one.Matched() {
			t.Fatalf("%s: matched %d, want %d", c.ID, merged.Matched(), one.Matched())
		}
	}
}

func overWire(t testing.TB, p Partial) Partial {
	t.Helper()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var out Partial
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
