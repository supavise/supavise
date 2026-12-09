package collect

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/fsutil"
	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/logtest"
)

// runner is a collector over a fake journal, running as in production, with short intervals.
type runner struct {
	t      *testing.T
	c      *Collector
	j      *fakeJournal
	sink   logs.Sink
	dir    string
	cancel context.CancelFunc
	done   chan error
}

func newRunner(t *testing.T, dir string, j *fakeJournal, sink logs.Sink) *runner {
	t.Helper()
	r := &runner{t: t, j: j, sink: sink, dir: dir, done: make(chan error, 1)}
	r.c = New(Options{
		Sink: func(logs.Control) logs.Sink { return sink }, Journal: j,
		ControlPath: filepath.Join(dir, "control.json"), StatusPath: filepath.Join(dir, "status.json"),
		CursorPath: filepath.Join(dir, "cursor.json"), Log: discard(),
	})
	r.c.t = timing{
		tick: 5 * time.Millisecond, flush: 10 * time.Millisecond, control: 5 * time.Millisecond, status: 10 * time.Millisecond,
		pending: 30 * time.Millisecond, wait: time.Second, healthy: 50 * time.Millisecond,
		backoff: 5 * time.Millisecond, maxBack: 20 * time.Millisecond, disk: 30 * time.Millisecond,
	}
	return r
}

func (r *runner) control(c logs.Control) {
	r.t.Helper()
	if err := logs.WriteControl(filepath.Join(r.dir, "control.json"), c); err != nil {
		r.t.Fatal(err)
	}
}

func (r *runner) run() {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	go func() { r.done <- r.c.Run(ctx) }()
	r.t.Cleanup(r.stop)
}

func (r *runner) stop() {
	if r.cancel == nil {
		return
	}
	r.cancel()
	r.cancel = nil
	select {
	case <-r.done:
	case <-time.After(10 * time.Second):
		r.t.Error("Run did not return")
	}
}

func (r *runner) status() logs.Status {
	s, _ := logs.ReadStatus(filepath.Join(r.dir, "status.json"))
	return s
}

func (r *runner) file(name string) string {
	b, _ := os.ReadFile(filepath.Join(r.dir, name))
	return string(b)
}

func (r *runner) has(ref string, stream logs.Stream, msg string) func() bool {
	return func() bool {
		for _, rec := range r.sink.(interface{ Records(string) []logs.Record }).Records(ref) {
			if rec.Stream == stream && strings.Contains(rec.Message, msg) {
				return true
			}
		}
		return false
	}
}

func authLine(cursor string, at time.Time, msg string) string {
	return line(cursor, at, authUnit(refA), `{"level":"error","msg":"`+msg+`"}`) + "\n"
}

// A control file that an earlier daemon left is not followed on. After a rollback and a later
// upgrade it still says that the pooler writes JSON since long ago, and the pooler's lines of the
// text period, which a client can write as it likes, are later than that.
func TestStaleControlFileIsNotFollowedOn(t *testing.T) {
	now := time.Now()
	forged := line("f1", now.Add(-24*time.Hour), poolerUnit, poolerLine(refB, "error", "")) + "\n"
	j := &fakeJournal{follows: []follow{{out: forged + authLine("f2", now.Add(-23*time.Hour), "real")}}}
	sink := logtest.New()
	r := newRunner(t, t.TempDir(), j, sink)
	stale := logs.Control{Generated: now.Add(-72 * time.Hour), Enabled: true, NodeID: "n1", Refs: []string{refA, refB}, PoolerJSON: true, PoolerJSONSince: now.Add(-96 * time.Hour)}
	r.control(stale)
	r.run()
	waitFor(t, "the reason", func() bool { return strings.Contains(r.status().Reason, "renew") })
	time.Sleep(100 * time.Millisecond)
	if len(j.starts())+len(j.reads()) != 0 || r.status().Following {
		t.Fatalf("followed a control file that nothing renewed: %v", j.starts())
	}

	// The daemon of now: its pooler started again after the text period.
	fresh := stale
	fresh.Generated, fresh.PoolerJSONSince = now, now
	r.control(fresh)
	waitFor(t, "the real line", r.has(refA, logs.Auth, "real"))
	waitFor(t, "the cursor", func() bool { return strings.Contains(r.file("cursor.json"), `"f2"`) })
	if rs := sink.Records(refB); len(rs) != 0 {
		t.Fatalf("a line of the text period was stored: %+v", rs)
	}
}

// With no control file at the start, the first one that appears is the daemon's.
func TestFirstControlFileIsFollowedOn(t *testing.T) {
	j := &fakeJournal{follows: []follow{{out: authLine("a1", time.Now(), "one")}}}
	r := newRunner(t, t.TempDir(), j, logtest.New())
	r.run()
	waitFor(t, "the wait", func() bool { return strings.Contains(r.status().Reason, "waiting for the daemon's control file") })
	r.control(logs.Control{Generated: time.Now(), Enabled: true, Refs: []string{refA}})
	waitFor(t, "the line", r.has(refA, logs.Auth, "one"))
}

