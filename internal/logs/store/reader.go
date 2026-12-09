package store

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"hash/maphash"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path"
	"slices"
	"time"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/secrets"
)

// OpenReader reads the records under the roots. flush, when set, is called before a scan of a ref.
// A root that does not exist holds nothing.
//
// One of the roots belongs to the collector's user, so nothing is read through a symbolic link or
// out of anything but a regular file, and no path leaves its root.
func OpenReader(flush func(ref string), roots ...string) logs.Source {
	return &reader{flush: flush, roots: slices.Clone(roots)}
}

type reader struct {
	flush func(ref string)
	roots []string
}

// found is one segment file of the project being read.
type found struct {
	root   *os.Root
	name   string // relative to root
	stream logs.Stream
	hour   int64
	n      int
	// size is how much of the file is read: what was there when the hour was looked at.
	size int64
}

var (
	errBadRef = errors.New("logs store: not a project ref")
	// errStop ends the lines of a file early.
	errStop = errors.New("stop")
)

// list finds the segments of ref whose hour overlaps [from, to). The caller closes the roots.
func (r *reader) list(ref string, streams []logs.Stream, from, to time.Time) (files []found, roots []*os.Root, err error) {
	for _, dir := range r.roots {
		root, err := os.OpenRoot(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, roots, err
		}
		roots = append(roots, root)
		if ok, err := isDir(root, ref); err != nil {
			return nil, roots, err
		} else if !ok {
			continue
		}
		for _, stream := range streams {
			sub := path.Join(ref, string(stream))
			if ok, err := isDir(root, sub); err != nil {
				return nil, roots, err
			} else if !ok {
				continue
			}
			entries, err := readDir(root, sub)
			if err != nil {
				return nil, roots, err
			}
			for _, e := range entries {
				hour, n, ok := parseName(e.Name())
				if !ok || !e.Type().IsRegular() {
					continue
				}
				start := time.Unix(hour, 0)
				if (!from.IsZero() && !start.Add(time.Hour).After(from)) || (!to.IsZero() && !start.Before(to)) {
					continue
				}
				files = append(files, found{root: root, name: path.Join(sub, e.Name()), stream: stream, hour: hour, n: n})
			}
		}
	}
	return files, roots, nil
}

// isDir reports whether name is a directory itself, not a link to one.
func isDir(root *os.Root, name string) (bool, error) {
	fi, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return fi.IsDir(), nil
}

func readDir(root *os.Root, name string) ([]fs.DirEntry, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|openFlags, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil // swept away
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

// open opens a segment; nil without an error means there is nothing to read.
func (s found) open() (*os.File, error) {
	if fi, err := s.root.Lstat(s.name); errors.Is(err, fs.ErrNotExist) {
		return nil, nil // pruned since it was listed
	} else if err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, nil
	}
	f, err := s.root.OpenFile(s.name, os.O_RDONLY|openFlags, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, err
	}
	return f, nil
}

// lines calls fn with each complete line of a segment, its newline included. A line over lineMax
// is passed as nil with its size; a last line without a newline is still being written, or was
// torn by a crash, and is ignored.
func (s found) lines(ctx context.Context, br *bufio.Reader, fn func(line []byte, size int64) error) error {
	f, err := s.open()
	if f == nil || err != nil {
		return err
	}
	defer f.Close()
	if s.size > 0 {
		br.Reset(io.LimitReader(f, s.size))
	} else {
		br.Reset(f)
	}
	var long []byte
	var size int64
	for {
		part, err := br.ReadSlice('\n')
		size += int64(len(part))
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			if err := ctx.Err(); err != nil {
				return err
			}
			if size <= lineMax {
				long = append(long, part...)
			}
			continue
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		line := part
		if size > lineMax {
			line = nil
		} else if len(long) > 0 {
			line = append(long, part...)
		}
		if err := fn(line, size); err != nil {
			return err
		}
		long, size = long[:0], 0
	}
}

