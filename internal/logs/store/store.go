// Package store keeps log records in hourly JSON-lines files under the state directory: one
// writer per class (gateway, journal), one reader over both, with retention and size caps.
//
// The files are <root>/<ref>/<stream>/<YYYYMMDDHH>-<n>.jsonl, the hour being the record's in UTC.
// Each class has one writing process, which is also the only one that deletes from it. Nothing
// here can fail a request or a lifecycle operation: a record that cannot be kept is dropped.
package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/redact"
	"github.com/supavise/supavise/internal/secrets"
)

const (
	segmentMax = 8 << 20  // bytes of one segment
	fieldMax   = 16 << 10 // bytes of the message and of each attribute value
	// lineMax bounds one stored line, escaping included; the reader skips a longer one.
	lineMax = 2 << 20
	// maxOpen is the files open at once, above the series (project and stream) a server writes at a
	// time: below that, appends in turn would close and open a file for nearly every record.
	maxOpen = 512
	bufMax  = 16 << 10 // buffered bytes of one file before they are written
	// A file takes whole blocks of the filesystem, and the caps count what it takes: a server
	// with many quiet projects keeps very many files of a line or two.
	blockSize = 4 << 10

	flushEvery = time.Second
	pruneEvery = time.Minute
	// A directory of a ref that is not registered is removed once nothing was written to it for
	// this long.
	sweepAge = time.Hour
	// Below the larger of minFree and a twentieth of the disk, the oldest segments of the class are
	// deleted to make room, and the class takes new records only while it holds under lowKeep.
	minFree = 1 << 30
	lowKeep = 64 << 20
	// lowRoom is what a round of such deleting frees beyond what the disk lacks, and evictEvery the
	// time between rounds, which leaves the filesystem time to report what was freed.
	lowRoom    = 32 << 20
	evictEvery = 5 * time.Second
	// lostFor is how long Dropping says so after a record was lost for want of space.
	lostFor = time.Minute

	dirMode  = 0o750
	fileMode = 0o640

	hourLayout = "2006010215"
	suffix     = ".jsonl"
)

// Options configures the writer of one class.
type Options struct {
	Root    string
	Streams []logs.Stream // the class this writer owns

	// A zero Retention, MaxProjectBytes or MaxTotalBytes sets no bound.
	Retention                      time.Duration
	MaxProjectBytes, MaxTotalBytes int64

	// Keep reports whether ref is still registered; ok false deletes nothing.
	Keep func(ref string) (keep, ok bool)
	Free func(path string) (free, total uint64, err error)
	Now  func() time.Time
	Log  *slog.Logger
}

// series is the records of one stream of one project.
type series struct {
	ref    string
	stream logs.Stream
}

type segment struct {
	series
	hour int64 // unix seconds of the start of the hour
	n    int
	size int64 // bytes, those still buffered included
	// listed reports that the segment is in segs and its size in total.
	listed bool
}

type file struct {
	f       *os.File
	buf     []byte
	pending int    // records in buf
	used    uint64 // the order of use, for closing the least recently used
}

// Store is the writer of one class. It is safe for concurrent use.
type Store struct {
	o Options

	mu       sync.Mutex
	segs     map[series][]*segment // oldest first
	open     map[*segment]*file
	total    int64
	uses     uint64
	dropped  int64
	lastWarn time.Time
	// lost counts the records not kept for want of disk space, lostAt the last time of one.
	lost    int64
	lostAt  time.Time
	evicted time.Time // the last round of deleting for want of space
	closed  bool
}

var _ logs.Sink = (*Store)(nil)

// Open opens the writer of a class and takes stock of what it already holds.
func Open(o Options) (*Store, error) {
	if o.Root == "" {
		return nil, errors.New("logs store: no root directory")
	}
	for _, s := range o.Streams {
		if !logs.Collected(s) {
			return nil, fmt.Errorf("logs store: %q is not a stream", s)
		}
	}
	o.Streams = slices.Clone(o.Streams)
	if o.Free == nil {
		o.Free = statfsFree
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if _, err := os.Stat(o.Root); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(o.Root, dirMode); err != nil {
			return nil, fmt.Errorf("logs store: %w", err)
		}
		if err := os.Chmod(o.Root, dirMode); err != nil {
			return nil, fmt.Errorf("logs store: %w", err)
		}
	}
	s := &Store{o: o, segs: map[series][]*segment{}, open: map[*segment]*file{}}
	if err := s.load(); err != nil {
		return nil, fmt.Errorf("logs store: %w", err)
	}
	return s, nil
}

