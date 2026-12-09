package store

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/logs"
)

const (
	refA = "aaaaaaaaaaaaaaaaaaaa"
	refB = "bbbbbbbbbbbbbbbbbbbb"
)

var (
	base    = time.Date(2026, 12, 8, 12, 30, 0, 0, time.UTC)
	gateway = []logs.Stream{logs.Edge, logs.FunctionEdge, logs.Realtime}
	journal = []logs.Stream{logs.Postgres, logs.Auth, logs.PostgREST, logs.Storage, logs.Supavisor}
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func open(t *testing.T, o Options) *Store {
	t.Helper()
	if o.Root == "" {
		o.Root = filepath.Join(t.TempDir(), "gateway")
	}
	if o.Streams == nil {
		o.Streams = gateway
	}
	if o.Free == nil {
		o.Free = func(string) (uint64, uint64, error) { return 1 << 40, 1 << 41, nil }
	}
	if o.Now == nil {
		o.Now = func() time.Time { return base }
	}
	o.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := Open(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

var tail uint64

func rec(stream logs.Stream, at time.Time, msg string) logs.Record {
	tail++
	return logs.Record{Time: at.UnixMicro(), ID: logs.NewID(at, tail), Stream: stream, Severity: logs.Info, Message: msg}
}

type collect struct {
	recs []logs.Record
	cont func(time.Time) bool
	err  error
}

func (c *collect) Visit(r *logs.Record) error { c.recs = append(c.recs, *r); return c.err }
func (c *collect) Continue(t time.Time) bool  { return c.cont == nil || c.cont(t) }

func scan(t *testing.T, src logs.Source, q logs.Scan) ([]logs.Record, logs.ScanStats) {
	t.Helper()
	c := &collect{}
	st, err := src.Scan(context.Background(), q, c)
	if err != nil {
		t.Fatal(err)
	}
	return c.recs, st
}

func count(recs []logs.Record, stream logs.Stream) (n int) {
	for _, r := range recs {
		if r.Stream == stream {
			n++
		}
	}
	return n
}

func diskSize(t *testing.T, dir string) (n int64) {
	t.Helper()
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		n += fi.Size()
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return n
}

// allocated is what the files below dir take of the disk, as the caps count it: whole blocks.
func allocated(t *testing.T, dir string) (n int64) {
	t.Helper()
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		n += onDisk(fi.Size())
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return n
}

func segments(t *testing.T, root, ref string, stream logs.Stream) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(root, ref, string(stream), "*"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range m {
		m[i] = filepath.Base(m[i])
	}
	return m
}

func TestRoundTripAndLayout(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	s := open(t, Options{})
	r := rec(logs.Edge, base, "")
	r.Attrs = map[string]string{"request.method": "GET", "request.path": "/rest/v1/t", "request.search": "?apikey=x&a=<b>&c=1", "request.host": "h"}
	s.Append(refA, r)
	if r.Attrs["request.search"] != "?apikey=x&a=<b>&c=1" {
		t.Fatal("the caller's attributes were changed")
	}
	s.Append(refA, rec(logs.FunctionEdge, base.Add(time.Hour), "later"))
	s.Append(refB, rec(logs.Edge, base, "other"))

	src := OpenReader(s.Flush, s.o.Root, filepath.Join(t.TempDir(), "absent"))
	var order []time.Time
	c := &collect{cont: func(at time.Time) bool { order = append(order, at); return true }}
	st, err := src.Scan(context.Background(), logs.Scan{Ref: refA}, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.recs) != 2 || st.Records != 2 || st.Truncated || c.recs[0].Message != "later" {
		t.Fatalf("got %+v %+v", c.recs, st)
	}
	if want := []time.Time{base.Add(30 * time.Minute), base.Add(-30 * time.Minute)}; !slices.EqualFunc(order, want, time.Time.Equal) {
		t.Errorf("continue %v", order)
	}
	got := c.recs[1]
	if got.Stream != logs.Edge || got.Attrs["request.search"] != "?apikey=REDACTED&a=<b>&c=1" || got.Message == "" || got.Attrs["request.url"] == "" {
		t.Errorf("not redacted or hydrated: %+v", got)
	}

	path := filepath.Join(s.o.Root, refA, "edge_logs", "2026120812-0.jsonl")
	for p, mode := range map[string]os.FileMode{path: 0o640, filepath.Dir(path): 0o750, filepath.Dir(filepath.Dir(path)): 0o750, s.o.Root: 0o750} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != mode {
			t.Errorf("%s: mode %v, want %v", p, fi.Mode().Perm(), mode)
		}
	}
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), `\u003c`) {
		t.Errorf("HTML escaping is on: %s", b)
	}

	// From is inclusive, To exclusive; a stop ends the scan without truncation.
	got2, _ := scan(t, src, logs.Scan{Ref: refA, From: base, To: base.Add(time.Hour)})
	if len(got2) != 1 {
		t.Errorf("range: %d", len(got2))
	}
	c = &collect{cont: func(time.Time) bool { return false }}
	if st, err = src.Scan(context.Background(), logs.Scan{Ref: refA}, c); err != nil || len(c.recs) != 1 || st.Truncated {
		t.Errorf("stop: %d %+v %v", len(c.recs), st, err)
	}
	boom := errors.New("boom")
	if _, err = src.Scan(context.Background(), logs.Scan{Ref: refA}, &collect{err: boom}); !errors.Is(err, boom) {
		t.Errorf("visitor error: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = src.Scan(ctx, logs.Scan{Ref: refA}, &collect{}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}

	present, err := src.Present(context.Background(), refA, time.Time{}, time.Time{})
	if err != nil || !slices.Equal(present, []logs.Stream{logs.Edge, logs.FunctionEdge}) {
		t.Errorf("present %v %v", present, err)
	}
	present, err = src.Present(context.Background(), refA, base.Add(time.Minute), time.Time{})
	if err != nil || !slices.Equal(present, []logs.Stream{logs.FunctionEdge}) {
		t.Errorf("present after: %v %v", present, err)
	}
}

func TestBounds(t *testing.T) {
	s := open(t, Options{})
	for h := range 3 {
		for range 4 {
			s.Append(refA, rec(logs.Edge, base.Add(time.Duration(-h)*time.Hour), "x"))
		}
	}
	src := OpenReader(s.Flush, s.o.Root)
	recs, st := scan(t, src, logs.Scan{Ref: refA, MaxRecords: 6})
	if len(recs) != 6 || !st.Truncated || !st.Horizon.Equal(base.Truncate(time.Hour)) {
		t.Errorf("records: %d %+v", len(recs), st)
	}
	_, all := scan(t, src, logs.Scan{Ref: refA})
	recs, st = scan(t, src, logs.Scan{Ref: refA, MaxBytes: all.Bytes - 1})
	if len(recs) != 11 || !st.Truncated {
		t.Errorf("bytes: %d %+v", len(recs), st)
	}
	recs, st = scan(t, src, logs.Scan{Ref: refA, MaxRecords: 12, MaxBytes: all.Bytes})
	if len(recs) != 12 || st.Truncated {
		t.Errorf("exact fit: %d %+v", len(recs), st)
	}
}

func TestFieldCapAndSecretAcrossIt(t *testing.T) {
	s := open(t, Options{Streams: journal})
	key := "sb_secret_" + strings.Repeat("k", 40)
	jwt := "eyJhbGciOiJIUzI1NiJ9." + strings.Repeat("p", 60) + "." + strings.Repeat("s", 40)
	r := rec(logs.Auth, base, strings.Repeat("a ", (fieldMax-20)/2)+key+" tail "+strings.Repeat("b", 100))
	r.Attrs = map[string]string{"error": strings.Repeat("a ", (fieldMax-30)/2) + jwt + strings.Repeat(" z", 100)}
	s.Append(refA, r)
	recs, _ := scan(t, OpenReader(s.Flush, s.o.Root), logs.Scan{Ref: refA})
	if len(recs) != 1 {
		t.Fatal(len(recs))
	}
	for _, v := range []string{recs[0].Message, recs[0].Attrs["error"]} {
		if len(v) > fieldMax || strings.Contains(v, "kkkk") || strings.Contains(v, "ssss") || strings.Contains(v, "pppp") || strings.Contains(v, "eyJ") {
			t.Errorf("len %d, end %q", len(v), v[len(v)-60:])
		}
	}
}

// fill appends about n bytes of one stream within one hour.
func fill(s *Store, ref string, stream logs.Stream, at time.Time, n int) {
	msg := strings.Repeat("x ", 7<<10)
	for done := 0; done < n; done += len(msg) {
		s.Append(ref, rec(stream, at, msg))
	}
}

func TestFloodLeavesQuietStreams(t *testing.T) {
	const limit = 32 << 20
	s := open(t, Options{MaxProjectBytes: limit, MaxTotalBytes: 1 << 30})
	// The quiet streams are older than the flood, which a plain oldest-first rule would take.
	for range 10 {
		s.Append(refA, rec(logs.Realtime, base.Add(-48*time.Hour), "quiet"))
		s.Append(refA, rec(logs.FunctionEdge, base.Add(-24*time.Hour), "quiet"))
	}
	fill(s, refA, logs.Edge, base, 100<<20)
	s.Flush("")
	if got := diskSize(t, s.o.Root); got > limit+segmentMax {
		t.Errorf("size %d over the cap", got)
	}
	for _, name := range segments(t, s.o.Root, refA, logs.Edge) {
		if fi, _ := os.Stat(filepath.Join(s.o.Root, refA, "edge_logs", name)); fi.Size() > segmentMax {
			t.Errorf("%s: %d bytes", name, fi.Size())
		}
	}
	recs, _ := scan(t, OpenReader(s.Flush, s.o.Root), logs.Scan{Ref: refA})
	if count(recs, logs.Realtime) != 10 || count(recs, logs.FunctionEdge) != 10 || count(recs, logs.Edge) == 0 {
		t.Errorf("realtime %d, functions %d, edge %d", count(recs, logs.Realtime), count(recs, logs.FunctionEdge), count(recs, logs.Edge))
	}
	if s.total != allocated(t, s.o.Root) {
		t.Errorf("accounted %d, on disk %d", s.total, allocated(t, s.o.Root))
	}
}

func TestCapHoldsAtSegmentOpen(t *testing.T) {
	const limit = 20 << 20
	s := open(t, Options{MaxProjectBytes: limit})
	for h := range 8 {
		fill(s, refA, logs.Edge, base.Add(time.Duration(h-8)*time.Hour), 5<<20)
	}
	s.Append(refA, rec(logs.Edge, base, "opens a segment"))
	s.Flush("")
	if got := diskSize(t, s.o.Root); got > limit+1024 {
		t.Errorf("size %d after opening a segment", got)
	}
	// The oldest went first.
	names := segments(t, s.o.Root, refA, logs.Edge)
	if len(names) == 0 || names[len(names)-1] != "2026120812-0.jsonl" || slices.Contains(names, "2026120804-0.jsonl") {
		t.Errorf("segments %v", names)
	}

	// A writer that starts again counts what is there.
	s.Close()
	s2 := open(t, Options{Root: s.o.Root, MaxProjectBytes: limit / 2})
	if s2.total != allocated(t, s.o.Root) {
		t.Fatalf("loaded %d", s2.total)
	}
	s2.Append(refA, rec(logs.Edge, base.Add(time.Hour), "x"))
	s2.Flush("")
	if got := diskSize(t, s.o.Root); got > limit/2+1024 {
		t.Errorf("size %d after a lower cap", got)
	}
}

func TestTotalCapAndClasses(t *testing.T) {
	dir := t.TempDir()
	g := open(t, Options{Root: filepath.Join(dir, "gateway"), MaxTotalBytes: 24 << 20})
	j := open(t, Options{Root: filepath.Join(dir, "journal"), Streams: journal, MaxTotalBytes: 24 << 20})
	j.Append(refA, rec(logs.Postgres, base.Add(-72*time.Hour), "kept"))
	g.Append(refB, rec(logs.Edge, base.Add(-72*time.Hour), "quiet project"))
	for h := range 6 {
		fill(g, refA, logs.Edge, base.Add(time.Duration(h-6)*time.Hour), 9<<20)
	}
	g.Flush("")
	if got := diskSize(t, g.o.Root); got > 24<<20+segmentMax {
		t.Errorf("gateway %d", got)
	}
	src := OpenReader(func(ref string) { g.Flush(ref); j.Flush(ref) }, g.o.Root, j.o.Root)
	if recs, _ := scan(t, src, logs.Scan{Ref: refA, Streams: []logs.Stream{logs.Postgres}}); len(recs) != 1 {
		t.Errorf("journal rows %d", len(recs))
	}
	if recs, _ := scan(t, src, logs.Scan{Ref: refB}); len(recs) != 1 {
		t.Errorf("the quiet project has %d rows", len(recs))
	}
	// Each writer takes only its streams.
	g.Append(refA, rec(logs.Postgres, base, "no"))
	if g.Dropped() != 1 {
		t.Errorf("dropped %d", g.Dropped())
	}
}

func TestManyProjectsAndOpenFiles(t *testing.T) {
	s := open(t, Options{})
	var refs []string
	for i := range maxOpen + 10 {
		refs = append(refs, strings.Repeat("a", 18)+string(rune('a'+i/26))+string(rune('a'+i%26)))
	}
	for range 3 {
		for _, ref := range refs {
			s.Append(ref, rec(logs.Edge, base, "x"))
		}
	}
	if len(s.open) > maxOpen {
		t.Errorf("%d files open", len(s.open))
	}
	src := OpenReader(s.Flush, s.o.Root)
	for _, ref := range refs {
		if recs, _ := scan(t, src, logs.Scan{Ref: ref}); len(recs) != 3 {
			t.Fatalf("%s: %d", ref, len(recs))
		}
	}
}

func TestRetention(t *testing.T) {
	c := &clock{t: base}
	s := open(t, Options{Retention: 24 * time.Hour, Now: c.now})
	s.Append(refA, rec(logs.Edge, base.Add(-26*time.Hour), "old"))
	s.Append(refA, rec(logs.Edge, base.Add(-24*time.Hour), "its hour still overlaps"))
	s.Append(refA, rec(logs.Realtime, base.Add(-30*time.Hour), "old"))
	s.prune()
	s.Flush("")
	if got := segments(t, s.o.Root, refA, logs.Edge); !slices.Equal(got, []string{"2026120712-0.jsonl"}) {
		t.Errorf("segments %v", got)
	}
	if _, err := os.Stat(filepath.Join(s.o.Root, refA, "realtime_logs")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("empty stream directory stayed: %v", err)
	}
	c.set(base.Add(48 * time.Hour))
	s.prune()
	if _, err := os.Stat(filepath.Join(s.o.Root, refA)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("empty project directory stayed: %v", err)
	}
	if s.total != 0 {
		t.Errorf("total %d", s.total)
	}
	s.Append(refA, rec(logs.Edge, c.now(), "again"))
	if s.Dropped() != 0 {
		t.Error("cannot write after its directory was removed")
	}
	s.SetLimits(time.Hour, 0, 0)
	c.set(base.Add(96 * time.Hour))
	s.prune()
	if s.total != 0 {
		t.Errorf("after SetLimits: %d", s.total)
	}
}

func TestSweeper(t *testing.T) {
	c := &clock{t: time.Now()}
	var ok, keepB bool
	s := open(t, Options{Now: c.now, Keep: func(ref string) (bool, bool) { return ref == refB && keepB, ok }})
	s.Append(refA, rec(logs.Edge, base, "a"))
	s.Append(refB, rec(logs.Edge, base, "b"))
	s.Flush("")
	// Not a project: the journal root holds the collector's own files.
	if err := os.WriteFile(filepath.Join(s.o.Root, "status.json"), []byte("{}"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.o.Root, "lost+found"), 0o750); err != nil {
		t.Fatal(err)
	}
	exists := func(name string) bool { _, err := os.Stat(filepath.Join(s.o.Root, name)); return err == nil }

	c.set(time.Now().Add(2 * time.Hour))
	keepB = true
	s.sweep() // the registry could not be read
	if !exists(refA) || !exists(refB) {
		t.Fatal("swept without a registry")
	}
	ok = true
	c.set(time.Now().Add(30 * time.Minute))
	s.sweep() // written too recently
	if !exists(refA) {
		t.Fatal("swept a directory just written to")
	}
	c.set(time.Now().Add(2 * time.Hour))
	s.sweep()
	if exists(refA) || !exists(refB) || !exists("status.json") || !exists("lost+found") {
		t.Fatal("swept the wrong things")
	}
	if s.total != allocated(t, filepath.Join(s.o.Root, refB)) {
		t.Errorf("total %d", s.total)
	}
	s.Append(refA, rec(logs.Edge, base, "a")) // its open file went with the directory
	s.Flush("")
	if !exists(filepath.Join(refA, "edge_logs", "2026120812-0.jsonl")) {
		t.Error("cannot write after a sweep")
	}
}

func TestTornLineAndDuplicates(t *testing.T) {
	s := open(t, Options{})
	r := rec(logs.Edge, base, "one")
	s.Append(refA, r)
	s.Close()
	path := filepath.Join(s.o.Root, refA, "edge_logs", "2026120812-0.jsonl")
	appendFile := func(text string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(text); err != nil {
			t.Fatal(err)
		}
	}
	outside, _ := json.Marshal(rec(logs.Edge, base.Add(5*time.Hour), "not of this hour"))
	appendFile("not json\n" + string(outside) + "\n" + strings.Repeat("y", lineMax+10) + "\n" + `{"t":` + "17")
	src := OpenReader(nil, s.o.Root)
	if recs, _ := scan(t, src, logs.Scan{Ref: refA}); len(recs) != 1 || recs[0].Message != "one" {
		t.Fatalf("with a torn line: %+v", recs)
	}

	s2 := open(t, Options{Root: s.o.Root})
	s2.Append(refA, r) // replayed
	s2.Append(refA, rec(logs.Edge, base, "two"))
	s2.Flush(refA)
	recs, _ := scan(t, src, logs.Scan{Ref: refA})
	if len(recs) != 2 {
		t.Fatalf("after a restart: %+v", recs)
	}
}

// Below the floor the oldest segments make room, and the newest records are still kept.
func TestDiskFloor(t *testing.T) {
	var free, total uint64 = 100 << 30, 100 << 30
	clk := &clock{t: base}
	s := open(t, Options{Now: clk.now, Free: func(string) (uint64, uint64, error) { return free, total, nil }})
	for h := range 20 {
		fill(s, refA, logs.Edge, base.Add(time.Duration(h-20)*time.Hour), 5<<20)
	}
	s.Append(refA, rec(logs.Edge, base, "before"))
	before := s.total
	if before <= lowKeep {
		t.Fatalf("only %d stored", before)
	}

	// 1 MiB under the floor: that much and lowRoom more goes, from the old end.
	free = 5<<30 - 1<<20
	s.Append(refA, rec(logs.Edge, base, "newest"))
	s.Flush("")
	if s.Dropped() != 1 || s.total > before-lowRoom+segmentMax || s.total < lowKeep-lowRoom {
		t.Fatalf("dropped %d (the disk still reads as low), holds %d of %d", s.Dropped(), s.total, before)
	}
	if names := segments(t, s.o.Root, refA, logs.Edge); slices.Contains(names, "2026120716-0.jsonl") || !slices.Contains(names, "2026120812-0.jsonl") {
		t.Errorf("segments %v", names)
	}
	// Another round, after a while, brings the class under lowKeep; it then takes new records.
	for range 5 {
		clk.set(clk.now().Add(evictEvery))
		s.Append(refA, rec(logs.Edge, base, "newest"))
	}
	if s.total > lowKeep || s.Full() {
		t.Fatalf("holds %d, full %v", s.total, s.Full())
	}
	lost := s.Lost()
	s.Append(refA, rec(logs.Edge, base, "kept on a full disk"))
	recs, _ := scan(t, OpenReader(s.Flush, s.o.Root), logs.Scan{Ref: refA, From: base})
	if s.Lost() != lost || !slices.ContainsFunc(recs, func(r logs.Record) bool { return r.Message == "kept on a full disk" }) {
		t.Fatalf("lost %d then %d, %d records", lost, s.Lost(), len(recs))
	}
	if s.total != allocated(t, s.o.Root) {
		t.Errorf("accounted %d, on disk %d", s.total, allocated(t, s.o.Root))
	}

	// What it writes of the reserve is bounded: with nothing left to delete, records are lost and
	// it says so.
	fill(s, refA, logs.Edge, base, 2*lowKeep)
	if s.total > lowKeep+segmentMax {
		t.Errorf("holds %d on a full disk", s.total)
	}
	fill(s, refB, logs.FunctionEdge, base, 2*lowKeep)
	if s.Lost() == lost || s.Lost() != s.Dropped() || !s.Dropping() {
		t.Errorf("lost %d, dropped %d, dropping %v", s.Lost(), s.Dropped(), s.Dropping())
	}
	if s.total > lowKeep+segmentMax {
		t.Errorf("holds %d on a full disk", s.total)
	}
	free = 100 << 30
	clk.set(clk.now().Add(lostFor))
	if s.Full() || s.Dropping() {
		t.Error("still full with room")
	}
}

// A small class on a full disk loses nothing of its own history to start with.
func TestDiskFloorKeepsASmallClass(t *testing.T) {
	var free uint64 = 100 << 30
	s := open(t, Options{Free: func(string) (uint64, uint64, error) { return free, 100 << 30, nil }})
	s.Append(refA, rec(logs.Edge, base.Add(-48*time.Hour), "old"))
	free = 4 << 30 // under 5%
	s.Append(refA, rec(logs.Edge, base, "new"))
	if recs, _ := scan(t, OpenReader(s.Flush, s.o.Root), logs.Scan{Ref: refA}); len(recs) != 2 || s.Dropped() != 0 {
		t.Fatalf("%d records, %d dropped", len(recs), s.Dropped())
	}
}

// A file takes a block however little it holds, and the caps count that.
func TestCapsCountBlocks(t *testing.T) {
	s := open(t, Options{MaxTotalBytes: 10 * blockSize})
	for h := range 30 {
		s.Append(refA, rec(logs.Edge, base.Add(time.Duration(h-30)*time.Hour), "x"))
	}
	s.Flush("")
	if got := len(segments(t, s.o.Root, refA, logs.Edge)); got > 10 || s.total > 10*blockSize {
		t.Errorf("%d files, %d accounted", got, s.total)
	}
}

// Appends in turn to many series do not close and open a file each time.
func TestSeriesStayOpen(t *testing.T) {
	s := open(t, Options{})
	const n = 200
	for range 3 {
		for i := range n {
			s.Append(strings.Repeat("a", 18)+string(rune('a'+i/26))+string(rune('a'+i%26)), rec(logs.Edge, base, "x"))
		}
	}
	if len(s.open) != n || diskSize(t, s.o.Root) != 0 {
		t.Errorf("%d files open, %d bytes already written", len(s.open), diskSize(t, s.o.Root))
	}
}

// A bound reached inside an hour keeps the newer part of it, whatever order it was written in, and
// lines outside the range cost nothing of the bounds.
func TestBoundsInsideAnHour(t *testing.T) {
	s := open(t, Options{})
	hour := base.Truncate(time.Hour)
	const n = 6000
	for i := range n {
		at := hour.Add(time.Duration((i*7919)%n) * 500 * time.Millisecond) // not in the order of time
		s.Append(refA, rec(logs.Edge, at, strings.Repeat("x", 200)))
	}
	src := OpenReader(s.Flush, s.o.Root)
	_, all := scan(t, src, logs.Scan{Ref: refA})
	if all.Records != n || all.Truncated {
		t.Fatalf("%+v", all)
	}
	for name, q := range map[string]logs.Scan{
		"records": {Ref: refA, MaxRecords: 1000},
		"bytes":   {Ref: refA, MaxBytes: all.Bytes / 6},
	} {
		recs, st := scan(t, src, q)
		if !st.Truncated || len(recs) < 900 || len(recs) > 1000 {
			t.Fatalf("%s: %d records, %+v", name, len(recs), st)
		}
		// Every record from the horizon on was visited.
		want, _ := scan(t, src, logs.Scan{Ref: refA, From: st.Horizon})
		if len(want) != len(recs) || !st.Horizon.After(hour) {
			t.Errorf("%s: %d visited, %d at or after %s", name, len(recs), len(want), st.Horizon)
		}
	}
	// A narrower range fits.
	for _, window := range []time.Duration{5 * time.Minute, time.Minute, 10 * time.Second} {
		recs, st := scan(t, src, logs.Scan{Ref: refA, From: hour.Add(10 * time.Minute), To: hour.Add(10*time.Minute + window), MaxBytes: all.Bytes / 6, MaxRecords: 1000})
		if st.Truncated || len(recs) != int(window/(500*time.Millisecond)) {
			t.Errorf("%s: %d records, %+v", window, len(recs), st)
		}
	}
}

func TestWriteErrorDrops(t *testing.T) {
	s := open(t, Options{})
	if err := os.WriteFile(filepath.Join(s.o.Root, refA), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s.Append(refA, rec(logs.Edge, base, "x"))
	if s.Dropped() != 1 || s.total != 0 {
		t.Errorf("dropped %d, total %d", s.Dropped(), s.total)
	}
	s.Close()
	s.Append(refB, rec(logs.Edge, base, "x"))
	if s.Dropped() != 2 {
		t.Error("appended after Close")
	}
}

// A write that fails when the buffer is written loses those records, counts them and leaves the
// segment usable.
func TestFailedFlush(t *testing.T) {
	s := open(t, Options{})
	s.Append(refA, rec(logs.Edge, base, "kept"))
	s.Flush("")
	s.Append(refA, rec(logs.Edge, base, "lost"))
	s.Append(refA, rec(logs.Edge, base, "lost too"))
	// A descriptor that cannot be written, as the file of a full disk cannot.
	for g, f := range s.open {
		ro, err := os.Open(s.path(g))
		if err != nil {
			t.Fatal(err)
		}
		f.f.Close()
		f.f = ro
	}
	s.Flush("")
	if s.Dropped() != 2 || len(s.open) != 0 || s.total != allocated(t, s.o.Root) {
		t.Fatalf("dropped %d, open %d, accounted %d", s.Dropped(), len(s.open), s.total)
	}
	s.Append(refA, rec(logs.Edge, base, "after"))
	recs, _ := scan(t, OpenReader(s.Flush, s.o.Root), logs.Scan{Ref: refA})
	if len(recs) != 2 || s.total != allocated(t, s.o.Root) {
		t.Errorf("%+v, accounted %d", recs, s.total)
	}
}

func TestPathSafety(t *testing.T) {
	s := open(t, Options{})
	for _, ref := range []string{"", "..", "system", "../aaaaaaaaaaaaaaaaa", "AAAAAAAAAAAAAAAAAAAA", refA + "/x"} {
		s.Append(ref, rec(logs.Edge, base, "x"))
		if _, err := OpenReader(nil, s.o.Root).Scan(context.Background(), logs.Scan{Ref: ref}, &collect{}); err == nil {
			t.Errorf("scan of %q", ref)
		}
		if _, err := OpenReader(nil, s.o.Root).Present(context.Background(), ref, time.Time{}, time.Time{}); err == nil {
			t.Errorf("present of %q", ref)
		}
	}
	s.Append(refA, rec(logs.Stream("../../etc"), base, "x"))
	if s.Dropped() != 7 || diskSize(t, s.o.Root) != 0 {
		t.Fatalf("dropped %d", s.Dropped())
	}

	// Another project's records, and a file outside, reached through links and a pipe.
	victim := filepath.Join(t.TempDir(), "victim")
	line, _ := json.Marshal(rec(logs.Edge, base, "stolen"))
	if err := os.WriteFile(victim, append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	s.Append(refB, rec(logs.Edge, base, "b"))
	s.Flush("")
	root := s.o.Root
	dir := filepath.Join(root, refA, "edge_logs")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		os.Symlink(victim, filepath.Join(dir, "2026120812-0.jsonl")),
		os.Symlink(filepath.Join("..", "..", refB, "edge_logs", "2026120812-0.jsonl"), filepath.Join(dir, "2026120812-1.jsonl")),
		syscall.Mkfifo(filepath.Join(dir, "2026120812-2.jsonl"), 0o600),
		os.Symlink(filepath.Join("..", refB, "edge_logs"), filepath.Join(root, refA, "realtime_logs")),
		os.Symlink(refB, filepath.Join(root, "cccccccccccccccccccc")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	src := OpenReader(nil, root)
	for _, ref := range []string{refA, "cccccccccccccccccccc"} {
		if recs, _ := scan(t, src, logs.Scan{Ref: ref}); len(recs) != 0 {
			t.Errorf("%s: read through a link: %+v", ref, recs)
		}
	}
	// The writer does not follow them either.
	s2 := open(t, Options{Root: root})
	s2.Append(refA, rec(logs.Edge, base, "x"))
	s2.Append(refA, rec(logs.Realtime, base, "x"))
	s2.Append("cccccccccccccccccccc", rec(logs.Edge, base, "x"))
	s2.Flush("")
	if b, _ := os.ReadFile(victim); len(b) != len(line)+1 {
		t.Error("wrote through a link")
	}
	if recs, _ := scan(t, src, logs.Scan{Ref: refB}); len(recs) != 1 {
		t.Errorf("the other project has %d rows", len(recs))
	}
}

func TestOpenRefuses(t *testing.T) {
	if _, err := Open(Options{}); err == nil {
		t.Error("no root")
	}
	if _, err := Open(Options{Root: t.TempDir(), Streams: []logs.Stream{"function_logs"}}); err == nil {
		t.Error("unknown stream")
	}
}

func TestConcurrentWritePruneAndScan(t *testing.T) {
	c := &clock{t: base}
	s := open(t, Options{Now: c.now, Retention: time.Hour, MaxProjectBytes: 32 << 10, Keep: func(string) (bool, bool) { return true, true }})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- s.Run(ctx) }()
	var wg sync.WaitGroup
	var mu sync.Mutex
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				at := base.Add(time.Duration(i%3-1) * time.Hour)
				mu.Lock()
				r := rec(gateway[w%3], at, "concurrent")
				mu.Unlock()
				s.Append(refA, r)
				if i%50 == 0 {
					s.prune()
					s.sweep()
					if _, err := OpenReader(s.Flush, s.o.Root).Scan(ctx, logs.Scan{Ref: refA}, &collect{}); err != nil {
						t.Error(err)
					}
				}
			}
		}()
	}
	wg.Wait()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
