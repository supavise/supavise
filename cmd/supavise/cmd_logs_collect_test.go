package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/query"
	"github.com/supavise/supavise/internal/logs/store"
)

// onceJournal gives its output once and then stays open, as a follow does.
type onceJournal struct{ out string }

func (j onceJournal) Start(ctx context.Context, _ []string) (io.ReadCloser, error) {
	r, w := io.Pipe()
	go func() {
		_, _ = io.WriteString(w, j.out)
		<-ctx.Done()
		_ = w.Close()
	}()
	return r, nil
}

// renewControl writes the control file again every so often, as the daemon does: the collector
// follows nothing until the file is newer than its start.
func renewControl(ctx context.Context, t *testing.T, dir string, c logs.Control) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			c.Generated = time.Now().UTC()
			_ = logs.WriteControl(logs.ControlPath(dir), c)
			time.Sleep(20 * time.Millisecond)
		}
	}()
	// The directory is removed after this, and the test's deferred cancel has run by then.
	t.Cleanup(func() { <-done })
}

// --check is what the unit's ExecCondition runs: it succeeds without a config file, a state
// directory or a journal.
func TestLogsCollectCheck(t *testing.T) {
	t.Cleanup(func() { configPath = "" })
	missing := filepath.Join(t.TempDir(), "missing")
	out, err := runRoot(t, "--config", missing, "logs-collect", "--check", "--state-dir", missing)
	if err != nil || out != "" {
		t.Fatalf("logs-collect --check = %q, %v", out, err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("--check touched the state directory: %v", err)
	}
	c, _, err := rootCmd.Find([]string{"logs-collect"})
	if err != nil || c.Name() != "logs-collect" || !c.Hidden {
		t.Errorf("logs-collect: %v, %v", c, err)
	}
	if _, err := runRoot(t, "logs-collect", "--check=false", "extra"); err == nil {
		t.Error("an argument was accepted")
	}
}

// The process reads the control file, follows, writes the record into the journal class and
// leaves its status and cursor.
func TestLogsCollectWritesTheJournalClass(t *testing.T) {
	const ref = "abcdefghijklmnopqrst"
	dir := t.TempDir()
	for _, d := range []string{logs.ControlDir(dir), logs.JournalDir(dir)} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	err := logs.WriteControl(logs.ControlPath(dir), logs.Control{Generated: now, Enabled: true, NodeID: "n1", Refs: []string{ref}})
	if err != nil {
		t.Fatal(err)
	}
	entry := `{"__CURSOR":"c1","__REALTIME_TIMESTAMP":"` + strconv.FormatInt(now.UnixMicro(), 10) +
		`","_SYSTEMD_UNIT":"supavise-gotrue@` + ref + `.service","MESSAGE":"{\"level\":\"error\",\"msg\":\"boom\"}"}` + "\n"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runLogsCollect(ctx, dir, onceJournal{entry}, io.Discard) }()
	renewControl(ctx, t, dir, logs.Control{Enabled: true, NodeID: "n1", Refs: []string{ref}})

	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(logs.CursorPath(dir)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no cursor was saved")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	var found visitAll
	src := store.OpenReader(nil, logs.JournalDir(dir))
	if _, err := src.Scan(context.Background(), logs.Scan{Ref: ref}, &found); err != nil {
		t.Fatal(err)
	}
	// A server with a low disk keeps nothing; the status says so.
	st, err := logs.ReadStatus(logs.StatusPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if st.Following {
		t.Error("a stopped collector says it follows")
	}
	if len(found.recs) == 0 && st.Dropped > 0 {
		t.Skip("the disk of the test is too full for the store to append")
	}
	if len(found.recs) != 1 || found.recs[0].Stream != logs.Auth || found.recs[0].Severity != logs.Error {
		t.Fatalf("records = %+v", found.recs)
	}
}

// What the collector stores of a statement is what the engine withholds: the statement text of a
// log_statement line, of its continuation lines, of an error's STATEMENT and of a DETAIL.
func TestCollectedStatementsAreWithheld(t *testing.T) {
	const ref = "abcdefghijklmnopqrst"
	dir := t.TempDir()
	for _, d := range []string{logs.ControlDir(dir), logs.JournalDir(dir)} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	if err := logs.WriteControl(logs.ControlPath(dir), logs.Control{Generated: now, Enabled: true, NodeID: "n1", Refs: []string{ref}}); err != nil {
		t.Fatal(err)
	}
	at := now.Add(-time.Minute)
	prefix := func(pid int) string {
		return "127.0.0.1 " + at.Format("2006-01-02 15:04:05.000") + " UTC [" + strconv.Itoa(pid) + "] app@postgres "
	}
	var journal strings.Builder
	for i, msg := range []string{
		prefix(1) + "LOG:  statement: select marker_one",
		"\tfrom marker_two",
		prefix(2) + "ERROR:  relation does not exist",
		prefix(2) + "STATEMENT:  select marker_three",
		"\twhere marker_four",
		prefix(3) + "LOG:  duration: 12.5 ms  execute <unnamed>: select marker_five",
		prefix(3) + "DETAIL:  parameters: $1 = 'marker_six'",
	} {
		b, err := json.Marshal(map[string]string{
			"__CURSOR": "c" + strconv.Itoa(i), "__REALTIME_TIMESTAMP": strconv.FormatInt(at.Add(time.Duration(i)*time.Millisecond).UnixMicro(), 10),
			"_SYSTEMD_UNIT": "supavise-postgres@" + ref + ".service", "MESSAGE": msg,
		})
		if err != nil {
			t.Fatal(err)
		}
		journal.Write(append(b, '\n'))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runLogsCollect(ctx, dir, onceJournal{journal.String()}, io.Discard) }()
	renewControl(ctx, t, dir, logs.Control{Enabled: true, NodeID: "n1", Refs: []string{ref}})
	engine := query.New(query.Options{
		Source: store.OpenReader(nil, logs.JournalDir(dir)), Self: "n1", Retention: 24 * time.Hour,
		Secrets: func(context.Context, string) ([]string, error) { return nil, nil },
	})
	ask := func(withhold bool) (int, string) {
		t.Helper()
		res := engine.Query(context.Background(), logs.QueryRequest{
			Ref: ref, Home: "n1", User: "u", Withhold: withhold,
			SQL: "select event_message, log_attributes from logs where source = 'postgres_logs'",
		})
		if res.Error != "" {
			t.Fatal(res.Error)
		}
		b, err := json.Marshal(res.Rows)
		if err != nil {
			t.Fatal(err)
		}
		return len(res.Rows), string(b)
	}
	// An entry is written once nothing more was added to it for a while.
	deadline := time.Now().Add(20 * time.Second)
	for {
		if n, _ := ask(false); n == 3 {
			break
		}
		if st, err := logs.ReadStatus(logs.StatusPath(dir)); err == nil && st.Dropped > 0 {
			t.Skip("the disk of the test is too full for the store to append")
		}
		if time.Now().After(deadline) {
			t.Fatal("the records were not written")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	_, full := ask(false)
	_, limited := ask(true)
	for _, m := range []string{"marker_one", "marker_two", "marker_three", "marker_four", "marker_five", "marker_six"} {
		if !strings.Contains(full, m) {
			t.Errorf("%s was not collected: %s", m, full)
		}
		if strings.Contains(limited, m) {
			t.Errorf("%s reached a caller who may not see statements: %s", m, limited)
		}
	}
	if !strings.Contains(limited, "relation does not exist") {
		t.Errorf("the error itself is gone: %s", limited)
	}
}

type visitAll struct{ recs []logs.Record }

func (v *visitAll) Visit(r *logs.Record) error { v.recs = append(v.recs, *r); return nil }
func (v *visitAll) Continue(time.Time) bool    { return true }
