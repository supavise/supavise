// Package collect follows the journal of the Supavise services and writes each project's lines as
// log records. It runs in `supavise logs-collect`, not in the daemon.
//
// Which project a line belongs to is decided by what the line's author cannot write: for a
// project's own units (Postgres, Auth, PostgREST) the unit name journald recorded, for the shared
// ones (Storage, the pooler) one decoded field of a JSON line that must name a registered project.
// A line that cannot be attributed so is dropped. A ref inside a message, a URL or a header never
// counts.
//
// The collector reads no config file, no registry and no project secret: what it needs is in the
// control file the daemon writes (logs.Control), which it treats as data. It follows nothing until
// the daemon has written that file since the collector started: one left by an earlier daemon can
// say of the pooler what is no longer so. It keeps its place in the journal (the cursor) only up to
// records that were flushed and kept, and a line read twice gets the same id, so that a restart
// neither loses nor duplicates rows.
//
// A follow does not start far behind: what lies between the saved place and now, at the first start
// the whole retention, is the backlog, which a second pass reads beside the follow. So new lines are
// not kept waiting for old ones.
package collect

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/supavise/supavise/internal/fsutil"
	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/redact"
	"github.com/supavise/supavise/internal/svclog"
)

// Options configures a Collector.
type Options struct {
	// Sink returns the writer for the limits of c. It is called each time the control file is
	// read, also when logs are disabled, so that old records are still pruned; nil means there
	// is no writer now. A sink with Flush(string) is flushed before the cursor is saved, and one
	// with Dropped() int64 is counted in the status.
	Sink    func(c logs.Control) logs.Sink
	Journal svclog.Journal

	ControlPath, StatusPath, CursorPath string

	Now func() time.Time
	Log *slog.Logger
}

// timing holds the intervals; tests shorten them.
type timing struct {
	tick    time.Duration // how often the loop looks at the clock
	flush   time.Duration // records are flushed and the cursor saved
	control time.Duration // the control file is read again
	status  time.Duration // the status file is written
	pending time.Duration // an idle Postgres entry is written out
	wait    time.Duration // the longest wait for a control file that knows a new project
	healthy time.Duration // a follow that ran this long is not one that keeps failing
	disk    time.Duration // the pause after records were lost for want of disk space
	backoff time.Duration // the first pause before journalctl is started again
	maxBack time.Duration
}

var defaultTiming = timing{
	tick: 250 * time.Millisecond, flush: time.Second, control: time.Second, status: 5 * time.Second,
	pending: 2 * time.Second, wait: 30 * time.Second, healthy: 10 * time.Second, disk: 10 * time.Second,
	backoff: time.Second, maxBack: 30 * time.Second,
}

const (
	// defaultBackfill is how far back a follow starts without a usable cursor when the control
	// file names no retention. With one, the follow starts the whole retention back.
	defaultBackfill = 28 * 24 * time.Hour

	// liveGap is how far behind a follow may start. One that would start further back starts now,
	// and the backlog reads what lies between.
	liveGap = 10 * time.Minute
	// backlogOverlap is how far past its end the backlog reads, so that an entry that began before
	// the end has all its lines. What both passes read has the same ids.
	backlogOverlap = 5 * time.Second
	backlogName    = "backlog.json" // beside the cursor file

	// Each stream of a project may take ratePerSecond records a second of its own time, after a
	// burst of rateBurst. The clock is the records', so that reading a backlog is not limited.
	ratePerSecond = 200
	rateBurst     = 5000
	noticeEvery   = time.Minute

	// A unit with at least unrecognizedMin lines of an unknown shape and no good one for
	// unrecognizedFor is reported.
	unrecognizedMin = 50
	unrecognizedFor = 10 * time.Minute

	cursorVersion = 1
	maxCursorFile = 8 << 10
	reasonMax     = 300

	// The reason in the status file is shown to whoever may read a project's logs. What
	// journalctl printed can name files of the host, so it goes to the collector's log only.
	whyFollowFailed = "journalctl failed; `journalctl -u supavise-logs` on the server says why"
	whyDiskFull     = "free disk space on this server is too low to store logs"
)

// position is a place in the journal: an entry's cursor and time.
type position struct {
	Cursor string    `json:"cursor"`
	Time   time.Time `json:"time"`
}