// load reads the sizes of the segments of this class. Only the ref directories are projects: the
// journal root also holds the collector's own files.
func (s *Store) load() error {
	refs, err := os.ReadDir(s.o.Root)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		if !ref.IsDir() || !secrets.ValidRef(ref.Name()) {
			continue
		}
		for _, stream := range s.o.Streams {
			dir := filepath.Join(s.o.Root, ref.Name(), string(stream))
			if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
				continue
			}
			files, err := os.ReadDir(dir)
			if err != nil {
				return err
			}
			key := series{ref.Name(), stream}
			for _, f := range files {
				hour, n, ok := parseName(f.Name())
				if !ok || !f.Type().IsRegular() {
					continue
				}
				fi, err := f.Info()
				if err != nil {
					continue
				}
				s.segs[key] = append(s.segs[key], &segment{series: key, hour: hour, n: n, size: fi.Size(), listed: true})
				s.total += onDisk(fi.Size())
			}
			slices.SortFunc(s.segs[key], older)
		}
	}
	return nil
}

// onDisk is what a file of size bytes takes of the disk.
func onDisk(size int64) int64 { return (size + blockSize - 1) / blockSize * blockSize }

// resize records the size of a segment and what that changes of the class's total.
func (s *Store) resize(g *segment, size int64) {
	if g.listed {
		s.total += onDisk(size) - onDisk(g.size)
	}
	g.size = size
}

func older(a, b *segment) int {
	if a.hour != b.hour {
		if a.hour < b.hour {
			return -1
		}
		return 1
	}
	return a.n - b.n
}

func segmentName(hour int64, n int) string {
	return time.Unix(hour, 0).UTC().Format(hourLayout) + "-" + strconv.Itoa(n) + suffix
}

// parseName reads <YYYYMMDDHH>-<n>.jsonl.
func parseName(name string) (hour int64, n int, ok bool) {
	base, ok := strings.CutSuffix(name, suffix)
	if !ok {
		return 0, 0, false
	}
	h, num, ok := strings.Cut(base, "-")
	if !ok || len(h) != len(hourLayout) {
		return 0, 0, false
	}
	t, err := time.Parse(hourLayout, h)
	if err != nil {
		return 0, 0, false
	}
	n, err = strconv.Atoi(num)
	if err != nil || n < 0 || strconv.Itoa(n) != num {
		return 0, 0, false
	}
	return t.Unix(), n, true
}

func (s *Store) path(g *segment) string {
	return filepath.Join(s.o.Root, g.ref, string(g.stream), segmentName(g.hour, g.n))
}

// Run flushes, prunes and sweeps until ctx ends. It returns nil: an error of one round is logged
// and the next one tries again.
func (s *Store) Run(ctx context.Context) error {
	tick := time.NewTicker(flushEvery)
	defer tick.Stop()
	s.guard(s.maintain)
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			s.guard(func() { s.Flush("") })
			return nil
		case <-tick.C:
			s.guard(func() { s.Flush("") })
			if n%int(pruneEvery/flushEvery) == 0 {
				s.guard(s.maintain)
			}
		}
	}
}

func (s *Store) guard(f func()) {
	defer func() {
		if p := recover(); p != nil {
			s.o.Log.Error("logs store: panic", "panic", p)
		}
	}()
	f()
}

func (s *Store) maintain() {
	s.prune()
	s.sweep()
}

// SetLimits changes the retention and the size caps; they apply from the next prune and the next
// segment.
func (s *Store) SetLimits(retention time.Duration, maxProject, maxTotal int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.o.Retention, s.o.MaxProjectBytes, s.o.MaxTotalBytes = retention, maxProject, maxTotal
}

// Dropped counts the records that were not kept since Open.
func (s *Store) Dropped() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropped
}

// Lost counts the records that were not kept for want of disk space since Open. A writer that can
// read them again does not move past them.
func (s *Store) Lost() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lost
}

// Dropping reports that records were lost for want of disk space within the last minute.
func (s *Store) Dropping() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.lostAt.IsZero() && s.o.Now().Sub(s.lostAt) < lostFor
}

// Full reports that the disk is too full for the class to take records now, after deleting what may
// be deleted for them.
func (s *Store) Full() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && !s.room(lowRoom/2)
}

// shortOfSpace is how far the free space is below the floor, 0 when it is not.
func (s *Store) shortOfSpace() int64 {
	free, total, err := s.o.Free(s.o.Root)
	if err != nil || total == 0 {
		return 0
	}
	floor := max(uint64(minFree), total/20)
	if free >= floor {
		return 0
	}
	return int64(floor - free)
}

