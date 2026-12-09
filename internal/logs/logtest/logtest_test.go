package logtest

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/logs"
)

type visitor struct {
	got   []string
	marks []time.Time
	stop  bool
	err   error
}

func (v *visitor) Visit(r *logs.Record) error {
	v.got = append(v.got, r.Message)
	if r.Attrs != nil {
		r.Attrs["changed"] = "by the visitor"
	}
	return v.err
}

func (v *visitor) Continue(olderThan time.Time) bool {
	v.marks = append(v.marks, olderThan)
	return !v.stop
}

func TestScan(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	s := New()
	add := func(ref, msg string, st logs.Stream, at time.Duration) {
		s.Append(ref, logs.Record{Time: base.Add(at).UnixMicro(), ID: msg, Stream: st, Message: msg})
	}
	add("a", "old", logs.Postgres, time.Minute)
	add("a", "new1", logs.Auth, time.Hour+time.Minute)
	add("a", "new2", logs.Postgres, time.Hour+2*time.Minute)
	add("a", "new2", logs.Postgres, time.Hour+2*time.Minute) // read twice
	add("b", "other project", logs.Postgres, time.Minute)

	v := &visitor{}
	st, err := s.Scan(ctx, logs.Scan{Ref: "a"}, v)
	if err != nil || st.Records != 3 || st.Truncated || st.Bytes == 0 || !slices.Equal(v.got, []string{"new1", "new2", "old"}) {
		t.Fatalf("all: %v, %+v, %v", v.got, st, err)
	}
	if !slices.Equal(v.marks, []time.Time{base.Add(time.Hour), base}) {
		t.Errorf("marks %v", v.marks)
	}

	// From is inclusive, To exclusive, and Streams limits.
	v = &visitor{}
	q := logs.Scan{Ref: "a", Streams: []logs.Stream{logs.Postgres, logs.Auth}, From: base.Add(time.Minute), To: base.Add(time.Hour + 2*time.Minute)}
	if _, err := s.Scan(ctx, q, v); err != nil || !slices.Equal(v.got, []string{"new1", "old"}) {
		t.Fatalf("bounds: %v, %v", v.got, err)
	}
	v = &visitor{}
	if _, err := s.Scan(ctx, logs.Scan{Ref: "a", Streams: []logs.Stream{"function_logs"}}, v); err != nil || v.got != nil {
		t.Fatalf("uncollected: %v, %v", v.got, err)
	}

	v = &visitor{stop: true}
	if st, err := s.Scan(ctx, logs.Scan{Ref: "a"}, v); err != nil || st.Truncated || len(v.got) != 2 {
		t.Fatalf("stopped by the visitor: %v, %+v, %v", v.got, st, err)
	}
	v = &visitor{}
	if st, err := s.Scan(ctx, logs.Scan{Ref: "a", MaxRecords: 2}, v); err != nil || !st.Truncated || !st.Horizon.Equal(base.Add(time.Hour)) {
		t.Fatalf("record bound: %v, %+v, %v", v.got, st, err)
	}
	v = &visitor{}
	if st, err := s.Scan(ctx, logs.Scan{Ref: "a", MaxBytes: 1}, v); err != nil || !st.Truncated || v.got != nil || !st.Horizon.Equal(base.Add(2*time.Hour)) {
		t.Fatalf("byte bound: %v, %+v, %v", v.got, st, err)
	}
	boom := errors.New("boom")
	if _, err := s.Scan(ctx, logs.Scan{Ref: "a"}, &visitor{err: boom}); !errors.Is(err, boom) {
		t.Fatalf("visit error: %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Scan(cctx, logs.Scan{Ref: "a"}, &visitor{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}

	got, err := s.Present(ctx, "a", time.Time{}, time.Time{})
	if err != nil || !slices.Equal(got, []logs.Stream{logs.Postgres, logs.Auth}) {
		t.Errorf("present: %v, %v", got, err)
	}
	if got, err := s.Present(ctx, "a", time.Time{}, base.Add(time.Hour)); err != nil || !slices.Equal(got, []logs.Stream{logs.Postgres}) {
		t.Errorf("present before: %v, %v", got, err)
	}
	if !slices.Equal(s.Refs(), []string{"a", "b"}) {
		t.Errorf("refs %v", s.Refs())
	}
}

// What a visitor or a writer does to its record does not reach the store, and derived fields are
// added on read only.
func TestRecordsAreCopies(t *testing.T) {
	s := New()
	attrs := map[string]string{"request.method": "GET", "request.path": "/x"}
	s.Append("a", logs.Record{Time: 1, ID: "1", Stream: logs.Edge, Attrs: attrs})
	attrs["request.path"] = "/changed"
	v := &visitor{}
	if _, err := s.Scan(context.Background(), logs.Scan{Ref: "a"}, v); err != nil || !slices.Equal(v.got, []string{"GET /x"}) {
		t.Fatalf("scan: %v, %v", v.got, err)
	}
	r := s.Records("a")
	if len(r) != 1 || r[0].Message != "" || r[0].Attrs["request.path"] != "/x" || r[0].Attrs["changed"] != "" {
		t.Fatalf("stored: %+v", r)
	}
}