// cursorFile is the saved place of a pass. Until is set in the backlog's file: where it ends.
type cursorFile struct {
	V int `json:"v"`
	position
	Until time.Time `json:"until,omitzero"`
}

type series struct {
	ref    string
	stream logs.Stream
}

type bucket struct {
	tokens   float64
	last     time.Time // record time
	dropped  int64     // not yet told in a record
	reported time.Time // wall time of the last such record
}

type health struct {
	u        unitOf
	bad      int
	since    time.Time // wall time of the first bad line since a good one
	reported bool
}

// backlog is the running pass over the backlog, of the collector that follows.
type backlog struct {
	c      *Collector
	cancel context.CancelFunc
	done   chan struct{}
}

// Collector follows the journal. It is used by one goroutine, the one of Run; the backlog is read
// by a Collector of its own, which shares the writer.
type Collector struct {
	o Options
	t timing

	ctl     logs.Control
	haveCtl bool
	refs    map[string]bool
	sink    logs.Sink
	// gaveUp is the Generated of a control file that was waited past: the same file is not
	// waited for again.
	gaveUp time.Time

	// last is the last entry that was dealt with, saved is what the cursor file holds.
	last, saved position

	// found is the Generated of the control file that was there at the start, and live is set once
	// the daemon has written the file since.
	found *time.Time
	live  bool

	// lost is how many records the writer had lost for want of disk space when last asked. held is
	// set when it lost more: the cursor then stays where it is saved, to read those lines again.
	lost    int64
	held    bool
	retryAt time.Time

	// shared is the writer in use, for the backlog.
	shared *atomic.Pointer[logs.Sink]
	back   *backlog
	// until is set in the backlog: the pass ends there.
	until time.Time

	pg      pgState
	buckets map[series]*bucket
	units   map[string]*health

	following         bool
	reason            string
	dropped, rejected int64

	nextFlush, nextControl, nextStatus time.Time
	wroteFollowing                     bool // Following of the status file as it is now
	warned                             map[string]time.Time
}

// New returns a Collector.
func New(o Options) *Collector {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Collector{
		o: o, t: defaultTiming,
		pg: newPGState(), buckets: map[series]*bucket{}, units: map[string]*health{},
		warned: map[string]time.Time{}, shared: &atomic.Pointer[logs.Sink]{},
	}
}

var (
	// errStop ends a follow because the control file no longer asks for one, or the disk is full.
	errStop = errors.New("logs are no longer collected")
	// errCaughtUp ends the backlog: it has read up to its end.
	errCaughtUp = errors.New("the backlog is read")
)

// Run follows until ctx ends. It returns nil: what goes wrong is reported in the status file and
// tried again.
func (c *Collector) Run(ctx context.Context) error {
	if c.o.Sink == nil || c.o.Journal == nil || c.o.ControlPath == "" || c.o.StatusPath == "" || c.o.CursorPath == "" {
		return errors.New("logs collector: incomplete options")
	}
	c.loadCursor()
	c.reason = "starting"
	backoff := c.t.backoff
	failed, rejectedCursor := false, false
	for ctx.Err() == nil {
		if c.held {
			c.rewind()
		}
		c.tick()
		if why := c.idle(); why != "" {
			c.stopped(why)
			c.sleep(ctx, c.t.tick)
			continue
		}
		c.split()
		c.startBacklog(ctx)
		healthy, delivered, usedCursor, err := c.follow(ctx, rejectedCursor, failed)
		if ctx.Err() != nil {
			break
		}
		if errors.Is(err, errStop) {
			failed = false
			continue
		}
		// journalctl refuses a cursor it cannot read and exits: start from the cursor's time.
		rejectedCursor = usedCursor && !delivered
		if healthy {
			backoff, failed = c.t.backoff, false
		} else {
			failed = true
		}
		why := "journalctl ended"
		if err != nil {
			why = whyFollowFailed
		}
		c.stopped(why)
		c.warn("follow", "logs collector: the follow of the journal ended", "err", err)
		c.sleep(ctx, backoff)
		backoff = min(2*backoff, c.t.maxBack)
	}
	c.stopBacklog()
	c.notices(c.o.Now(), true)
	c.checkpoint()
	c.stopped("the log collector stopped")
	c.writeStatus()
	return nil
}