// The follow starts now, and what lies behind it is read beside it: a line written now does not
// wait for the retention's worth of older ones.
func TestFollowDoesNotWaitForTheBacklog(t *testing.T) {
	now := time.Now()
	j := &fakeJournal{
		follows:    []follow{{out: authLine("l1", now, "live")}},
		backFollow: []follow{{out: authLine("b1", now.Add(-20*24*time.Hour), "old"), hold: true}}, // stays open: not read to the end
	}
	sink := logtest.New()
	dir := t.TempDir()
	r := newRunner(t, dir, j, sink)
	r.control(logs.Control{Generated: now, Enabled: true, Refs: []string{refA}, RetentionSeconds: 28 * 24 * 3600})
	r.c.live = true
	r.run()
	waitFor(t, "the live line", r.has(refA, logs.Auth, "live"))
	waitFor(t, "the old line", r.has(refA, logs.Auth, "old"))
	waitFor(t, "a healthy follow", func() bool { return r.status().Following })

	starts, reads := j.starts(), j.reads()
	if len(starts) != 1 || len(reads) != 1 {
		t.Fatalf("starts %v, reads %v", starts, reads)
	}
	if !strings.HasPrefix(starts[0][len(starts[0])-2], "--since=@") || !slices.Contains(starts[0], "--follow") {
		t.Errorf("follow %v", starts[0])
	}
	since := func(args []string) time.Duration {
		var sec int64
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "--since=@"); ok {
				sec = atoi(t, v)
			}
		}
		return time.Since(time.Unix(sec, 0))
	}
	if d := since(starts[0]); d < 0 || d > time.Minute {
		t.Errorf("the follow starts %v ago", d)
	}
	if slices.Contains(reads[0], "--follow") {
		t.Errorf("the backlog follows: %v", reads[0])
	}
	if d := since(reads[0]); d < 27*24*time.Hour || d > 29*24*time.Hour {
		t.Errorf("the backlog starts %v ago", d)
	}
	// Its place is kept apart from the follow's.
	waitFor(t, "the backlog's place", func() bool { return strings.Contains(r.file("backlog.json"), `"b1"`) })
	waitFor(t, "the follow's place", func() bool { return strings.Contains(r.file("cursor.json"), `"l1"`) })
	r.stop()
	if !strings.Contains(r.file("backlog.json"), `"until"`) {
		t.Errorf("backlog.json %q", r.file("backlog.json"))
	}

	// A restart goes on from there, and the backlog ends where it was cut, so that a follow
	// already started does not read it twice.
	var until time.Time
	if c, ok := (&Collector{o: r.c.o}).readCursor(filepath.Join(dir, "backlog.json")); ok {
		until = c.Until
	}
	j2 := &fakeJournal{
		follows:    []follow{{}},
		backFollow: []follow{{out: authLine("b2", now.Add(-19*24*time.Hour), "older") + authLine("b3", until.Add(10*time.Second), "end")}},
	}
	r2 := newRunner(t, dir, j2, sink)
	r2.control(logs.Control{Generated: time.Now(), Enabled: true, Refs: []string{refA}, RetentionSeconds: 28 * 24 * 3600})
	r2.c.live = true
	r2.run()
	waitFor(t, "the rest of the backlog", r2.has(refA, logs.Auth, "older"))
	waitFor(t, "the backlog's file to go", func() bool { return r2.file("backlog.json") == "" })
	if reads := j2.reads(); len(reads) != 1 || !slices.Contains(reads[0], "--after-cursor=b1") {
		t.Errorf("reads %v", reads)
	}
	if starts := j2.starts(); len(starts) != 1 || !slices.Contains(starts[0], "--after-cursor=l1") {
		t.Errorf("starts %v", starts)
	}
}

func atoi(t *testing.T, s string) int64 {
	t.Helper()
	var n int64
	for _, c := range s {
		if c < '0' || c > '9' {
			t.Fatalf("not a number: %q", s)
		}
		n = n*10 + int64(c-'0')
	}
	return n
}

