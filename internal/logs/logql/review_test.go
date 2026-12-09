package logql

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/logs"
)

// A column of a grouped query can be a new copy of a long key. Neither a result of them that is
// too large nor a LIMIT over them builds the columns of every group.
func TestGroupedColumnsAreBounded(t *testing.T) {
	var items, orders []string
	for i := range 63 {
		items = append(items, fmt.Sprintf("upper(event_message) as c%d", i))
		// Different expressions, so that each is a value of its own.
		orders = append(orders, fmt.Sprintf("upper(coalesce(event_message, '%d'))", i))
	}
	sql := "select count() as n, " + strings.Join(items, ", ") + " from logs group by event_message"
	for _, c := range []struct {
		sql  string
		rows int
		err  error
	}{
		{sql, 0, ErrTooMuch},
		{sql + " order by c0 limit 1", 1, nil},
		{"select count() as n from logs group by event_message order by " + strings.Join(orders, ", "), 0, ErrTooMuch},
	} {
		q, err := Parse(c.sql)
		if err != nil {
			t.Fatal(err)
		}
		e := q.NewExec(context.Background(), testNow, DefaultLimits())
		for i := range 600 {
			r := rec(logs.Edge, 0, i, fmt.Sprintf("%06d", i)+strings.Repeat("x", 16000))
			if err := e.Visit(&r); err != nil {
				t.Fatal(err)
			}
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		rows, err := e.Rows()
		runtime.ReadMemStats(&after)
		if !errors.Is(err, c.err) || len(rows) != c.rows {
			t.Fatalf("%d rows, %v; want %d, %v", len(rows), err, c.rows, c.err)
		}
		// All columns of all 600 groups would be about 600 MiB.
		if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > 100 {
			t.Fatalf("Rows allocated %d MiB", got)
		}
	}
}

// Plan has no deadline, so it runs no pattern: a time bound that needs one stays open.
func TestPlanRunsNoPattern(t *testing.T) {
	long := "'" + strings.Repeat("a", 16<<10) + "'"
	for _, cond := range []string{"match(s, '(a?){200}b')", "s like '%a_b'", "not (s like 'x')"} {
		q := mustParse(t, "select "+long+" as s from logs where timestamp > if("+cond+", now(), now())")
		if p := q.Plan(testNow, time.Time{}, time.Time{}); !p.From.IsZero() {
			t.Errorf("%s: Plan evaluated the pattern, From = %v", cond, p.From)
		}
	}
	q := mustParse(t, "select id from logs where timestamp > if(1, now(), now())")
	if p := q.Plan(testNow, time.Time{}, time.Time{}); !p.From.Equal(testNow) {
		t.Errorf("From = %v", p.From)
	}
}

// A literal on the left of IN or BETWEEN takes the type of a later value; the values before it
// take it too.
func TestLiteralOnTheLeft(t *testing.T) {
	recs := []logs.Record{rec(logs.Edge, 0, 1, "m", "a", "7")}
	for _, cond := range []string{
		"'5' in ('5', toInt32OrZero(log_attributes['none']))",
		"'5' between '1' and toInt32OrZero(log_attributes['a'])",
	} {
		if rows := run(t, "select id from logs where "+cond, recs); len(rows) != 1 {
			t.Errorf("%s: %d rows", cond, len(rows))
		}
	}
}

// A SELECT whose rows are all of one millisecond cannot give any up; another one still can.
func TestShrinkTakesTheListThatSpans(t *testing.T) {
	l := DefaultLimits()
	l.MaxResultBytes = 20000
	q := mustParse(t, `select timestamp, event_message from logs where source = 'edge_logs' order by timestamp desc
		union all select timestamp, event_message from logs where source = 'auth_logs' order by timestamp desc`)
	e := q.NewExec(context.Background(), testNow, l)
	for i := range 60 {
		r := rec(logs.Edge, 0, i, "s")
		if err := e.Visit(&r); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 40 {
		r := rec(logs.Auth, time.Duration(i)*time.Second, 100+i, strings.Repeat("y", 2000))
		if err := e.Visit(&r); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := e.Rows()
	if err != nil || len(rows) <= 60 || len(rows) >= 100 {
		t.Fatalf("%d rows, %v", len(rows), err)
	}
}

// The deadline passing inside the HAVING of the last group is an error, not an empty answer.
func TestCancelInHaving(t *testing.T) {
	// Err is asked by Visit, on entering the group and before the pattern.
	ctx := &countdown{Context: context.Background(), left: 2}
	e := mustParse(t, "select source, count() from logs group by source having source like '%'").NewExec(ctx, testNow, DefaultLimits())
	r := rec(logs.Edge, time.Second, 1, "a")
	if err := e.Visit(&r); err != nil {
		t.Fatal(err)
	}
	if rows, err := e.Rows(); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v, %v", rows, err)
	}
}