// idle says why nothing is followed now, or "".
func (c *Collector) idle() string {
	switch {
	case !c.haveCtl:
		return "waiting for the daemon's control file"
	case !c.live:
		return "waiting for the daemon to renew its control file"
	case !c.ctl.Enabled:
		return "logs are disabled on this server"
	case c.sink == nil:
		return "cannot open the log store"
	case c.held || c.o.Now().Before(c.retryAt):
		return whyDiskFull
	}
	if f, ok := c.sink.(interface{ Full() bool }); ok && f.Full() {
		return whyDiskFull
	}
	return ""
}

func (c *Collector) stopped(why string) {
	c.following, c.reason = false, logs.Cut(why, reasonMax)
}

// sleep waits for d, ticking.
func (c *Collector) sleep(ctx context.Context, d time.Duration) {
	end := time.NewTimer(d)
	defer end.Stop()
	t := time.NewTicker(c.t.tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-end.C:
			return
		case <-t.C:
			c.tick()
		}
	}
}

// start is where the next follow begins: after the saved place, or, when that is older than the
// backfill window or journalctl refused it, at a time.
func (c *Collector) start(noCursor bool) (cursor string, since time.Time) {
	since = c.o.Now().Add(-c.window())
	if c.last.Time.Before(since) {
		return "", since
	}
	if noCursor || c.last.Cursor == "" {
		return "", c.last.Time
	}
	return c.last.Cursor, since
}

// window is how far back anything is read: what is older is not kept.
func (c *Collector) window() time.Duration {
	if r := time.Duration(c.ctl.RetentionSeconds) * time.Second; r > 0 {
		return r
	}
	return defaultBackfill
}

func (c *Collector) backlogPath() string {
	return filepath.Join(filepath.Dir(c.o.CursorPath), backlogName)
}

// split gives what lies more than liveGap behind to the backlog, so that the follow starts now. A
// backlog that was not read to its end is joined with it.
func (c *Collector) split() {
	now := c.o.Now().UTC().Round(0)
	if now.Sub(c.last.Time) <= liveGap {
		return
	}
	c.stopBacklog() // so that its file says how far it came
	from := c.last
	if floor := now.Add(-c.window()); from.Time.Before(floor) {
		from = position{Time: floor}
	}
	path := c.backlogPath()
	if old, ok := c.readCursor(path); ok && old.Time.Before(from.Time) {
		from = old.position
	}
	if err := fsutil.WriteJSON(path, cursorFile{V: cursorVersion, position: from, Until: now}, 0o640, fsutil.Options{}); err != nil {
		c.warn("backlog", "logs collector: cannot save the backlog; the follow reads it first", "err", err)
		return
	}
	c.last = position{Time: now}
	c.rewind()
	c.checkpoint()
}

// startBacklog reads the backlog beside the follow, if there is one and nothing reads it.
func (c *Collector) startBacklog(ctx context.Context) {
	if c.back != nil {
		select {
		case <-c.back.done:
			c.stopBacklog()
		default:
			return
		}
	}
	saved, ok := c.readCursor(c.backlogPath())
	if !ok {
		return
	}
	o := c.o
	o.CursorPath = c.backlogPath()
	shared := c.shared
	o.Sink = func(logs.Control) logs.Sink {
		if s := shared.Load(); s != nil {
			return *s
		}
		return nil
	}
	b := New(o)
	b.t, b.until, b.last, b.saved = c.t, saved.Until, saved.position, saved.position
	b.setControl(c.ctl)
	b.found, b.live, b.sink, b.shared, b.lost = c.found, true, c.sink, c.shared, c.lost
	bctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	c.back = &backlog{c: b, cancel: cancel, done: done}
	go func() {
		defer close(done)
		defer b.recovered("reading the backlog")
		b.readBack(bctx)
	}()
}

// stopBacklog ends the pass over the backlog and waits for it.
func (c *Collector) stopBacklog() {
	if c.back == nil {
		return
	}
	c.back.cancel()
	<-c.back.done
	c.dropped += c.back.c.dropped
	c.rejected += c.back.c.rejected
	c.back = nil
}