// A follow that starts after a long pause leaves the pause to the backlog, and joins what was
// left of an earlier one.
func TestLongPauseJoinsTheBacklog(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	j := &fakeJournal{backFollow: []follow{{hold: true}}}
	r := newRunner(t, dir, j, logtest.New())
	save := func(name string, c cursorFile) {
		t.Helper()
		c.V = cursorVersion
		if err := writeFile(filepath.Join(dir, name), c); err != nil {
			t.Fatal(err)
		}
	}
	save("cursor.json", cursorFile{position: position{"x", now.Add(-3 * time.Hour)}})
	save("backlog.json", cursorFile{position: position{"b1", now.Add(-20 * 24 * time.Hour)}, Until: now.Add(-4 * time.Hour)})
	r.control(logs.Control{Generated: now, Enabled: true, Refs: []string{refA}, RetentionSeconds: 28 * 24 * 3600})
	r.c.live = true
	r.run()
	waitFor(t, "the backlog's read", func() bool { return len(j.reads()) == 1 })
	if reads := j.reads(); !slices.Contains(reads[0], "--after-cursor=b1") {
		t.Errorf("the backlog does not go on from where it was: %v", reads[0])
	}
	var got cursorFile
	got, ok := (&Collector{o: r.c.o}).readCursor(filepath.Join(dir, "backlog.json"))
	if !ok || got.Cursor != "b1" || got.Until.Before(now.Add(-time.Minute)) {
		t.Errorf("the backlog is %+v, want from b1 to now", got)
	}
	waitFor(t, "the follow", func() bool { return len(j.starts()) == 1 })
	if starts := j.starts(); len(starts[0]) == 0 || slices.ContainsFunc(starts[0], func(a string) bool { return strings.HasPrefix(a, "--after-cursor") }) {
		t.Errorf("the follow starts from the old cursor: %v", starts[0])
	}
}

// The entries of the backlog that began before its end are written whole; later ones are the
// follow's.
func TestBacklogEndsWithTheEntriesItBegan(t *testing.T) {
	f := newFixture(t)
	f.c.until = epoch.Add(50 * time.Millisecond)
	f.feed(pgUnit(refA), "[local] 2026-12-08 17:00:00.000 UTC [1] u@d ERROR:  before") // at +1 ms
	f.n = 60                                                                           // the next lines are at +61 ms: after the end
	f.feed(pgUnit(refB), "[local] 2026-12-08 17:00:00.000 UTC [2] u@d ERROR:  after")  // the follow's
	if err := f.c.finish(); err != errCaughtUp {
		t.Fatal(err)
	}
	if len(f.records(refA, logs.Postgres)) != 1 || len(f.records(refB, logs.Postgres)) != 0 {
		t.Errorf("%v %v", f.records(refA, logs.Postgres), f.records(refB, logs.Postgres))
	}
}

// diskSink is a writer for which the disk fills: it loses what it is given while drop is set.
type diskSink struct {
	*logtest.Store
	drop, full atomic.Bool
	lost       atomic.Int64
}

func (s *diskSink) Append(ref string, r logs.Record) {
	if s.drop.Load() {
		s.lost.Add(1)
		return
	}
	s.Store.Append(ref, r)
}
func (s *diskSink) Lost() int64 { return s.lost.Load() }
func (s *diskSink) Full() bool  { return s.full.Load() }

// A record that the writer could not keep is read again: the cursor does not pass its line, the
// status says why, and the follow starts again from the cursor when there is room.
func TestLostRecordsAreReadAgain(t *testing.T) {
	now := time.Now()
	more := make(chan string, 1)
	j := &fakeJournal{follows: []follow{
		{out: authLine("l1", now, "one"), more: more},
		{out: authLine("l2", now.Add(time.Second), "two")},
	}}
	sink := &diskSink{Store: logtest.New()}
	r := newRunner(t, t.TempDir(), j, sink)
	r.control(logs.Control{Generated: now, Enabled: true, Refs: []string{refA}})
	r.c.live = true
	r.run()
	waitFor(t, "the first line", r.has(refA, logs.Auth, "one"))
	waitFor(t, "its place", func() bool { return strings.Contains(r.file("cursor.json"), `"l1"`) })

	sink.drop.Store(true)
	more <- authLine("l2", now.Add(time.Second), "two")
	waitFor(t, "the reason", func() bool { s := r.status(); return !s.Following && s.Reason == whyDiskFull })
	if strings.Contains(r.file("cursor.json"), `"l2"`) {
		t.Fatalf("the cursor passed a line that was lost: %s", r.file("cursor.json"))
	}

	// The disk is full as long as the writer says so.
	sink.drop.Store(false)
	sink.full.Store(true)
	time.Sleep(100 * time.Millisecond)
	if len(j.starts()) != 1 || r.status().Following {
		t.Fatalf("followed on a full disk: %v", j.starts())
	}
	sink.full.Store(false)
	waitFor(t, "the line again", r.has(refA, logs.Auth, "two"))
	if starts := j.starts(); len(starts) != 2 || !slices.Contains(starts[1], "--after-cursor=l1") {
		t.Errorf("starts %v", starts)
	}
	if n := len(sink.Records(refA)); n != 2 {
		t.Errorf("%d records: %+v", n, sink.Records(refA))
	}
}

func writeFile(path string, v any) error { return fsutil.WriteJSON(path, v, 0o640, fsutil.Options{}) }
