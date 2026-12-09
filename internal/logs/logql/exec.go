package logql

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/supavise/supavise/internal/logs"
)

type hash128 [16]byte

// armState is what a run holds for one SELECT.
type armState struct {
	*arm

	// Without aggregation.
	rows   []rowState
	keep   int     // the LIMIT
	next   int     // length at which rows are cut back to it
	cutoff []Value // order keys of the last row inside the LIMIT, once there are that many
	floor  int64   // rows older than this were dropped for size
	cut    bool    // floor is set

	// With aggregation.
	groups map[hash128]*group
}

type rowState struct {
	Row
	mem, size int // bytes held and bytes in a result
}

type group struct {
	keys []Value
	aggs []aggState
}

type aggState struct {
	n, sum   int64
	min, max Value
	set      map[hash128]struct{}
}

// The estimated memory of what is kept, beside the strings.
const (
	valueBytes = 56
	rowBytes   = 80
	groupBytes = 160
	aggBytes   = 128
	setBytes   = 48
	entryBytes = 32 // of a map value
)

func valueMem(v Value) int {
	n := valueBytes + len(v.Str)
	for k, x := range v.Map {
		n += entryBytes + len(k) + len(x)
	}
	return n
}

// jsonLen is about how long s is as a JSON string.
func jsonLen(s string) int {
	n := 2
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch {
			case c == '"' || c == '\\' || c == '\n' || c == '\r' || c == '\t':
				n += 2
			case c < 0x20 || c == '<' || c == '>' || c == '&':
				n += 6
			default:
				n++
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1, r == ' ', r == ' ':
			n += 6
		default:
			n += size
		}
		i += size
	}
	return n
}

func valueSize(v Value) int {
	switch v.Kind {
	case KindString:
		return jsonLen(v.Str)
	case KindMap:
		n := 2
		for k, x := range v.Map {
			n += jsonLen(k) + jsonLen(x) + 2
		}
		return n
	case KindTime:
		return 29
	}
	return 20
}

// colSizes is about how long the columns of a row are in a result, as JSON and in a Partial.
func colSizes(names []string, cols []Value) int {
	n := 16
	for i, v := range cols {
		n += valueSize(v) + max(len(names[i])+4, 16)
	}
	return n
}

func measure(names []string, r Row) rowState {
	s := rowState{Row: r, mem: rowBytes, size: colSizes(names, r.Cols)}
	for _, v := range r.Order {
		s.mem += valueMem(v)
		s.size += valueSize(v) + 16
	}
	for _, v := range r.Cols {
		s.mem += valueMem(v)
	}
	return s
}