// readBack reads the backlog to its end, or until ctx ends.
func (c *Collector) readBack(ctx context.Context) {
	backoff := c.t.backoff
	rejectedCursor := false
	for ctx.Err() == nil {
		if c.held {
			c.rewind()
		}
		c.tick()
		if c.idle() != "" {
			c.sleep(ctx, c.t.tick)
			continue
		}
		healthy, delivered, usedCursor, err := c.follow(ctx, rejectedCursor, false)
		switch {
		case errors.Is(err, errCaughtUp):
			if err := os.Remove(c.o.CursorPath); err != nil {
				c.warn("backlog", "logs collector: cannot remove the finished backlog", "err", err)
			}
			return
		case errors.Is(err, errStop), ctx.Err() != nil:
			continue
		}
		rejectedCursor = usedCursor && !delivered
		if healthy {
			backoff = c.t.backoff
		}
		c.warn("backlog", "logs collector: reading the older journal ended early", "err", err)
		c.sleep(ctx, backoff)
		backoff = min(2*backoff, c.t.maxBack)
	}
	c.notices(c.o.Now(), true)
	c.checkpoint()
}

// finish ends the backlog: it writes the entries that still wait and began before its end; the
// later ones are the follow's. It is errStop when a record was lost, to read from there again.
func (c *Collector) finish() error {
	for len(c.pg.order) > 0 {
		if p := c.pg.order[0]; p.at.Before(c.until) {
			c.pgEmit(p)
		} else {
			c.pg.remove(p)
		}
	}
	c.notices(c.o.Now(), true)
	c.checkpoint()
	if c.held {
		return errStop
	}
	return errCaughtUp
}

// follow runs one journalctl until it ends, ctx ends or the control file says to stop; of the
// backlog, also until it is read. healthy reports that it ran long enough or gave an entry,
// delivered that it gave one.
func (c *Collector) follow(ctx context.Context, noCursor, failed bool) (healthy, delivered, usedCursor bool, err error) {
	cursor, since := c.start(noCursor)
	fctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rc, err := c.o.Journal.Start(fctx, journalArgs(cursor, since, c.until.IsZero()))
	if err != nil {
		return false, false, false, err
	}
	lines := make(chan rawLine, 16)
	go func() {
		defer close(lines)
		readLines(rc, func(l rawLine) bool {
			select {
			case lines <- l:
				return true
			case <-fctx.Done():
				return false
			}
		})
		// Read on to the end, so that Close tells a failure of the program from a stop of ours.
		_, _ = io.Copy(io.Discard, rc)
	}()
	began := time.Now()
	c.following, c.reason = !failed, ""
	if failed {
		c.reason = "journalctl was started again"
	}
	t := time.NewTicker(c.t.tick)
	defer t.Stop()
	// stop ends journalctl and the reader; entries that still wait for lines are forgotten, and
	// the next follow reads them again from before their first line.
	stop := func() error {
		cancel()
		for range lines {
		}
		cerr := rc.Close()
		c.checkpoint()
		c.rewind()
		return cerr
	}
	up := func() bool { return delivered || time.Since(began) >= c.t.healthy }
	for {
		select {
		case <-ctx.Done():
			_ = stop()
			return up(), delivered, cursor != "", nil
		case <-t.C:
			if up() {
				c.following, c.reason = true, ""
			}
			c.tick()
			if c.idle() != "" {
				_ = stop()
				return up(), delivered, cursor != "", errStop
			}
		case l, ok := <-lines:
			if !ok {
				healthy = up()
				cerr := rc.Close()
				// The backlog's journalctl does not follow: one that ends well has said all.
				if !c.until.IsZero() && cerr == nil && ctx.Err() == nil {
					cerr = c.finish()
				}
				c.checkpoint()
				c.rewind()
				return healthy, delivered, cursor != "", cerr
			}
			delivered = true
			c.following, c.reason = true, ""
			if err := c.handle(ctx, l); err != nil {
				_ = stop()
				return true, delivered, cursor != "", err
			}
			if !c.until.IsZero() && !c.last.Time.Before(c.until.Add(backlogOverlap)) {
				err := c.finish()
				_ = stop()
				return true, delivered, cursor != "", err
			}
			// A busy journal must not starve the timers.
			if !c.o.Now().Before(c.nextFlush) {
				c.tick()
			}
		}
	}
}

// safe is the place from which a new follow loses nothing: before the oldest entry that still
// waits for lines, or else the last entry that was dealt with.
func (c *Collector) safe() position {
	if len(c.pg.order) > 0 {
		return c.pg.order[0].before
	}
	return c.last
}

