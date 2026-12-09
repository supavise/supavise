package query

import (
	"bufio"
	"context"
	"encoding/json"
	"maps"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/logs"
)

// generated is a Source of n edge rows over the last hour, newest first, made as they are read, so
// that the benchmark measures the engine and the evaluator and not a store.
type generated struct {
	failing
	n int
}

func (g generated) Scan(ctx context.Context, q logs.Scan, v logs.Visitor) (logs.ScanStats, error) {
	var st logs.ScanStats
	attrs := map[string]string{
		"identifier": ref, "request.method": "GET", "request.path": "/rest/v1/todos", "request.search": "?select=*",
		"request.host": ref + ".example.test", "request.headers.user_agent": "supabase-js/2", "response.status_code": "200",
		"response.origin_time": "12",
	}
	for i := range g.n {
		at := now.Add(-time.Duration(i) * (time.Hour / time.Duration(g.n)))
		a := maps.Clone(attrs)
		if i%50 == 0 {
			a["response.status_code"] = strconv.Itoa(500)
		}
		r := &logs.Record{Time: at.UnixMicro(), ID: logs.NewID(at, uint64(i)), Stream: logs.Edge, Severity: logs.Info, Attrs: a}
		logs.Hydrate(r)
		st.Records++
		if err := v.Visit(r); err != nil {
			return st, err
		}
	}
	return st, nil
}

// corpus returns one query of Studio's corpus.
func corpus(b *testing.B, id string) string {
	f, err := os.Open("../logql/testdata/queries.jsonl")
	if err != nil {
		b.Skip(err)
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var q struct{ ID, SQL string }
		if json.Unmarshal(lines.Bytes(), &q) == nil && q.ID == id {
			return q.SQL
		}
	}
	b.Fatal("no query", id)
	return ""
}

// BenchmarkUnifiedChart runs Studio's heaviest chart over a million rows, the most one node reads
// for a query, with the redaction every query applies. The time to make the rows is in it.
func BenchmarkUnifiedChart(b *testing.B) {
	sql := corpus(b, "unified.chart")
	e := newEngine(generated{n: maxScanRecords})
	e.o.Secrets = func(context.Context, string) ([]string, error) {
		return []string{jwtSecret, "sb_secret_0123456789abcdefghijklmnop", "database-password-0123456789"}, nil
	}
	e.timeout = time.Hour // measure the work, not the deadline
	b.ReportAllocs()
	for b.Loop() {
		res := ask(e, sql)
		if res.Error != "" || len(res.Rows) == 0 {
			b.Fatal(res.Error, len(res.Rows))
		}
	}
}
