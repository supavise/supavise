// Package logtest is an in-memory logs.Sink and logs.Source for tests. It keeps the contract of
// the store as far as a reader can see it: newest hour first, From inclusive and To exclusive,
// duplicate ids of an hour delivered once, derived fields added on read.
package logtest

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/supavise/supavise/internal/logs"
)

// Store keeps records in memory. The zero value is ready to use.
type Store struct {
	mu   sync.Mutex
	recs map[string][]logs.Record
}

var (
	_ logs.Sink   = (*Store)(nil)
	_ logs.Source = (*Store)(nil)
)

// New returns an empty Store.
func New() *Store { return &Store{} }

// Append implements logs.Sink.
func (s *Store) Append(ref string, r logs.Record) {
	r.Attrs = maps.Clone(r.Attrs)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recs == nil {
		s.recs = map[string][]logs.Record{}
	}
	s.recs[ref] = append(s.recs[ref], r)
}

// Records returns copies of what was appended for ref, in the order it was appended and without
// the derived fields: what a writer stored.
func (s *Store) Records(ref string) []logs.Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(s.recs[ref])
	for i := range out {
		out[i].Attrs = maps.Clone(out[i].Attrs)
	}
	return out
}

// Refs returns the refs something was appended for, sorted.
func (s *Store) Refs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.recs))
}

func inRange(r *logs.Record, from, to time.Time) bool {
	return (from.IsZero() || r.Time >= from.UnixMicro()) && (to.IsZero() || r.Time < to.UnixMicro())
}

// Scan implements logs.Source. Inside an hour records come in the order they were appended; a
// reader must not rely on it. Bytes counts each record as its stored line.
func (s *Store) Scan(ctx context.Context, q logs.Scan, v logs.Visitor) (logs.ScanStats, error) {
	var st logs.ScanStats
	hours := map[int64][]logs.Record{}
	for _, r := range s.Records(q.Ref) {
		if (len(q.Streams) == 0 || slices.Contains(q.Streams, r.Stream)) && inRange(&r, q.From, q.To) {
			h := time.UnixMicro(r.Time).UTC().Truncate(time.Hour).Unix()
			hours[h] = append(hours[h], r)
		}
	}
	keys := slices.Sorted(maps.Keys(hours))
	slices.Reverse(keys)
	for _, h := range keys {
		hour := time.Unix(h, 0).UTC()
		type id struct {
			stream logs.Stream
			id     string
		}
		seen := map[id]bool{}
		for _, r := range hours[h] {
			if err := ctx.Err(); err != nil {
				return st, err
			}
			if k := (id{r.Stream, r.ID}); r.ID != "" {
				if seen[k] {
					continue
				}
				seen[k] = true
			}
			line, err := json.Marshal(r)
			if err != nil {
				return st, err
			}
			size := int64(len(line)) + 1
			if (q.MaxRecords > 0 && st.Records >= q.MaxRecords) || (q.MaxBytes > 0 && st.Bytes+size > q.MaxBytes) {
				st.Truncated, st.Horizon = true, hour.Add(time.Hour)
				return st, nil
			}
			st.Records++
			st.Bytes += size
			logs.Hydrate(&r)
			if err := v.Visit(&r); err != nil {
				return st, err
			}
		}
		if !v.Continue(hour) {
			break
		}
	}
	return st, nil
}

// Present implements logs.Source.
func (s *Store) Present(ctx context.Context, ref string, from, to time.Time) ([]logs.Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	has := map[logs.Stream]bool{}
	for _, r := range s.Records(ref) {
		if inRange(&r, from, to) {
			has[r.Stream] = true
		}
	}
	var out []logs.Stream
	for _, st := range logs.Streams() {
		if has[st] {
			out = append(out, st)
		}
	}
	return out, nil
}