// rewind forgets what was read past the safe place.
func (c *Collector) rewind() {
	c.last = c.safe()
	if c.last.Time.IsZero() || c.held {
		c.last = c.saved
	}
	c.held = false
	c.pg = newPGState()
	// What is read again has older times; a bucket that still has drops to tell of is kept.
	for k, b := range c.buckets {
		if b.dropped == 0 {
			delete(c.buckets, k)
		}
	}
}

// checkpoint flushes the records and then saves the cursor, unless a record was lost for want of
// disk space: its line is then read again once there is room.
func (c *Collector) checkpoint() {
	if f, ok := c.sink.(interface{ Flush(ref string) }); ok {
		f.Flush("")
	}
	if l, ok := c.sink.(interface{ Lost() int64 }); ok {
		if n := l.Lost(); n != c.lost {
			c.lost, c.held = n, true
			c.retryAt = c.o.Now().Add(c.t.disk)
		}
	}
	p := c.safe()
	if c.held || p.Time.IsZero() || p == c.saved {
		return
	}
	if err := fsutil.WriteJSON(c.o.CursorPath, cursorFile{V: cursorVersion, position: p, Until: c.until}, 0o640, fsutil.Options{}); err != nil {
		c.warn("cursor", "logs collector: cannot save the cursor", "err", err)
		return
	}
	c.saved = p
}

func (c *Collector) loadCursor() {
	if cur, ok := c.readCursor(c.o.CursorPath); ok {
		c.last, c.saved = cur.position, cur.position
	}
}

func (c *Collector) readCursor(path string) (cursorFile, bool) {
	var cur cursorFile
	f, err := os.Open(path)
	if err != nil {
		return cur, false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxCursorFile))
	if err != nil || json.Unmarshal(b, &cur) != nil || cur.V != cursorVersion {
		c.warn("cursor", "logs collector: the saved cursor cannot be read", "path", path)
		return cursorFile{}, false
	}
	return cur, true
}

// tick does what is due.
func (c *Collector) tick() {
	now := c.o.Now()
	if !now.Before(c.nextControl) {
		c.nextControl = now.Add(c.t.control)
		c.readControl()
	}
	c.pgExpire(now)
	c.notices(now, false)
	if c.until.IsZero() {
		c.checkHealth(now)
	}
	if !now.Before(c.nextFlush) {
		c.nextFlush = now.Add(c.t.flush)
		c.checkpoint()
	}
	// A change of Following is told at once, the rest at the interval. The backlog tells nothing.
	if c.until.IsZero() && (!now.Before(c.nextStatus) || c.following != c.wroteFollowing) {
		c.nextStatus = now.Add(c.t.status)
		c.writeStatus()
	}
}

// readControl reads the control file. A file that cannot be read leaves the last one in force.
func (c *Collector) readControl() {
	ctl, err := logs.ReadControl(c.o.ControlPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// Any file that appears from now on was written since the start.
		c.live = c.live || c.found == nil
	case err != nil:
		c.warn("control", "logs collector: cannot read the control file", "err", err)
	default:
		if !c.live {
			if c.found == nil {
				c.found = &ctl.Generated
			} else {
				c.live = !ctl.Generated.Equal(*c.found)
			}
		}
		c.setControl(ctl)
	}
	if c.haveCtl {
		c.sink = c.o.Sink(c.ctl)
		sink := c.sink
		c.shared.Store(&sink)
	}
}

func (c *Collector) setControl(ctl logs.Control) {
	c.ctl, c.haveCtl = ctl, true
	c.refs = make(map[string]bool, len(ctl.Refs))
	for _, r := range ctl.Refs {
		c.refs[r] = true
	}
}

func (c *Collector) writeStatus() {
	st := logs.Status{
		Updated: c.o.Now().UTC(), Following: c.following, Reason: c.reason,
		Dropped: c.dropped, Rejected: c.rejected,
	}
	if d, ok := c.sink.(interface{ Dropped() int64 }); ok {
		st.Dropped += d.Dropped()
	}
	c.wroteFollowing = st.Following
	if err := logs.WriteStatus(c.o.StatusPath, st); err != nil {
		c.warn("status", "logs collector: cannot write the status file", "err", err)
	}
}

