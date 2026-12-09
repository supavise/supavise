package logql

import (
	"math"
	"slices"
	"time"

	"github.com/supavise/supavise/internal/logs"
)

// span is a range of unix microseconds: from inclusive, to exclusive.
type span struct{ from, to int64 }

var open = span{math.MinInt64, math.MaxInt64}

func (s span) and(o span) span { return span{max(s.from, o.from), min(s.to, o.to)} }

// or is the smallest span holding both. One that is empty adds nothing.
func (s span) or(o span) span {
	switch {
	case s.from >= s.to:
		return o
	case o.from >= o.to:
		return s
	}
	return span{min(s.from, o.from), max(s.to, o.to)}
}

// after returns t+1 without overflow.
func after(t int64) int64 {
	if t == math.MaxInt64 {
		return t
	}
	return t + 1
}

// Plan narrows the bounds of the request by what the query itself asks. What it cannot tell for
// certain, it leaves open.
func (q *Query) Plan(now, from, to time.Time) Plan {
	p := Plan{From: from, To: to, ListStreams: true, ByID: true}
	// Only constants are evaluated; an alias of one still needs its memo.
	e := &env{now: now.UnixMicro(), gen: 1, memo: make([]memo, q.aliases)}
	var streams []logs.Stream
	all := false
	var times span
	first := true
	for _, a := range q.arms {
		p.Aggregate = p.Aggregate || a.aggregate
		p.ListStreams = p.ListStreams && a.listOnly
		_, byID := idsOf(a.where)
		p.ByID = p.ByID && byID

		if s, ok := streamsOf(a.where); !ok {
			all = true
		} else {
			for _, name := range s {
				if !slices.Contains(streams, name) {
					streams = append(streams, name)
				}
			}
		}
		t := timesOf(e, a.where)
		if first {
			times, first = t, false
		} else {
			times = times.or(t)
		}
	}
	if !all {
		if streams == nil {
			streams = []logs.Stream{}
		}
		p.Streams = streams
	}
	if times.from != math.MinInt64 {
		if t := time.UnixMicro(times.from).UTC(); p.From.IsZero() || t.After(p.From) {
			p.From = t
		}
	}
	if times.to != math.MaxInt64 {
		if t := time.UnixMicro(times.to).UTC(); p.To.IsZero() || t.Before(p.To) {
			p.To = t
		}
	}
	return p
}

// Only AND, OR and a few comparisons of a column with a constant are looked into. An alias is not
// followed, so that the walk is as long as the text.

// streamsOf returns the sources a condition can match; false means any.
func streamsOf(n *node) ([]logs.Stream, bool) {
	if n == nil {
		return nil, false
	}
	switch n.kind {
	case nAnd:
		var out []logs.Stream
		known := false
		for _, a := range n.args {
			s, ok := streamsOf(a)
			switch {
			case !ok:
			case !known:
				out, known = s, true
			default:
				out = slices.DeleteFunc(out, func(x logs.Stream) bool { return !slices.Contains(s, x) })
			}
		}
		return out, known
	case nOr:
		var out []logs.Stream
		for _, a := range n.args {
			s, ok := streamsOf(a)
			if !ok {
				return nil, false
			}
			for _, x := range s {
				if !slices.Contains(out, x) {
					out = append(out, x)
				}
			}
		}
		return out, true
	}
	values, ok := equalTo(n, isColumn(colSource))
	if !ok {
		return nil, false
	}
	out := make([]logs.Stream, 0, len(values))
	for _, v := range values {
		if !slices.Contains(out, logs.Stream(v)) {
			out = append(out, logs.Stream(v))
		}
	}
	return out, true
}

// idsOf returns the ids a condition requires; false means that it does not require one.
func idsOf(n *node) ([]string, bool) {
	if n == nil {
		return nil, false
	}
	switch n.kind {
	case nAnd:
		for _, a := range n.args {
			if ids, ok := idsOf(a); ok {
				return ids, true
			}
		}
		return nil, false
	case nOr:
		var out []string
		for _, a := range n.args {
			ids, ok := idsOf(a)
			if !ok {
				return nil, false
			}
			out = append(out, ids...)
		}
		return out, true
	}
	return equalTo(n, isColumn(colID))
}

// isColumn matches the column, also inside toString.
func isColumn(bit uint8) func(*node) bool {
	return func(n *node) bool {
		if n.kind == nToString && bit != colTime {
			n = n.args[0]
		}
		return n.kind == nColumn && n.col == bit
	}
}

// equalTo reads "column = 'x'" and "column IN ('x', ...)".
func equalTo(n *node, column func(*node) bool) ([]string, bool) {
	isString := func(x *node) bool { return x.kind == nConst && x.lit.Kind == KindString }
	switch {
	case n.kind == nCmp && n.s == "=":
		a, b := n.args[0], n.args[1]
		if column(b) {
			a, b = b, a
		}
		if column(a) && isString(b) {
			return []string{b.lit.Str}, true
		}
	case n.kind == nIn && column(n.args[0]):
		var out []string
		for _, x := range n.args[1:] {
			if !isString(x) {
				return nil, false
			}
			out = append(out, x.lit.Str)
		}
		return out, true
	}
	return nil, false
}

// idMargin is how far around the time inside an id the scan for it looks.
const idMargin = int64(time.Second / time.Microsecond)

// timesOf returns the times a condition can match.
func timesOf(e *env, n *node) span {
	if n == nil {
		return open
	}
	switch n.kind {
	case nAnd:
		out := open
		for _, a := range n.args {
			out = out.and(timesOf(e, a))
		}
		return out
	case nOr:
		var out span // empty
		for _, a := range n.args {
			out = out.or(timesOf(e, a))
		}
		return out
	}
	// A lookup by id: the id says when the record was written (logs.NewID).
	if ids, ok := equalTo(n, isColumn(colID)); ok {
		var out span
		for _, id := range ids {
			t, ok := logs.IDTime(id)
			if !ok {
				return open
			}
			u := t.UnixMicro()
			if u > math.MaxInt64/2 {
				return open
			}
			out = out.or(span{u - idMargin, u + idMargin})
		}
		return out
	}
	isTime := isColumn(colTime)
	value := func(x *node) (int64, bool) {
		if !x.constant() || x.hasPattern {
			return 0, false
		}
		v := x.eval(e)
		return v.Int, v.Kind == KindTime
	}
	switch n.kind {
	case nBetween:
		if isTime(n.args[0]) {
			out := open
			if v, ok := value(n.args[1]); ok {
				out.from = v
			}
			if v, ok := value(n.args[2]); ok {
				out.to = after(v)
			}
			return out
		}
	case nCmp:
		a, b, op := n.args[0], n.args[1], n.s
		if isTime(b) {
			a, b = b, a
			switch op {
			case "<":
				op = ">"
			case "<=":
				op = ">="
			case ">":
				op = "<"
			case ">=":
				op = "<="
			}
		}
		if !isTime(a) {
			break
		}
		v, ok := value(b)
		if !ok {
			break
		}
		switch op {
		case "=":
			return span{v, after(v)}
		case ">", ">=":
			return span{v, math.MaxInt64}
		case "<":
			return span{math.MinInt64, v}
		case "<=":
			return span{math.MinInt64, after(v)}
		}
	}
	return open
}