// lineTime reads the time of a stored line without decoding it: the store writes it first.
func lineTime(line []byte) (int64, bool) {
	rest, ok := bytes.CutPrefix(line, []byte(`{"t":`))
	if !ok {
		return 0, false
	}
	var t int64
	n := 0
	for ; n < len(rest) && rest[n] >= '0' && rest[n] <= '9'; n++ {
		if t > (math.MaxInt64-9)/10 {
			return 0, false
		}
		t = t*10 + int64(rest[n]-'0')
	}
	if n == 0 || n == len(rest) || (rest[n] != ',' && rest[n] != '}') {
		return 0, false
	}
	return t, true
}

// inRange reports whether a record at t, in unix microseconds, is one of this segment's hour within
// [from, to).
func (s found) inRange(t int64, from, to time.Time) bool {
	return t >= s.hour*1e6 && t < (s.hour+3600)*1e6 &&
		(from.IsZero() || t >= from.UnixMicro()) && (to.IsZero() || t < to.UnixMicro())
}

// record decodes a line of this segment. It refuses what is not one record of the segment's hour
// within [from, to).
func (s found) record(line []byte, from, to time.Time) (*logs.Record, bool) {
	if line == nil {
		return nil, false
	}
	r := &logs.Record{}
	if err := json.Unmarshal(line, r); err != nil {
		return nil, false
	}
	if !s.inRange(r.Time, from, to) {
		return nil, false
	}
	r.Stream = s.stream
	return r, true
}

// wanted keeps the collected streams of those asked for; none asked means all.
func wanted(asked []logs.Stream) []logs.Stream {
	var out []logs.Stream
	for _, s := range logs.Streams() {
		if len(asked) == 0 || slices.Contains(asked, s) {
			out = append(out, s)
		}
	}
	return out
}

func closeRoots(roots []*os.Root) {
	for _, r := range roots {
		r.Close()
	}
}

const (
	// minLine is below the size of any line the store writes; it bounds how many records files of a
	// size can hold.
	minLine = 64
	// slice is the step in which a scan that cannot read a whole hour says how far back it read.
	slice = 100 * time.Millisecond
)

// newest finds where a scan with room for so many records and bytes (below 0: no bound) has to stop in an
// hour that holds more: the start of the oldest slice from which everything newer fits. Without one,
// because the hour fits or its newest slice alone does not, ok is false.
func newest(ctx context.Context, br *bufio.Reader, files []found, q logs.Scan, records int, room int64) (from time.Time, ok bool, err error) {
	var n [time.Hour / slice]int64
	var size [time.Hour / slice]int64
	for _, f := range files {
		err := f.lines(ctx, br, func(line []byte, length int64) error {
			if t, ok := lineTime(line); ok && f.inRange(t, q.From, q.To) {
				i := (t - f.hour*1e6) / slice.Microseconds()
				n[i]++
				size[i] += length
			}
			return nil
		})
		if err != nil {
			return time.Time{}, false, err
		}
	}
	first := len(n)
	var sumN, sumSize int64
	for i := len(n) - 1; i >= 0; i-- {
		sumN, sumSize = sumN+n[i], sumSize+size[i]
		if (records >= 0 && sumN > int64(records)) || (room >= 0 && sumSize > room) {
			if first == len(n) {
				return time.Time{}, false, nil
			}
			return time.Unix(files[0].hour, 0).UTC().Add(time.Duration(first) * slice), true, nil
		}
		if n[i] > 0 {
			first = i
		}
	}
	return time.Time{}, false, nil
}