// handle deals with one line of journalctl and moves past it. A panic skips the line, so that one
// that cannot be read does not come back at every start. The error is of a wait that was cut short:
// the line is then not dealt with.
func (c *Collector) handle(ctx context.Context, l rawLine) (err error) {
	if l.oversize {
		c.rejected++
		c.warn("oversize", "logs collector: a journal entry was too long and was skipped", "max_bytes", maxLine)
		return nil
	}
	var e entry
	defer func() {
		if p := recover(); p != nil {
			c.rejected++
			c.warn("panic", "logs collector: a journal entry was skipped", "panic", p, "unit", e.unit)
			err = nil
		}
		if err == nil && e.cursor != "" && !e.at.IsZero() {
			c.last = position{Cursor: e.cursor, Time: e.at}
		}
	}()
	e, derr := decodeEntry(l.b)
	if derr != nil {
		c.rejected++
		return nil
	}
	u, ok := classify(e.unit)
	if !ok || e.msg == "" {
		return nil // another unit of the slice: the daemon, Realtime, the Edge Runtime, a timer
	}
	if e.at.IsZero() {
		c.rejected++
		return nil
	}

	var v verdict
	var p parsed
	switch u.stream {
	case logs.Postgres:
		v = c.postgres(u, e)
	case logs.Auth:
		p, v = parseAuth(e.msg)
	case logs.PostgREST:
		p, v = parsePostgREST(e.msg)
	case logs.Storage:
		p, v = parseStorage(e.msg)
	case logs.Supavisor:
		// A pooler that writes text prints the names a client sends as they are, and one with a
		// newline in it makes an entry of its own that can read as any project's JSON. Nothing of
		// such a pooler is parsed, also not what it left in the journal before it wrote JSON.
		switch {
		case !c.ctl.PoolerStructured():
		case e.at.Before(c.ctl.PoolerJSONSince):
			v = ignored
		default:
			p, v = parseSupavisor(e.msg)
		}
	}
	c.note(u, v)
	if v != accepted {
		c.rejected++
		return nil
	}
	switch {
	case u.stream == logs.Postgres: // written when the entry is complete
	case u.ref != "":
		set(p.attrs, "identifier", c.identifier(u.ref))
		c.write(u.ref, u.stream, e.at, e.cursor, p)
	default:
		listed, err := c.listed(ctx, p.ref, e.at)
		if err != nil {
			return err
		}
		if !listed {
			c.rejected++
			return nil
		}
		set(p.attrs, "identifier", p.identifier)
		c.write(p.ref, u.stream, e.at, e.cursor, p)
	}
	return nil
}

// identifier is what names the database of a project's own units on this server: the replica's
// identifier when this server holds a replica, else the ref.
func (c *Collector) identifier(ref string) string {
	if id := c.ctl.Identifiers[ref]; id != "" {
		return id
	}
	return ref
}

// listed reports whether ref is a registered project, for a line of a shared service written at
// at. A ref the control file does not have is refused when the file is newer than the line;
// otherwise the project may be newer than the file, and a newer file is waited for.
func (c *Collector) listed(ctx context.Context, ref string, at time.Time) (bool, error) {
	began := time.Now()
	var t *time.Ticker
	for {
		switch {
		case c.refs[ref]:
			return true, nil
		case c.ctl.Generated.After(at), !c.gaveUp.IsZero() && c.gaveUp.Equal(c.ctl.Generated):
			return false, nil
		case time.Since(began) >= c.t.wait:
			c.gaveUp = c.ctl.Generated
			c.warn("wait", "logs collector: the control file was not renewed; lines of unknown projects are dropped")
			return false, nil
		}
		if t == nil {
			t = time.NewTicker(c.t.tick)
			defer t.Stop()
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-t.C:
			c.tick()
			if c.idle() != "" {
				return false, errStop
			}
		}
	}
}

// recordID is the id of the record of an entry: the same each time the entry is read.
func recordID(node, cursor string, at time.Time) string {
	h := sha256.Sum256([]byte(node + "\x00" + cursor + "\x00" + strconv.FormatInt(at.UnixMicro(), 10)))
	return logs.NewID(at, binary.BigEndian.Uint64(h[:8]))
}

// write rate limits, redacts and appends one record. ref is already attributed.
func (c *Collector) write(ref string, stream logs.Stream, at time.Time, cursor string, p parsed) {
	if !c.allow(series{ref, stream}, at) {
		c.dropped++
		return
	}
	c.store(ref, stream, at, cursor, p)
}