// room reports whether n more bytes may be written. Below the floor the newest records matter most:
// the oldest segments are deleted first, and the class then takes records while it stays under
// lowKeep, so that what it writes of the reserve is bounded.
func (s *Store) room(n int64) bool {
	short := s.shortOfSpace()
	if short == 0 {
		return true
	}
	if now := s.o.Now(); s.evicted.IsZero() || now.Sub(s.evicted) >= evictEvery || now.Before(s.evicted) {
		s.evicted = now
		s.evictTo(max(s.total-short-lowRoom, lowKeep-lowRoom))
		if s.shortOfSpace() == 0 {
			return true
		}
	}
	return s.total+n <= lowKeep
}

// evictTo deletes the oldest segments of the class until it takes at most limit. The segments of
// the present hour that are being written stay.
func (s *Store) evictTo(limit int64) {
	if s.total <= limit {
		return
	}
	hour := s.o.Now().UTC().Truncate(time.Hour).Unix()
	var all []*segment
	for _, list := range s.segs {
		for _, g := range list {
			if g.hour < hour || s.open[g] == nil {
				all = append(all, g)
			}
		}
	}
	slices.SortFunc(all, older)
	for _, g := range all {
		if s.total <= limit {
			return
		}
		s.remove(g)
	}
}

// lose counts records that were not kept for want of disk space.
func (s *Store) lose(n int64, why string, err error) {
	s.lost += n
	s.lostAt = s.o.Now()
	s.dropLocked(n, why, err)
}

// failed counts records a write could not keep.
func (s *Store) failed(n int64, err error) {
	if noSpace(err) {
		s.lose(n, "cannot write", err)
		return
	}
	s.dropLocked(n, "cannot write", err)
}

// Append implements logs.Sink. The record is redacted again and its fields capped here, so that
// no writer can store what it forgot to clean.
func (s *Store) Append(ref string, r logs.Record) {
	if !secrets.ValidRef(ref) || !slices.Contains(s.o.Streams, r.Stream) {
		s.drop(1, "not a project and stream of this store", nil)
		return
	}
	at := time.UnixMicro(r.Time).UTC()
	if r.Time < 0 || at.Year() > 9999 {
		s.drop(1, "time out of range", nil)
		return
	}
	line, err := encode(r)
	if err != nil {
		s.drop(1, "cannot encode", err)
		return
	}
	if len(line) > lineMax {
		s.drop(1, "record too large", nil)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		s.dropLocked(1, "closed", nil)
		return
	}
	if !s.room(int64(len(line))) {
		s.lose(1, "disk space is low", nil)
		return
	}
	key := series{ref, r.Stream}
	hour := at.Truncate(time.Hour).Unix()
	var g *segment
	for _, have := range slices.Backward(s.segs[key]) {
		if have.hour <= hour {
			if have.hour == hour {
				g = have
			}
			break
		}
	}
	if g == nil || (g.size > 0 && g.size+int64(len(line)) > segmentMax) {
		n := 0
		if g != nil {
			n = g.n + 1
		}
		if err := s.create(key, hour, n, line); err != nil {
			s.failed(1, err)
		}
		return
	}
	f, err := s.handle(g)
	if err != nil {
		s.failed(1, err)
		return
	}
	s.buffer(g, f, line)
}