// Scan implements logs.Source. Bytes counts the lines of records in the time range: it bounds the
// work of decoding and evaluating them.
//
// An hour that holds more than the bounds leave is read twice: first for the times alone, to find
// from when on it fits, then from then on. So a scan that is cut short has seen every record from
// its Horizon on, in whatever order they were written.
func (r *reader) Scan(ctx context.Context, q logs.Scan, v logs.Visitor) (logs.ScanStats, error) {
	var st logs.ScanStats
	if !secrets.ValidRef(q.Ref) {
		return st, errBadRef
	}
	if r.flush != nil {
		r.flush(q.Ref)
	}
	files, roots, err := r.list(q.Ref, wanted(q.Streams), q.From, q.To)
	defer closeRoots(roots)
	if err != nil {
		return st, err
	}
	hours := map[int64][]found{}
	for _, f := range files {
		hours[f.hour] = append(hours[f.hour], f)
	}
	order := slices.Sorted(maps.Keys(hours))
	slices.Reverse(order)
	br := bufio.NewReaderSize(nil, 64<<10)
	// A scan may hold a million ids of one hour, so what is remembered of each is a hash.
	seed := maphash.MakeSeed()
	for _, hour := range order {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		// The newest segment first, so that a bound reached inside an hour has seen the later rows.
		slices.SortStableFunc(hours[hour], func(a, b found) int { return b.n - a.n })
		var total int64
		for i := range hours[hour] {
			f := &hours[hour][i]
			if fi, err := f.root.Lstat(f.name); err == nil {
				f.size = fi.Size()
			}
			total += f.size
		}
		records, room := -1, int64(-1)
		if q.MaxRecords > 0 {
			records = q.MaxRecords - st.Records
		}
		if q.MaxBytes > 0 {
			room = q.MaxBytes - st.Bytes
		}
		// horizon is set when only the newer part of this hour is read.
		var horizon time.Time
		from := q.From
		if (records >= 0 && total/minLine > int64(records)) || (room >= 0 && total > room) {
			start, ok, err := newest(ctx, br, hours[hour], q, records, room)
			if err != nil {
				return st, err
			}
			if ok {
				horizon, from = start, start
			}
		}
		seen := map[uint64]struct{}{} // the collector writes a line again after a crash
		truncate := func() error {
			st.Truncated, st.Horizon = true, time.Unix(hour, 0).UTC().Add(time.Hour)
			return errStop
		}
		for _, f := range hours[hour] {
			err := f.lines(ctx, br, func(line []byte, size int64) error {
				if t, ok := lineTime(line); ok && !f.inRange(t, from, q.To) {
					return nil
				}
				if q.MaxBytes > 0 && st.Bytes+size > q.MaxBytes {
					return truncate()
				}
				st.Bytes += size
				rec, ok := f.record(line, from, q.To)
				if !ok {
					return nil
				}
				if rec.ID != "" {
					k := maphash.Comparable(seed, [2]string{string(rec.Stream), rec.ID})
					if _, dup := seen[k]; dup {
						return nil
					}
					seen[k] = struct{}{}
				}
				if q.MaxRecords > 0 && st.Records >= q.MaxRecords {
					return truncate()
				}
				st.Records++
				logs.Hydrate(rec)
				return v.Visit(rec)
			})
			if st.Truncated {
				return st, nil
			}
			if err != nil {
				return st, err
			}
		}
		if !horizon.IsZero() {
			st.Truncated, st.Horizon = true, horizon
			return st, nil
		}
		if !v.Continue(time.Unix(hour, 0).UTC()) {
			break
		}
	}
	return st, nil
}

// Present implements logs.Source.
func (r *reader) Present(ctx context.Context, ref string, from, to time.Time) ([]logs.Stream, error) {
	if !secrets.ValidRef(ref) {
		return nil, errBadRef
	}
	if r.flush != nil {
		r.flush(ref)
	}
	files, roots, err := r.list(ref, logs.Streams(), from, to)
	defer closeRoots(roots)
	if err != nil {
		return nil, err
	}
	has := map[logs.Stream]bool{}
	br := bufio.NewReaderSize(nil, 64<<10)
	for _, f := range files {
		if has[f.stream] {
			continue
		}
		err := f.lines(ctx, br, func(line []byte, _ int64) error {
			if _, ok := f.record(line, from, to); !ok {
				return nil
			}
			has[f.stream] = true
			return errStop
		})
		if err != nil && !errors.Is(err, errStop) {
			return nil, err
		}
	}
	var out []logs.Stream
	for _, s := range logs.Streams() {
		if has[s] {
			out = append(out, s)
		}
	}
	return out, nil
}