// store redacts and appends one record that the rate limit has let through.
func (c *Collector) store(ref string, stream logs.Stream, at time.Time, cursor string, p parsed) {
	if c.sink == nil {
		c.dropped++
		return
	}
	r := logs.Record{
		Time: at.UnixMicro(), ID: recordID(c.ctl.NodeID, cursor, at), Stream: stream,
		Severity: p.severity, Message: p.message, Attrs: p.attrs,
	}
	redact.Record(&r)
	if stream == logs.Auth {
		r.Message = fitJSON(r.Message)
	}
	c.sink.Append(ref, r)
}

// allow takes one token of the series at record time at. A record it refuses is counted in the
// bucket for the notice; the caller counts it for the status.
func (c *Collector) allow(k series, at time.Time) bool {
	b := c.buckets[k]
	if b == nil {
		b = &bucket{tokens: rateBurst, last: at}
		c.buckets[k] = b
	}
	if d := at.Sub(b.last); d > 0 {
		b.tokens = min(rateBurst, b.tokens+d.Seconds()*ratePerSecond)
		b.last = at
	} else if d < -time.Second {
		b.last = at // the clock was set back
	}
	if b.tokens < 1 {
		b.dropped++
		return false
	}
	b.tokens--
	return true
}

// notices writes, for each stream that had drops, a record that says how many: at most one a
// minute, or all of them when final.
func (c *Collector) notices(now time.Time, final bool) {
	for k, b := range c.buckets {
		if b.dropped == 0 || (!final && now.Sub(b.reported) < noticeEvery) || c.sink == nil {
			continue
		}
		msg := "supavise: dropped " + strconv.FormatInt(b.dropped, 10) + " log records (rate limit)"
		b.dropped, b.reported = 0, now
		c.notice(k.ref, k.stream, now, msg)
	}
}

// notice writes a warning of the collector's own into a stream of a project, with the attributes
// Studio filters that stream's severity by.
func (c *Collector) notice(ref string, stream logs.Stream, now time.Time, msg string) {
	defer c.recovered("writing a notice")
	attrs := map[string]string{"identifier": c.identifier(ref)}
	switch stream {
	case logs.Postgres:
		attrs["parsed.error_severity"] = logs.Warning
	case logs.Auth:
		attrs["level"], attrs["msg"] = "warning", msg
	case logs.Supavisor:
		attrs["level"], attrs["project"] = "warning", ref
	}
	r := logs.Record{
		Time: now.UnixMicro(), ID: logs.NewID(now, rand.Uint64()), Stream: stream,
		Severity: logs.Warning, Message: msg, Attrs: attrs,
	}
	if stream == logs.Auth {
		r.Message = encodeJSON(map[string]string{"level": "warning", "msg": msg})
	}
	c.sink.Append(ref, r)
}

// note keeps count of the lines of a unit that do not have the expected shape.
func (c *Collector) note(u unitOf, v verdict) {
	// A pooler that was not asked for JSON writes text, and that is expected.
	if u.stream == logs.Supavisor && !c.ctl.PoolerStructured() {
		return
	}
	h := c.units[u.name]
	switch v {
	case accepted:
		delete(c.units, u.name)
	case unrecognized:
		if h == nil {
			h = &health{u: u, since: c.o.Now()}
			c.units[u.name] = h
		}
		h.bad++
	}
}

// checkHealth reports a unit whose lines have not matched for a while: in the project's own
// stream when the unit is one project's, and in the collector's log.
func (c *Collector) checkHealth(now time.Time) {
	for name, h := range c.units {
		if h.reported || h.bad < unrecognizedMin || now.Sub(h.since) < unrecognizedFor || c.sink == nil {
			continue
		}
		h.reported = true
		c.o.Log.Warn("logs collector: lines of a service do not match the expected format", "unit", name, "lines", h.bad)
		if h.u.ref != "" {
			c.notice(h.u.ref, h.u.stream, now, "supavise: lines of this service do not match the expected format; run supavise logs")
		}
	}
}

func (c *Collector) recovered(doing string) {
	if p := recover(); p != nil {
		c.dropped++
		c.warn("panic", "logs collector: panic while "+doing, "panic", p)
	}
}

// warn logs at most once a minute for each key: the collector's own lines are in the journal too.
func (c *Collector) warn(key, msg string, args ...any) {
	now := c.o.Now()
	if last, ok := c.warned[key]; ok && now.Sub(last) < time.Minute && !now.Before(last) {
		return
	}
	c.warned[key] = now
	c.o.Log.Warn(msg, args...)
}