// appendValue writes v so that different values never give the same bytes.
func appendValue(b []byte, v Value) []byte {
	b = append(b, byte(v.Kind))
	switch v.Kind {
	case KindString:
		b = binary.AppendUvarint(b, uint64(len(v.Str)))
		b = append(b, v.Str...)
	case KindMap:
		keys := make([]string, 0, len(v.Map))
		for k := range v.Map {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		b = binary.AppendUvarint(b, uint64(len(keys)))
		for _, k := range keys {
			b = appendValue(b, Value{Kind: KindString, Str: k})
			b = appendValue(b, Value{Kind: KindString, Str: v.Map[k]})
		}
	case KindNull:
	default:
		b = binary.BigEndian.AppendUint64(b, uint64(v.Int))
	}
	return b
}

// hash identifies a group or a distinct value without keeping its bytes twice. It is the same
// on every node.
func (e *Exec) hash(values ...Value) hash128 {
	e.buf = e.buf[:0]
	for _, v := range values {
		e.buf = appendValue(e.buf, v)
	}
	sum := sha256.Sum256(e.buf)
	return hash128(sum[:16])
}

// Visit implements logs.Visitor.
func (e *Exec) Visit(r *logs.Record) error {
	if e.err != nil {
		return e.err
	}
	if !e.env.alive() {
		e.err = e.env.err
		return e.err
	}
	e.env.rec = r
	matched := false
	for _, a := range e.arms {
		e.env.gen++
		if a.where != nil && !a.where.eval(&e.env).true() {
			if e.env.err != nil {
				break
			}
			continue
		}
		matched = true
		switch {
		case a.arrayList != nil:
			for _, v := range a.arrayList {
				e.element(a, v)
			}
		case a.arrayKeys:
			keys := make([]string, 0, len(r.Attrs))
			for k := range r.Attrs {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, v := range keys {
				e.element(a, v)
			}
		default:
			e.output(a)
		}
		if e.err != nil || e.env.err != nil {
			break
		}
	}
	if e.err == nil {
		e.err = e.env.err
	}
	if matched && e.err == nil {
		e.matched++
	}
	return e.err
}

// element is one row arrayJoin made of the record.
func (e *Exec) element(a *armState, v string) {
	if e.err != nil || !e.env.alive() {
		return
	}
	e.env.gen++
	e.env.element = Value{Kind: KindString, Str: v}
	e.output(a)
}

func (e *Exec) output(a *armState) {
	if a.aggregate {
		e.accumulate(a)
		return
	}
	if a.keep <= 0 {
		return
	}
	order := make([]Value, len(a.order))
	for i, o := range a.order {
		order[i] = o.n.eval(&e.env)
	}
	if !a.wants(order) {
		return
	}
	cols := make([]Value, len(a.items))
	for i, n := range a.items {
		cols[i] = n.eval(&e.env)
	}
	if e.env.err != nil {
		return
	}
	e.insert(a, measure(a.names, Row{Order: order, Cols: cols}))
}

func millis(us int64) int64 {
	if us < 0 {
		return (us - 999) / 1000
	}
	return us / 1000
}

// wants reports whether a row with these order keys can still be part of the result.
func (a *armState) wants(order []Value) bool {
	if a.cut && order[0].Int < a.floor {
		return false
	}
	if a.cutoff == nil {
		return true
	}
	if a.tie {
		return millis(order[0].Int) >= millis(a.cutoff[0].Int)
	}
	return a.compareOrder(order, a.cutoff) <= 0
}

func (a *arm) compareOrder(x, y []Value) int {
	for i, o := range a.order {
		if c := compareNullsLast(x[i], y[i], o.desc); c != 0 {
			return c
		}
	}
	return 0
}

// sortRows orders rows by ORDER BY and, where that does not decide, by their columns, so that
// merged partials give what one run gives.
func (a *armState) sortRows() {
	slices.SortFunc(a.rows, func(x, y rowState) int {
		if c := a.compareOrder(x.Order, y.Order); c != 0 {
			return c
		}
		for i := range x.Cols {
			if c := compareNullsLast(x.Cols[i], y.Cols[i], false); c != 0 {
				return c
			}
		}
		return 0
	})
}

func (e *Exec) release(rows []rowState) {
	for _, r := range rows {
		e.state -= r.mem
		e.result -= r.size
	}
}

// trim cuts the rows back to the LIMIT, plus the rows that share the last one's millisecond.
func (e *Exec) trim(a *armState) {
	a.sortRows()
	n := min(len(a.rows), a.keep)
	if a.tie && n > 0 {
		last := millis(a.rows[n-1].Order[0].Int)
		for n < len(a.rows) && n < a.keep+maxTieRows && millis(a.rows[n].Order[0].Int) == last {
			n++
		}
	}
	e.release(a.rows[n:])
	clear(a.rows[n:])
	a.rows = a.rows[:n]
	if a.keep > 0 && n >= a.keep {
		a.cutoff = a.rows[a.keep-1].Order
	}
	a.next = n + a.keep + 128
}

func (e *Exec) insert(a *armState, r rowState) {
	a.rows = append(a.rows, r)
	e.state += r.mem
	e.result += r.size
	if len(a.rows) >= a.next {
		e.trim(a)
	}
	e.bound()
}

// bound keeps what a run holds inside its bytes. It is called as the run grows. Rows may pass the
// result's bytes by as much again before they are cut, so that a list that fits is not sorted
// anew for every record; fit applies the exact bound at the end.
func (e *Exec) bound() {
	if e.err != nil || e.state <= e.limits.MaxStateBytes && e.result <= 2*e.limits.MaxResultBytes {
		return
	}
	e.trimAll()
	// A little under the memory bound, so that the next rows do not sort everything again.
	state := e.limits.MaxStateBytes
	if e.state > state/8*7 {
		state = state / 8 * 7
	}
	e.shrink(state, e.limits.MaxResultBytes)
}

// fit cuts the rows to their LIMIT and to the bytes of a result.
func (e *Exec) fit() {
	e.trimAll()
	if e.err == nil {
		e.shrink(e.limits.MaxStateBytes, e.limits.MaxResultBytes)
	}
}

func (e *Exec) trimAll() {
	for _, a := range e.arms {
		if !a.aggregate {
			e.trim(a)
		}
	}
}

// shrink brings the run down to these bytes. A list of rows newest first gives up whole
// milliseconds at its old end, and Studio asks for them with the next page; anything else fails.
// The rows are sorted.
func (e *Exec) shrink(state, result int) {
	for e.state > state || e.result > result {
		var big *armState
		for _, a := range e.arms {
			if !a.aggregate && a.byTime && a.spans() && (big == nil || len(a.rows) > len(big.rows)) {
				big = a
			}
		}
		if big == nil {
			e.err = ErrTooMuch // nothing to give up, or one millisecond alone is too much
			return
		}
		newest := millis(big.rows[0].Order[0].Int)
		n, freedState, freedResult := len(big.rows), 0, 0
		for n > 0 && (e.state-freedState > state || e.result-freedResult > result) {
			oldest := millis(big.rows[n-1].Order[0].Int)
			if oldest == newest {
				break
			}
			for n > 0 && millis(big.rows[n-1].Order[0].Int) == oldest {
				n--
				freedState += big.rows[n].mem
				freedResult += big.rows[n].size
			}
		}
		e.raiseFloor(big, (millis(big.rows[n].Order[0].Int)+1)*1000)
	}
}

// spans reports whether the sorted rows of a list newest first are of more than one millisecond.
func (a *armState) spans() bool {
	return len(a.rows) > 0 && millis(a.rows[0].Order[0].Int) != millis(a.rows[len(a.rows)-1].Order[0].Int)
}

// raiseFloor drops the rows of a older than floor and takes no more of them. a.rows is sorted.
func (e *Exec) raiseFloor(a *armState, floor int64) {
	if a.cut && floor <= a.floor {
		return
	}
	a.floor, a.cut = floor, true
	n := len(a.rows)
	for n > 0 && a.rows[n-1].Order[0].Int < floor {
		n--
	}
	e.release(a.rows[n:])
	clear(a.rows[n:])
	a.rows = a.rows[:n]
	if n < a.keep {
		a.cutoff = nil
	}
}

func (e *Exec) accumulate(a *armState) {
	e.keys = e.keys[:0]
	for _, k := range a.keys {
		e.keys = append(e.keys, k.eval(&e.env))
	}
	if e.env.err != nil {
		return
	}
	g := e.group(a, e.keys)
	if g == nil {
		return
	}
	for i, spec := range a.aggs {
		st := &g.aggs[i]
		if spec.kind == aggRows {
			st.n++
			continue
		}
		v := spec.arg.eval(&e.env)
		if v.Kind == KindNull || e.env.err != nil {
			continue
		}
		switch spec.kind {
		case aggCountIf:
			if v.true() {
				st.n++
			}
		case aggCount:
			st.n++
		case aggDistinct:
			e.addDistinct(st, e.hash(v))
		case aggSum, aggAvg:
			st.n++
			st.sum += v.Int
		case aggMin:
			if st.n == 0 || compare(v, st.min) < 0 {
				e.replace(&st.min, v)
			}
			st.n++
		case aggMax:
			if st.n == 0 || compare(v, st.max) > 0 {
				e.replace(&st.max, v)
			}
			st.n++
		}
	}
	e.bound()
}

// group finds or makes the group of keys; nil when there are too many.
func (e *Exec) group(a *armState, keys []Value) *group {
	var h hash128 // the one group of aggregates without GROUP BY
	if len(keys) > 0 {
		h = e.hash(keys...)
	}
	if g := a.groups[h]; g != nil {
		return g
	}
	if e.groups >= e.limits.MaxGroups {
		e.err = ErrTooMuch
		return nil
	}
	g := &group{keys: slices.Clone(keys), aggs: make([]aggState, len(a.aggs))}
	e.groups++
	e.state += groupBytes + len(a.aggs)*aggBytes
	for _, v := range g.keys {
		e.state += valueMem(v)
	}
	a.groups[h] = g
	e.bound()
	if e.err != nil {
		return nil
	}
	return g
}

func (e *Exec) addDistinct(st *aggState, h hash128) {
	if _, ok := st.set[h]; ok {
		return
	}
	if e.distinct >= e.limits.MaxDistinct {
		e.err = ErrTooMuch
		return
	}
	if st.set == nil {
		st.set = map[hash128]struct{}{}
	}
	st.set[h] = struct{}{}
	e.distinct++
	e.state += setBytes
}

func (e *Exec) replace(dst *Value, v Value) {
	e.state += len(v.Str) - len(dst.Str)
	*dst = v
}

// Continue implements logs.Visitor: it ends a scan only when every SELECT lists the newest rows
// first and has its LIMIT of rows no older than what is left.
func (e *Exec) Continue(olderThan time.Time) bool {
	if e.err != nil {
		return false
	}
	t := olderThan.UnixMicro()
	for _, a := range e.arms {
		if a.aggregate || !a.ordered || !a.byTime {
			return true
		}
		if a.keep <= 0 || a.cut && a.floor >= t {
			continue
		}
		if len(a.rows) < a.keep {
			return true
		}
		e.trim(a)
		if a.rows[a.keep-1].Order[0].Int < t {
			return true
		}
	}
	return false
}

// Since keeps only the rows at or after horizon, for a scan that was cut short there: older rows
// may have gaps between them. It is called after the last Visit and Merge. It reports false, and
// the rows then are not to be used, when a SELECT does not list its rows newest first or groups
// them.
func (e *Exec) Since(horizon time.Time) bool {
	for _, a := range e.arms {
		if a.aggregate || !a.byTime {
			return false
		}
	}
	for _, a := range e.arms {
		a.sortRows()
		e.raiseFloor(a, horizon.UnixMicro())
	}
	return true
}

// Matched is the number of records that passed WHERE.
func (e *Exec) Matched() int64 { return e.matched }

// Rows is the final result. It is never nil without an error.
func (e *Exec) Rows() ([]map[string]any, error) {
	if e.err == nil {
		e.fit()
	}
	if e.err != nil {
		return nil, e.err
	}
	out := []map[string]any{}
	total := 0
	for _, a := range e.arms {
		var cols [][]Value
		if a.aggregate {
			grouped, size, err := e.finish(a, e.limits.MaxResultBytes-total)
			if err != nil {
				return nil, err
			}
			cols, total = grouped, total+size
		} else {
			for _, r := range a.rows {
				cols = append(cols, r.Cols)
				total += r.size
			}
		}
		if total > e.limits.MaxResultBytes {
			return nil, ErrTooMuch
		}
		for _, c := range cols {
			m := make(map[string]any, len(c))
			for i, v := range c {
				m[a.names[i]] = jsonValue(v)
			}
			out = append(out, m)
		}
	}
	return out, nil
}

// finish turns the groups of a into rows: HAVING, ORDER BY, then LIMIT. It also returns their
// size in a result, which may not pass room. A column can be a new copy of a long key, so columns
// are made only for the rows that are returned and are counted one row at a time; the sort keys,
// which every group needs at once, may hold no more than twice the state budget.
func (e *Exec) finish(a *armState, room int) ([][]Value, int, error) {
	type finished struct {
		g     *group
		order []Value
	}
	groups := make([]*group, 0, len(a.groups))
	for _, g := range a.groups {
		groups = append(groups, g)
	}
	if len(groups) == 0 && a.global {
		groups = append(groups, &group{keys: []Value{}, aggs: make([]aggState, len(a.aggs))})
	}
	env := &e.env
	defer func() { env.keys, env.keyIndex, env.aggs = nil, nil, nil }()
	aggs := make([]Value, len(a.aggs))
	// enter makes env evaluate in the group g.
	enter := func(g *group) bool {
		for i, spec := range a.aggs {
			aggs[i] = g.aggs[i].value(spec.kind)
		}
		env.gen++
		env.keys, env.keyIndex, env.aggs = g.keys, a.keyIndex, aggs
		if env.keys == nil {
			env.keys = []Value{}
		}
		return env.alive()
	}
	rows := make([]finished, 0, len(groups))
	held := 0
	for _, g := range groups {
		if !enter(g) {
			return nil, 0, env.err
		}
		if a.having != nil && !a.having.eval(env).true() {
			continue
		}
		r := finished{g: g, order: make([]Value, len(a.order))}
		held += rowBytes
		for i, o := range a.order {
			r.order[i] = o.n.eval(env)
			held += valueMem(r.order[i])
		}
		if held > 2*e.limits.MaxStateBytes {
			return nil, 0, ErrTooMuch
		}
		rows = append(rows, r)
	}
	if env.err != nil {
		return nil, 0, env.err // a pattern of the last group found no time left
	}
	slices.SortFunc(rows, func(x, y finished) int {
		if c := a.compareOrder(x.order, y.order); c != 0 {
			return c
		}
		for i := range x.g.keys {
			if c := compareNullsLast(x.g.keys[i], y.g.keys[i], false); c != 0 {
				return c
			}
		}
		return 0
	})
	var seen map[hash128]bool
	if a.dedupe {
		seen = map[hash128]bool{}
	}
	var out [][]Value
	size := 0
	for _, r := range rows {
		if a.limit >= 0 && len(out) >= a.limit {
			break
		}
		if !enter(r.g) {
			return nil, 0, env.err
		}
		cols := make([]Value, len(a.items))
		for i, n := range a.items {
			cols[i] = n.eval(env)
		}
		if env.err != nil {
			return nil, 0, env.err
		}
		if a.dedupe {
			h := e.hash(cols...)
			if seen[h] {
				continue
			}
			seen[h] = true
		}
		if size += colSizes(a.names, cols); size > room {
			return nil, 0, ErrTooMuch
		}
		out = append(out, cols)
	}
	return out, size, nil
}

func (s *aggState) value(kind aggKind) Value {
	switch kind {
	case aggDistinct:
		return Value{Kind: KindInt, Int: int64(len(s.set))}
	case aggSum:
		return Value{Kind: KindInt, Int: s.sum}
	case aggAvg:
		if s.n == 0 {
			return Value{}
		}
		return floatValue(float64(s.sum) / float64(s.n))
	case aggMin:
		if s.n == 0 {
			return Value{}
		}
		return s.min
	case aggMax:
		if s.n == 0 {
			return Value{}
		}
		return s.max
	}
	return Value{Kind: KindInt, Int: s.n}
}

// jsonValue is v as it goes into the answer.
func jsonValue(v Value) any {
	switch v.Kind {
	case KindInt:
		return v.Int
	case kindFloat:
		return v.float()
	case KindString:
		return v.Str
	case KindTime:
		return time.UnixMicro(v.Int).UTC().Format("2006-01-02T15:04:05.000000Z")
	case KindMap:
		if v.Map == nil {
			return map[string]string{}
		}
		return v.Map
	}
	return nil
}
