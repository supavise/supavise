package query

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/store"
)

// The engine over the real store: two writers, one reader that flushes them before a scan.
func TestOverTheStore(t *testing.T) {
	dir := t.TempDir()
	open := func(name string, stream logs.Stream) *store.Store {
		s, err := store.Open(store.Options{
			Root: filepath.Join(dir, name), Streams: []logs.Stream{stream},
			Free: func(string) (uint64, uint64, error) { return 1 << 40, 1 << 40, nil },
			Now:  func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	gateway, journal := open("gateway", logs.Edge), open("journal", logs.Postgres)
	rec := func(stream logs.Stream, ago time.Duration, msg string) logs.Record {
		at := now.Add(-ago)
		return logs.Record{Time: at.UnixMicro(), ID: logs.NewID(at, uint64(ago)), Stream: stream, Severity: logs.Error, Message: msg}
	}
	gateway.Append(ref, rec(logs.Edge, time.Minute, "gateway: row"))
	journal.Append(ref, rec(logs.Postgres, 2*time.Hour, "relation does not exist"))
	flush := func(r string) { gateway.Flush(r); journal.Flush(r) }
	e := newEngine(store.OpenReader(flush, filepath.Join(dir, "gateway"), filepath.Join(dir, "journal")))
	got := rows(t, ask(e, "select source, event_message from logs order by timestamp desc"), 2)
	if got[0]["source"] != "edge_logs" || got[1]["event_message"] != "relation does not exist" {
		t.Fatal(got)
	}
	rows(t, ask(e, "select distinct source from logs"), 2)
	e.maxRecords = 1
	rows(t, ask(e, "select source from logs order by timestamp desc limit 10"), 1)
}

// A row list that reaches a scan bound inside the newest hour still has its newest rows, and says
// how far back it searched; a count over the same data is an error, and a narrower range, which no
// longer reaches the bound, answers whole.
func TestRowListAtAScanBoundKeepsItsNewestRows(t *testing.T) {
	root := filepath.Join(t.TempDir(), "gateway")
	s, err := store.Open(store.Options{
		Root: root, Streams: []logs.Stream{logs.Edge},
		Free: func(string) (uint64, uint64, error) { return 1 << 40, 1 << 40, nil },
		Now:  func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	hour := now.Add(-time.Hour).Truncate(time.Hour)
	for i := range 3000 {
		at := hour.Add(time.Duration(i) * time.Second)
		s.Append(ref, logs.Record{Time: at.UnixMicro(), ID: logs.NewID(at, uint64(i)), Stream: logs.Edge, Severity: logs.Info, Message: strings.Repeat("x", 100)})
	}
	e := newEngine(store.OpenReader(s.Flush, root))
	list := "select timestamp from logs where source = 'edge_logs' order by timestamp desc limit 100"

	e.maxRecords = 1000
	res := ask(e, list)
	if res.Error != "" || len(res.Rows) == 0 || len(res.Rows) > 100 || !strings.Contains(res.Notice, "limit of this server") {
		t.Fatalf("rows %d, error %q, notice %q", len(res.Rows), res.Error, res.Notice)
	}
	refused(t, ask(e, "select count() as n from logs where source = 'edge_logs'"), "too much to scan")

	e.maxRecords = 1_000_000
	e.maxBytes = 100 << 10 // far under what the hour holds; lines outside the range do not count
	res = ask(e, list)
	if res.Error != "" || len(res.Rows) != 100 || res.Notice == "" {
		t.Fatalf("bytes: rows %d, error %q, notice %q", len(res.Rows), res.Error, res.Notice)
	}
	narrow := func(q *logs.QueryRequest) {
		q.From, q.To = hour.Add(5*time.Minute), hour.Add(5*time.Minute+10*time.Second)
	}
	res = ask(e, "select count() as n from logs where source = 'edge_logs'", narrow)
	if res.Error != "" || res.Notice != "" || len(res.Rows) != 1 {
		t.Fatalf("narrow: %+v", res)
	}
}