// encode redacts, caps and serializes a record, without touching the caller's attributes.
func encode(r logs.Record) ([]byte, error) {
	r.Attrs = maps.Clone(r.Attrs)
	redact.Record(&r)
	r.Message = logs.Cut(r.Message, fieldMax)
	for k, v := range r.Attrs {
		if len(v) > fieldMax {
			r.Attrs[k] = logs.Cut(v, fieldMax)
		}
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(r); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// create starts a new segment, which is when the size caps are enforced: a class can pass a cap
// by what the open segments grow until the next one is started.
func (s *Store) create(key series, hour int64, n int, line []byte) error {
	g := &segment{series: key, hour: hour, n: n}
	// One open segment a series: what it wrote before is finished, and may be deleted below.
	for have := range s.open {
		if have.series == key {
			s.closeFile(have)
		}
	}
	f, err := s.handle(g)
	if err != nil {
		return err
	}
	g.listed = true
	list := append(s.segs[key], g)
	slices.SortFunc(list, older)
	s.segs[key] = list
	s.total += onDisk(g.size) // not zero if the file was already there
	s.buffer(g, f, line)
	s.enforce(key.ref)
	return nil
}

// handle returns the open file of a segment, opening it if need be.
func (s *Store) handle(g *segment) (*file, error) {
	s.uses++
	if f := s.open[g]; f != nil {
		f.used = s.uses
		return f, nil
	}
	for len(s.open) >= maxOpen {
		var lru *segment
		for have, f := range s.open {
			if lru == nil || f.used < s.open[lru].used {
				lru = have
			}
		}
		s.closeFile(lru)
	}
	path := s.path(g)
	for _, dir := range []string{filepath.Dir(filepath.Dir(path)), filepath.Dir(path)} {
		if err := mkdir(dir); err != nil {
			return nil, err
		}
	}
	osf, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND|os.O_CREATE|openFlags, fileMode)
	if err != nil {
		return nil, err
	}
	fi, err := osf.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", path)
	}
	if err == nil {
		// The umask must not take the group's read away: the other process reads these.
		err = osf.Chmod(fileMode)
	}
	if err != nil {
		osf.Close()
		return nil, err
	}
	f := &file{f: osf, used: s.uses}
	size := fi.Size()
	if size > 0 {
		// A crash can leave half a line. End it, so that it does not take the next record along.
		var last [1]byte
		if _, err := osf.ReadAt(last[:], size-1); err == nil && last[0] != '\n' {
			f.buf = append(f.buf, '\n')
			size++
		}
	}
	s.resize(g, size)
	s.open[g] = f
	return f, nil
}

func mkdir(dir string) error {
	err := os.Mkdir(dir, dirMode)
	if err == nil {
		return os.Chmod(dir, dirMode)
	}
	if !errors.Is(err, fs.ErrExist) {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return nil
}

func (s *Store) buffer(g *segment, f *file, line []byte) {
	f.buf = append(f.buf, line...)
	f.pending++
	s.resize(g, g.size+int64(len(line)))
	if len(f.buf) >= bufMax {
		s.write(g, f)
	}
}

// write empties the buffer of a file. On an error the records in it are lost and the file is
// closed; the next append opens it again and looks at what is there.
func (s *Store) write(g *segment, f *file) {
	if len(f.buf) == 0 {
		return
	}
	if _, err := f.f.Write(f.buf); err != nil {
		s.failed(int64(f.pending), err)
		var size int64
		if fi, serr := f.f.Stat(); serr == nil {
			size = fi.Size()
		}
		s.resize(g, size)
		f.f.Close()
		delete(s.open, g)
		return
	}
	f.buf, f.pending = f.buf[:0], 0
	if cap(f.buf) > 2*bufMax {
		f.buf = nil
	}
}

func (s *Store) closeFile(g *segment) {
	f := s.open[g]
	if f == nil {
		return
	}
	s.write(g, f)
	if s.open[g] != nil {
		if err := f.f.Close(); err != nil {
			s.warn("cannot close", err)
		}
		delete(s.open, g)
	}
}

// Flush writes out what is buffered for ref; an empty ref means every project.
func (s *Store) Flush(ref string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for g, f := range s.open {
		if ref == "" || g.ref == ref {
			s.write(g, f)
		}
	}
}

// Close flushes and closes the files. Records appended afterwards are dropped.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for g, f := range s.open {
		if _, err := f.f.Write(f.buf); err != nil {
			s.dropped += int64(f.pending)
			errs = append(errs, err)
		}
		if err := f.f.Close(); err != nil {
			errs = append(errs, err)
		}
		delete(s.open, g)
	}
	s.closed = true
	return errors.Join(errs...)
}

func (s *Store) drop(n int64, why string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropLocked(n, why, err)
}

func (s *Store) dropLocked(n int64, why string, err error) {
	s.dropped += n
	s.warn("records dropped: "+why, err)
}

// warn logs at most once a minute: a full or broken disk must not fill the journal.
func (s *Store) warn(what string, err error) {
	now := s.o.Now()
	if !s.lastWarn.IsZero() && now.Sub(s.lastWarn) < time.Minute && !now.Before(s.lastWarn) {
		return
	}
	s.lastWarn = now
	s.o.Log.Warn("logs store: "+what, "root", s.o.Root, "dropped", s.dropped, "err", err)
}

