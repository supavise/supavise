package logql

import (
	"encoding/hex"
	"fmt"
	"slices"
)

// Partial is the result before HAVING, the final ORDER BY and LIMIT. A grouped Partial holds
// every group, so it can be larger than the result; the caller bounds what it sends.
func (e *Exec) Partial() Partial {
	e.fit()
	p := Partial{Branches: make([]Branch, len(e.arms)), Matched: e.matched}
	for i, a := range e.arms {
		b := &p.Branches[i]
		if !a.aggregate {
			for _, r := range a.rows {
				b.Rows = append(b.Rows, r.Row)
			}
			if a.cut {
				b.Floor = a.floor
			}
			continue
		}
		hashes := make([]hash128, 0, len(a.groups))
		for h := range a.groups {
			hashes = append(hashes, h)
		}
		slices.SortFunc(hashes, func(x, y hash128) int { return slices.Compare(x[:], y[:]) })
		for _, h := range hashes {
			g := a.groups[h]
			out := Group{Key: g.keys, Aggs: make([]Agg, len(g.aggs))}
			for j, st := range g.aggs {
				ag := Agg{N: st.n, Sum: st.sum, Min: st.min, Max: st.max}
				for s := range st.set {
					ag.Set = append(ag.Set, hex.EncodeToString(s[:]))
				}
				slices.Sort(ag.Set)
				out.Aggs[j] = ag
			}
			b.Groups = append(b.Groups, out)
		}
	}
	return p
}

// fits reports whether v can be a value of an expression of type t.
func fits(v Value, t vtype) bool {
	switch v.Kind {
	case KindNull:
		return true
	case KindInt:
		return t == tInt || t == tFloat
	case KindString:
		return t == tString
	case KindTime:
		return t == tTime
	case KindMap:
		return t == tMap
	}
	return false
}

func bad(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrBadPartial}, args...)...)
}

// validate checks the shape of a Partial against the query. It comes from another server.
func (e *Exec) validate(p Partial) error {
	if len(p.Branches) != len(e.arms) {
		return bad("%d branches for %d SELECTs", len(p.Branches), len(e.arms))
	}
	if p.Matched < 0 {
		return bad("a negative count")
	}
	for i, a := range e.arms {
		b := p.Branches[i]
		if a.aggregate {
			if len(b.Rows) != 0 || b.Floor != 0 {
				return bad("rows for a grouped SELECT")
			}
			for _, g := range b.Groups {
				if err := a.validGroup(g); err != nil {
					return err
				}
			}
			continue
		}
		if len(b.Groups) != 0 {
			return bad("groups for a SELECT without aggregation")
		}
		limit := a.keep
		if a.tie && a.keep > 0 {
			limit += maxTieRows
		}
		if len(b.Rows) > limit {
			return bad("%d rows, more than %d", len(b.Rows), limit)
		}
		for _, r := range b.Rows {
			if len(r.Order) != len(a.order) || len(r.Cols) != len(a.items) {
				return bad("a row with the wrong number of columns")
			}
			for j, o := range a.order {
				if !fits(r.Order[j], o.n.typ) {
					return bad("a sort key of the wrong type")
				}
			}
			if a.byTime && r.Order[0].Kind != KindTime {
				return bad("a row without its time")
			}
			for j, n := range a.items {
				if !fits(r.Cols[j], n.typ) {
					return bad("a column of the wrong type")
				}
			}
		}
	}
	return nil
}

func (a *armState) validGroup(g Group) error {
	if len(g.Key) != len(a.keys) || len(g.Cols) != 0 || len(g.Aggs) != len(a.aggs) {
		return bad("a group with the wrong number of columns")
	}
	for i, k := range a.keys {
		if !fits(g.Key[i], k.typ) {
			return bad("a group key of the wrong type")
		}
	}
	for i, spec := range a.aggs {
		ag := g.Aggs[i]
		if ag.N < 0 || spec.kind != aggDistinct && len(ag.Set) != 0 {
			return bad("a wrong aggregate")
		}
		for _, s := range ag.Set {
			if b, err := hex.DecodeString(s); err != nil || len(b) != len(hash128{}) {
				return bad("a wrong hash")
			}
		}
		if ag.N > 0 && (spec.kind == aggMin && (ag.Min.Kind == KindNull || !fits(ag.Min, spec.arg.typ)) ||
			spec.kind == aggMax && (ag.Max.Kind == KindNull || !fits(ag.Max, spec.arg.typ))) {
			return bad("a minimum or maximum of the wrong type")
		}
	}
	return nil
}

// Merge adds the Partial of another node, after validating its shape. An ErrBadPartial leaves
// the run as it was; ErrTooMuch ends it.
func (e *Exec) Merge(p Partial) error {
	if e.err != nil {
		return e.err
	}
	if !e.env.alive() {
		e.err = e.env.err
		return e.err
	}
	if err := e.validate(p); err != nil {
		return err
	}
	for i, a := range e.arms {
		b := p.Branches[i]
		if !a.aggregate {
			if b.Floor != 0 && a.byTime {
				a.sortRows()
				e.raiseFloor(a, b.Floor)
			}
			for _, r := range b.Rows {
				if a.keep > 0 && a.wants(r.Order) {
					e.insert(a, measure(a.names, r))
				}
				if e.err != nil {
					return e.err
				}
			}
			continue
		}
		for _, in := range b.Groups {
			if !e.env.alive() {
				e.err = e.env.err
				return e.err
			}
			g := e.group(a, in.Key)
			if g == nil {
				return e.err
			}
			for j, spec := range a.aggs {
				e.combine(&g.aggs[j], spec.kind, in.Aggs[j])
				if e.err != nil {
					return e.err
				}
			}
			e.bound()
		}
	}
	e.matched += p.Matched
	return e.err
}

func (e *Exec) combine(st *aggState, kind aggKind, in Agg) {
	switch kind {
	case aggMin:
		if in.N > 0 && (st.n == 0 || compare(in.Min, st.min) < 0) {
			e.replace(&st.min, in.Min)
		}
	case aggMax:
		if in.N > 0 && (st.n == 0 || compare(in.Max, st.max) > 0) {
			e.replace(&st.max, in.Max)
		}
	case aggDistinct:
		for _, s := range in.Set {
			b, err := hex.DecodeString(s)
			if err != nil {
				continue // validate has refused it
			}
			e.addDistinct(st, hash128(b))
			if e.err != nil {
				return
			}
		}
	}
	st.n += in.N
	st.sum += in.Sum
}
