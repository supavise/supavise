package logql

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func FuzzParse(f *testing.F) {
	for _, c := range corpus(f) {
		f.Add(c.SQL)
	}
	f.Add("select count(distinct a) as a from logs group by a having a union all select 1 as b from logs order by b limit 0")
	recs := synthetic()[:16]
	f.Fuzz(func(t *testing.T, sql string) {
		q, err := Parse(sql)
		if err != nil {
			var e *Error
			if !errors.As(err, &e) || e.Pos < 1 {
				t.Fatalf("%q: %v", sql, err)
			}
			return
		}
		q.Plan(testNow, time.Time{}, testNow)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		e := q.NewExec(ctx, testNow, DefaultLimits())
		for i := range recs {
			if e.Visit(&recs[i]) != nil {
				break
			}
		}
		e.Continue(testNow.Add(-time.Hour))
		// What a run gives, a run of the same query takes.
		other := q.NewExec(ctx, testNow, DefaultLimits())
		if err := other.Merge(e.Partial()); err != nil && !errors.Is(err, ErrTooMuch) && ctx.Err() == nil {
			if e.err == nil {
				t.Fatalf("%q: own partial refused: %v", sql, err)
			}
		}
		rows, err := e.Rows()
		if err == nil {
			if _, err := json.Marshal(rows); err != nil {
				t.Fatalf("%q: %v", sql, err)
			}
		}
	})
}

// A peer's answer is data: whatever it holds, Merge refuses it or takes it.
func FuzzMerge(f *testing.F) {
	q, err := Parse(`select id, timestamp, log_attributes from logs order by timestamp desc limit 3
		union all select source, count(distinct id), max(timestamp) from logs group by source
		union all select severity_text, avg(1), min(event_message) from logs group by severity_text`)
	if err != nil {
		f.Fatal(err)
	}
	recs := synthetic()[:16]
	e := q.NewExec(context.Background(), testNow, DefaultLimits())
	for i := range recs {
		if err := e.Visit(&recs[i]); err != nil {
			f.Fatal(err)
		}
	}
	seed, err := json.Marshal(e.Partial())
	if err != nil {
		f.Fatal(err)
	}
	f.Add(seed)
	f.Add([]byte(`{"b":[{"f":9223372036854775807},{},{}],"m":9223372036854775807}`))
	f.Add([]byte(`{"b":[{},{"g":[{"k":[{}],"a":[{"n":1},{"n":1}]}]},{}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		var p Partial
		if json.Unmarshal(data, &p) != nil {
			return
		}
		e := q.NewExec(context.Background(), testNow, DefaultLimits())
		for i := range recs[:4] {
			if err := e.Visit(&recs[i]); err != nil {
				t.Fatal(err)
			}
		}
		if err := e.Merge(p); err != nil && !errors.Is(err, ErrBadPartial) && !errors.Is(err, ErrTooMuch) {
			t.Fatal(err)
		}
		rows, err := e.Rows()
		if err != nil && !errors.Is(err, ErrTooMuch) {
			t.Fatal(err)
		}
		if _, err := json.Marshal(rows); err != nil {
			t.Fatal(err)
		}
	})
}