// enforce brings the project and then the whole class under their caps.
func (s *Store) enforce(ref string) {
	if limit := s.o.MaxProjectBytes; limit > 0 {
		var keys []series
		for _, stream := range s.o.Streams {
			keys = append(keys, series{ref, stream})
		}
		sizes := s.sizes(keys)
		var sum int64
		for _, n := range sizes {
			sum += n
		}
		for sum > limit {
			freed := s.deleteFromLargest(keys, sizes)
			if freed < 0 {
				break
			}
			sum -= freed
		}
	}
	if limit := s.o.MaxTotalBytes; limit > 0 && s.total > limit {
		keys := slices.Collect(maps.Keys(s.segs))
		sizes := s.sizes(keys)
		for s.total > limit && s.deleteFromLargest(keys, sizes) >= 0 {
		}
	}
}

func (s *Store) sizes(keys []series) []int64 {
	out := make([]int64, len(keys))
	for i, k := range keys {
		for _, g := range s.segs[k] {
			out[i] += onDisk(g.size)
		}
	}
	return out
}

// deleteFromLargest deletes the oldest segment, never an open one, of the largest of these series
// that has one, takes it off sizes and returns its size, or -1 when there is none to delete.
// While some series holds a segment's worth or more, a smaller one is left alone: a flood must
// not cost the quiet streams their history.
func (s *Store) deleteFromLargest(keys []series, sizes []int64) int64 {
	big := slices.ContainsFunc(sizes, func(n int64) bool { return n >= segmentMax })
	var victim *segment
	at, most := 0, int64(0)
	for i, k := range keys {
		if (big && sizes[i] < segmentMax) || sizes[i] < most {
			continue
		}
		for _, g := range s.segs[k] {
			if s.open[g] != nil {
				continue
			}
			// Equal sizes: the older segment, so that the choice does not depend on map order.
			if victim == nil || sizes[i] > most || older(g, victim) < 0 {
				victim, at, most = g, i, sizes[i]
			}
			break
		}
	}
	if victim == nil {
		return -1
	}
	freed := onDisk(victim.size)
	s.remove(victim)
	sizes[at] -= freed
	return freed
}

// remove deletes a segment and the directories it leaves empty.
func (s *Store) remove(g *segment) {
	if f := s.open[g]; f != nil {
		f.f.Close()
		delete(s.open, g)
	}
	path := s.path(g)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.warn("cannot delete a segment", err)
	}
	s.total -= onDisk(g.size)
	list := slices.DeleteFunc(s.segs[g.series], func(h *segment) bool { return h == g })
	if len(list) > 0 {
		s.segs[g.series] = list
		return
	}
	delete(s.segs, g.series)
	if os.Remove(filepath.Dir(path)) == nil {
		_ = os.Remove(filepath.Dir(filepath.Dir(path))) // fails while another stream is there
	}
}

// prune deletes the segments whose whole hour is older than the retention.
func (s *Store) prune() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.o.Retention <= 0 || s.closed {
		return
	}
	limit := s.o.Now().Add(-s.o.Retention)
	var old []*segment
	for _, list := range s.segs {
		for _, g := range list {
			if !time.Unix(g.hour, 0).Add(time.Hour).After(limit) {
				old = append(old, g)
			}
		}
	}
	for _, g := range old {
		s.remove(g)
	}
}

// sweep removes the directories of projects that are no longer registered.
func (s *Store) sweep() {
	if s.o.Keep == nil {
		return
	}
	entries, err := os.ReadDir(s.o.Root)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.mu.Lock()
			s.warn("cannot list projects", err)
			s.mu.Unlock()
		}
		return
	}
	for _, e := range entries {
		ref := e.Name()
		if !e.IsDir() || !secrets.ValidRef(ref) {
			continue
		}
		if keep, ok := s.o.Keep(ref); keep || !ok {
			continue
		}
		s.removeProject(ref)
	}
}

func (s *Store) removeProject(ref string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	for g, f := range s.open {
		if g.ref == ref {
			s.write(g, f)
		}
	}
	dir := filepath.Join(s.o.Root, ref)
	var newest, dirTime time.Time
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case path == dir:
			dirTime = fi.ModTime()
		case !d.IsDir() && fi.ModTime().After(newest):
			newest = fi.ModTime()
		}
		return nil
	})
	if err != nil {
		s.warn("cannot look at a removed project", err)
		return
	}
	if newest.IsZero() {
		newest = dirTime
	}
	if s.o.Now().Sub(newest) <= sweepAge {
		return
	}
	for key, list := range s.segs {
		if key.ref != ref {
			continue
		}
		for _, g := range list {
			if f := s.open[g]; f != nil {
				f.f.Close()
				delete(s.open, g)
			}
			s.total -= onDisk(g.size)
		}
		delete(s.segs, key)
	}
	if err := os.RemoveAll(dir); err != nil {
		s.warn("cannot delete a removed project", err)
	}
}
