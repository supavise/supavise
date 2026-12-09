package logql

import (
	"slices"
	"strconv"
	"strings"
)

// vtype is the static type of an expression.
type vtype uint8

const (
	tNull vtype = iota
	tInt        // also the 0 and 1 of a comparison
	tFloat
	tString
	tTime
	tMap
	tArray
)

var typeNames = [...]string{"null", "number", "number", "string", "time", "map", "array"}

func (t vtype) String() string { return typeNames[t] }

// The base columns, as bits.
const (
	colID uint8 = 1 << iota
	colTime
	colMessage
	colSource
	colSeverity
	colAttrs
)

var columns = map[string]struct {
	bit uint8
	typ vtype
}{
	"id":             {colID, tString},
	"timestamp":      {colTime, tTime},
	"event_message":  {colMessage, tString},
	"source":         {colSource, tString},
	"severity_text":  {colSeverity, tString},
	"log_attributes": {colAttrs, tMap},
}

// nodeKind is what the planner needs to know about a node.
type nodeKind uint8

const (
	nOther nodeKind = iota
	nColumn
	nConst
	nAlias
	nAnd
	nOr
	nCmp // s: operator
	nBetween
	nIn
	nToString
	nAggregate
)

// node is a checked expression.
type node struct {
	typ  vtype
	id   int // equal for expressions that are written alike once aliases are followed
	kind nodeKind
	s    string
	col  uint8 // the column of an nColumn
	lit  Value // the value of an nConst
	args []*node
	fn   func(*env) Value

	uses   uint8 // columns used anywhere, aggregate arguments included
	hasCol bool  // a column is used outside aggregates
	hasAgg bool
	hasAJ  bool // arrayJoin
	// hasPattern: a LIKE or match is inside, which Plan, having no deadline, does not run.
	hasPattern bool
}

// eval returns the value of n for the row, or after grouping for the group, in env.
func (n *node) eval(e *env) Value {
	if e.keys != nil {
		if i, ok := e.keyIndex[n.id]; ok {
			return e.keys[i]
		}
	}
	return n.fn(e)
}

// constant reports whether n has one value for a whole query.
func (n *node) constant() bool { return !n.hasCol && !n.hasAgg && !n.hasAJ }

type aggKind uint8

const (
	aggRows aggKind = iota // count()
	aggCount
	aggDistinct
	aggCountIf
	aggSum
	aggAvg
	aggMin
	aggMax
)

type aggSpec struct {
	kind aggKind
	arg  *node // nil for aggRows
}

type orderKey struct {
	n    *node
	desc bool
}

// arm is one checked SELECT.
type arm struct {
	names []string
	items []*node
	where *node

	aggregate bool    // GROUP BY, an aggregate or DISTINCT
	keys      []*node // what rows are grouped by
	keyIndex  map[int]int
	aggs      []aggSpec
	global    bool // aggregates without GROUP BY: one row even over nothing
	dedupe    bool // DISTINCT on top of grouping
	having    *node

	order []orderKey // of a SELECT without aggregation and without ORDER BY: timestamp, newest first
	limit int        // -1: none written

	ordered bool // ORDER BY is written
	byTime  bool // the first order key is timestamp DESC
	tie     bool // a page ends on a whole millisecond

	arrayList []string // arrayJoin of a literal
	arrayKeys bool     // arrayJoin(mapKeys(log_attributes))
	hasArray  bool

	listOnly bool // nothing but source is asked
}

// checker checks the SELECTs of one query.
type checker struct {
	sql     string
	ids     map[string]int
	aliases int
	columns map[string]*node
}

// scope is the checker's state for one SELECT.
type scope struct {
	c     *checker
	arm   *arm
	items map[string]*ast // by alias
	done  map[string]*node
	busy  map[string]bool

	aggSlots  map[int]int
	patterns  int
	regexps   int
	arrayJoin bool
}

func check(sql string, selects []*selectAST) (*Query, error) {
	c := &checker{sql: sql, ids: map[string]int{}, columns: map[string]*node{}}
	q := &Query{}
	for _, s := range selects {
		a, err := c.selectArm(s)
		if err != nil {
			return nil, err
		}
		if len(q.arms) > 0 && len(a.items) != len(q.arms[0].items) {
			return nil, &Error{Pos: s.pos + 1, Msg: "every SELECT of a UNION ALL needs the same number of columns"}
		}
		if len(q.arms) > 0 {
			a.names = q.arms[0].names // the first SELECT names the result
		}
		q.arms = append(q.arms, a)
	}
	q.aliases = c.aliases
	return q, nil
}

func fail(a *ast, msg string) error { return &Error{Pos: a.pos + 1, Msg: msg} }

// intern numbers expressions by what they are made of.
func (c *checker) intern(key string, args []*node) int {
	var b strings.Builder
	b.WriteString(key)
	for _, a := range args {
		b.WriteByte(',')
		b.WriteString(strconv.Itoa(a.id))
	}
	k := b.String()
	id, ok := c.ids[k]
	if !ok {
		id = len(c.ids) + 1
		c.ids[k] = id
	}
	return id
}

// node builds a node over args; key says what the node does.
func (c *checker) node(typ vtype, key string, fn func(*env) Value, args ...*node) *node {
	n := &node{typ: typ, fn: fn, args: args, id: c.intern(key, args)}
	for _, a := range args {
		n.uses |= a.uses
		n.hasCol = n.hasCol || a.hasCol
		n.hasAgg = n.hasAgg || a.hasAgg
		n.hasAJ = n.hasAJ || a.hasAJ
		n.hasPattern = n.hasPattern || a.hasPattern
	}
	return n
}

func (c *checker) constant(v Value, typ vtype) *node {
	key := "lit " + strconv.Itoa(int(typ)) + " " + strconv.FormatInt(v.Int, 10) + " " + strconv.Quote(v.Str)
	n := c.node(typ, key, func(*env) Value { return v })
	n.kind, n.lit = nConst, v
	return n
}

func (c *checker) column(name string) *node {
	if n := c.columns[name]; n != nil {
		return n
	}
	col := columns[name]
	n := c.node(col.typ, "col "+name, columnFn(col.bit))
	n.kind, n.col, n.uses, n.hasCol = nColumn, col.bit, col.bit, true
	c.columns[name] = n
	return n
}

func (c *checker) selectArm(s *selectAST) (*arm, error) {
	a := &arm{limit: s.limit, keyIndex: map[int]int{}}
	sc := &scope{c: c, arm: a, items: map[string]*ast{}, done: map[string]*node{}, busy: map[string]bool{}, aggSlots: map[int]int{}}
	seen := map[string]bool{}
	for _, it := range s.items {
		name := it.alias
		if name == "" {
			name = strings.TrimSpace(c.sql[it.e.pos:it.e.end])
		} else {
			sc.items[name] = it.e
		}
		if seen[name] {
			return nil, &Error{Pos: it.pos + 1, Msg: "two columns are named " + strconv.Quote(shorten(name))}
		}
		seen[name] = true
		a.names = append(a.names, name)
	}
	for _, it := range s.items {
		var n *node
		var err error
		if it.alias != "" {
			n, err = sc.alias(it.alias, it.e)
		} else {
			n, err = sc.item(it.e)
		}
		if err != nil {
			return nil, err
		}
		if n.typ == tArray {
			return nil, fail(it.e, "an array is allowed only inside arrayJoin")
		}
		a.items = append(a.items, n)
	}
	if s.where != nil {
		n, err := sc.predicate(s.where, false)
		if err != nil {
			return nil, err
		}
		if n.hasAgg {
			return nil, fail(s.where, "aggregates are not allowed in WHERE; use HAVING")
		}
		if n.hasAJ {
			return nil, fail(s.where, "WHERE cannot use arrayJoin: it applies after WHERE")
		}
		a.where = n
	}
	const positional = "a column number is not supported in GROUP BY or ORDER BY; name the column"
	for _, g := range s.groupBy {
		if g.op == astNumber {
			return nil, fail(g, positional)
		}
		n, err := sc.expr(g, true)
		if err != nil {
			return nil, err
		}
		if n.hasAgg {
			return nil, fail(g, "aggregates are not allowed in GROUP BY")
		}
		if n.typ == tMap || n.typ == tArray {
			return nil, fail(g, "cannot group by a "+n.typ.String())
		}
		a.addKey(n)
	}
	if s.having != nil {
		n, err := sc.predicate(s.having, true)
		if err != nil {
			return nil, err
		}
		a.having = n
	}
	var orderASTs []*ast
	for _, o := range s.orderBy {
		if o.e.op == astNumber {
			return nil, fail(o.e, positional)
		}
		n, err := sc.expr(o.e, true)
		if err != nil {
			return nil, err
		}
		if n.typ == tMap || n.typ == tArray {
			return nil, fail(o.e, "cannot order by a "+n.typ.String())
		}
		a.order = append(a.order, orderKey{n, o.desc})
		orderASTs = append(orderASTs, o.e)
	}
	a.ordered = len(a.order) > 0

	grouped := len(s.groupBy) > 0 || len(a.aggs) > 0
	a.aggregate = grouped || s.distinct
	if a.having != nil && !grouped {
		return nil, fail(s.having, "HAVING needs GROUP BY or an aggregate")
	}
	if a.aggregate {
		a.global = len(s.groupBy) == 0 && len(a.aggs) > 0
		if s.distinct && !grouped {
			for i, n := range a.items {
				if n.typ == tMap {
					return nil, fail(s.items[i].e, "cannot select a map DISTINCT")
				}
				a.addKey(n)
			}
		} else {
			a.dedupe = s.distinct
		}
		if err := a.covered(s, orderASTs); err != nil {
			return nil, err
		}
	} else {
		timestamp := c.column("timestamp")
		if !a.ordered {
			a.order = []orderKey{{timestamp, true}}
		}
		a.byTime = a.order[0].n.id == timestamp.id && a.order[0].desc
		id := c.column("id").id
		a.tie = a.ordered && a.byTime && len(a.order) == 1 &&
			slices.ContainsFunc(a.items, func(n *node) bool { return n.id == id })
	}

	var uses uint8
	hasAgg := false
	for _, n := range a.all() {
		uses |= n.uses
		hasAgg = hasAgg || n.hasAgg
	}
	a.listOnly = (s.distinct || len(s.groupBy) > 0) && !hasAgg && !a.hasArray && uses&^colSource == 0
	return a, nil
}

// all returns every expression of the arm.
func (a *arm) all() []*node {
	out := slices.Concat(a.items, a.keys)
	for _, o := range a.order {
		if a.ordered {
			out = append(out, o.n)
		}
	}
	for _, n := range []*node{a.where, a.having} {
		if n != nil {
			out = append(out, n)
		}
	}
	return out
}

func (a *arm) addKey(n *node) {
	if _, ok := a.keyIndex[n.id]; !ok {
		a.keyIndex[n.id] = len(a.keys)
		a.keys = append(a.keys, n)
	}
}

// covered checks that every column of a grouped SELECT, and what HAVING and ORDER BY use,
// follows from the group's keys and aggregates.
func (a *arm) covered(s *selectAST, order []*ast) error {
	memo := map[*node]bool{}
	var covered func(n *node) bool
	covered = func(n *node) bool {
		if v, ok := memo[n]; ok {
			return v
		}
		v := false
		if _, ok := a.keyIndex[n.id]; ok || n.kind == nAggregate || !n.hasCol && !n.hasAJ {
			v = true
		} else if len(n.args) > 0 {
			v = true
			for _, x := range n.args {
				v = covered(x) && v
			}
		}
		memo[n] = v
		return v
	}
	const msg = "a column of a grouped query must be in GROUP BY or inside an aggregate"
	for i, n := range a.items {
		if !covered(n) {
			return fail(s.items[i].e, msg)
		}
	}
	if a.having != nil && !covered(a.having) {
		return fail(s.having, msg)
	}
	for i, o := range a.order {
		if !covered(o.n) {
			return fail(order[i], msg)
		}
	}
	return nil
}

// alias checks the expression an alias names, once. Inside it, columns come before aliases.
func (s *scope) alias(name string, e *ast) (*node, error) {
	if n := s.done[name]; n != nil {
		return n, nil
	}
	if s.busy[name] {
		return nil, fail(e, "the alias "+strconv.Quote(shorten(name))+" refers to itself")
	}
	if len(s.busy) >= maxDepth {
		return nil, fail(e, "aliases refer to each other too deeply")
	}
	s.busy[name] = true
	defer delete(s.busy, name)
	body, err := s.item(e)
	if err != nil {
		return nil, err
	}
	slot := s.c.aliases
	s.c.aliases++
	n := *body
	n.kind, n.args = nAlias, []*node{body}
	n.fn = func(env *env) Value {
		m := &env.memo[slot]
		if m.gen != env.gen {
			m.val, m.gen = body.eval(env), env.gen
		}
		return m.val
	}
	s.done[name] = &n
	return &n, nil
}

// item checks a select item, the one place arrayJoin may be.
func (s *scope) item(e *ast) (*node, error) {
	if e.op != astCall || !strings.EqualFold(e.s, "arrayJoin") {
		return s.expr(e, false)
	}
	if len(e.args) != 1 || e.distinct || e.star {
		return nil, fail(e, "arrayJoin takes one array")
	}
	if s.arrayJoin {
		return nil, fail(e, "only one arrayJoin in a SELECT")
	}
	s.arrayJoin = true
	arg := e.args[0]
	switch {
	case arg.op == astArray:
		for _, x := range arg.args {
			s.arm.arrayList = append(s.arm.arrayList, x.s)
		}
	case arg.op == astCall && strings.EqualFold(arg.s, "mapKeys") && len(arg.args) == 1 && !arg.distinct &&
		arg.args[0].op == astIdent && arg.args[0].s == "log_attributes":
		s.arm.arrayKeys = true
	default:
		return nil, fail(arg, "arrayJoin takes an array of strings or mapKeys(log_attributes)")
	}
	s.arm.hasArray = true
	key := "arrayJoin keys"
	if s.arm.arrayList != nil {
		quoted := make([]string, len(s.arm.arrayList))
		for i, v := range s.arm.arrayList {
			quoted[i] = strconv.Quote(v)
		}
		key = "arrayJoin " + strings.Join(quoted, " ")
	}
	n := s.c.node(tString, key, func(env *env) Value { return env.element })
	n.hasAJ = true
	if s.arm.arrayKeys {
		n.uses = colAttrs
	}
	return n, nil
}

// name resolves a column or alias.
func (s *scope) name(e *ast, aliasFirst bool) (*node, error) {
	body, isAlias := s.items[e.s]
	if isAlias && aliasFirst {
		return s.alias(e.s, body)
	}
	if _, ok := columns[e.s]; ok {
		return s.c.column(e.s), nil
	}
	if isAlias {
		return s.alias(e.s, body)
	}
	return nil, fail(e, "unknown column "+strconv.Quote(shorten(e.s)))
}

// predicate checks an expression used as a condition.
func (s *scope) predicate(e *ast, aliasFirst bool) (*node, error) {
	n, err := s.expr(e, aliasFirst)
	if err != nil {
		return nil, err
	}
	return n, isCondition(e, n)
}

func isCondition(e *ast, n *node) error {
	if n.typ != tInt && n.typ != tFloat && n.typ != tNull {
		return fail(e, "a condition is needed here, not a "+n.typ.String())
	}
	return nil
}

func (s *scope) exprs(list []*ast, aliasFirst bool) ([]*node, error) {
	out := make([]*node, len(list))
	for i, e := range list {
		n, err := s.expr(e, aliasFirst)
		if err != nil {
			return nil, err
		}
		if n.typ == tArray {
			return nil, fail(e, "an array is allowed only inside arrayJoin")
		}
		out[i] = n
	}
	return out, nil
}

// expr checks e. aliasFirst says that a name is an alias before it is a column, as in GROUP BY,
// HAVING and ORDER BY.
func (s *scope) expr(e *ast, aliasFirst bool) (*node, error) {
	c := s.c
	switch e.op {
	case astIdent:
		return s.name(e, aliasFirst)
	case astAttr:
		key := e.s
		n := c.node(tString, "attr "+strconv.Quote(key), func(env *env) Value {
			return Value{Kind: KindString, Str: env.rec.Attrs[key]}
		})
		n.uses, n.hasCol = colAttrs, true
		return n, nil
	case astString:
		return c.constant(Value{Kind: KindString, Str: e.s}, tString), nil
	case astNumber:
		return c.constant(Value{Kind: KindInt, Int: e.n}, tInt), nil
	case astNull:
		return c.constant(Value{}, tNull), nil
	case astArray:
		return nil, fail(e, "an array is allowed only inside arrayJoin")
	case astCall:
		return s.call(e, aliasFirst)
	case astLike:
		return s.like(e, aliasFirst)
	}

	args, err := s.exprs(e.args, aliasFirst)
	if err != nil {
		return nil, err
	}
	switch e.op {
	case astAnd, astOr, astNot:
		for i, a := range args {
			if err := isCondition(e.args[i], a); err != nil {
				return nil, err
			}
		}
		switch e.op {
		case astNot:
			x := args[0]
			return c.node(tInt, "not", func(env *env) Value { return negate(truth(x.eval(env))) }, x), nil
		case astAnd:
			n := c.node(tInt, "and", andFn(args), args...)
			n.kind = nAnd
			return n, nil
		}
		n := c.node(tInt, "or", orFn(args), args...)
		n.kind = nOr
		return n, nil
	case astCmp:
		if err := s.comparable(e.args, args); err != nil {
			return nil, err
		}
		n := c.node(tInt, "cmp "+e.s, compareFn(e.s, args[0], args[1]), args...)
		n.kind, n.s = nCmp, e.s
		return n, nil
	case astBetween:
		if err := s.comparableAll(e.args, args); err != nil {
			return nil, err
		}
		n := c.node(tInt, "between "+strconv.FormatBool(e.neg), betweenFn(args[0], args[1], args[2], e.neg), args...)
		if !e.neg {
			n.kind = nBetween
		}
		return n, nil
	case astIn:
		if err := s.comparableAll(e.args, args); err != nil {
			return nil, err
		}
		n := c.node(tInt, "in "+strconv.FormatBool(e.neg), inFn(args[0], args[1:], e.neg), args...)
		if !e.neg {
			n.kind = nIn
		}
		return n, nil
	case astIsNull:
		x, neg := args[0], e.neg
		return c.node(tInt, "isnull "+strconv.FormatBool(neg), func(env *env) Value {
			return boolean((x.eval(env).Kind == KindNull) != neg)
		}, x), nil
	case astSub:
		x, d := args[0], e.n
		if x.typ == tString && x.kind == nConst {
			if t, ok := parseTime(x.lit.Str); ok {
				x = c.constant(Value{Kind: KindTime, Int: t}, tTime)
			}
		}
		if x.typ != tTime && x.typ != tNull {
			return nil, fail(e, "an interval can be subtracted only from a time")
		}
		return c.node(tTime, "sub "+strconv.FormatInt(d, 10), func(env *env) Value {
			v := x.eval(env)
			if v.Kind != KindTime {
				return Value{}
			}
			v.Int -= d
			return v
		}, x), nil
	case astCase:
		return s.cases(e, args, e.els)
	}
	return nil, fail(e, "unsupported expression")
}

// comparable checks that two expressions can be compared, turning a string literal beside a time
// or a number into one.
func (s *scope) comparable(es []*ast, n []*node) error {
	for i, j := range []int{1, 0} {
		x, other := n[i], n[j]
		if x.typ != tString || x.kind != nConst {
			continue
		}
		switch other.typ {
		case tTime:
			t, ok := parseTime(x.lit.Str)
			if !ok {
				return fail(es[i], "not a time: "+strconv.Quote(shorten(x.lit.Str)))
			}
			n[i] = s.c.constant(Value{Kind: KindTime, Int: t}, tTime)
		case tInt, tFloat:
			v, err := strconv.ParseInt(x.lit.Str, 10, 64)
			if err != nil {
				return fail(es[i], "not a number: "+strconv.Quote(shorten(x.lit.Str)))
			}
			n[i] = s.c.constant(Value{Kind: KindInt, Int: v}, tInt)
		}
	}
	a, b := n[0].typ, n[1].typ
	if a == tMap || b == tMap || a == tArray || b == tArray {
		return fail(es[0], "maps and arrays cannot be compared")
	}
	if a == tNull || b == tNull || a == b || (a == tInt || a == tFloat) && (b == tInt || b == tFloat) {
		return nil
	}
	return fail(es[0], "cannot compare a "+a.String()+" with a "+b.String())
}

// comparableAll checks every value after the first against the first, as IN and BETWEEN compare
// them. It goes twice: a literal on the left that a later value turns into a number or a time
// leaves the values before it still to turn.
func (s *scope) comparableAll(es []*ast, n []*node) error {
	for range 2 {
		for i := 1; i < len(n); i++ {
			pair := []*node{n[0], n[i]}
			if err := s.comparable([]*ast{es[0], es[i]}, pair); err != nil {
				return err
			}
			n[0], n[i] = pair[0], pair[1]
		}
	}
	return nil
}

// unify returns the type of a value that is one of ns.
func unify(es []*ast, ns []*node) (vtype, error) {
	t := tNull
	for i, n := range ns {
		switch {
		case n.typ == tArray:
			return 0, fail(es[i], "an array is allowed only inside arrayJoin")
		case n.typ == tNull || n.typ == t:
		case t == tNull:
			t = n.typ
		case (t == tInt || t == tFloat) && (n.typ == tInt || n.typ == tFloat):
			t = tFloat
		default:
			return 0, fail(es[i], "the branches are a "+t.String()+" and a "+n.typ.String())
		}
	}
	return t, nil
}

// cases builds CASE and multiIf: args are condition and value pairs, then the other value when
// els is set.
func (s *scope) cases(e *ast, args []*node, els bool) (*node, error) {
	pairs := len(args)
	var results []*node
	var resultASTs []*ast
	if els {
		pairs--
	}
	for i := 0; i < pairs; i += 2 {
		if err := isCondition(e.args[i], args[i]); err != nil {
			return nil, err
		}
		results, resultASTs = append(results, args[i+1]), append(resultASTs, e.args[i+1])
	}
	if els {
		results, resultASTs = append(results, args[pairs]), append(resultASTs, e.args[pairs])
	}
	typ, err := unify(resultASTs, results)
	if err != nil {
		return nil, err
	}
	return s.c.node(typ, "case "+strconv.FormatBool(els), caseFn(args, pairs, els), args...), nil
}

// functions are the scalar functions with a fixed number of arguments of fixed types.
var functions = map[string]struct {
	args   []vtype // tNull: any scalar
	result vtype
	fn     func(env *env, v []Value) Value
}{
	"tostartofminute":          {[]vtype{tTime}, tTime, startOf(60e6)},
	"tostartofhour":            {[]vtype{tTime}, tTime, startOf(3600e6)},
	"tostartofday":             {[]vtype{tTime}, tTime, startOf(86400e6)},
	"toint32orzero":            {[]vtype{tString}, tInt, toInt32OrZero},
	"upper":                    {[]vtype{tString}, tString, upperFn},
	"lower":                    {[]vtype{tString}, tString, lowerFn},
	"tostring":                 {[]vtype{tNull}, tString, toStringFn},
	"startswith":               {[]vtype{tString, tString}, tInt, startsWithFn},
	"fromunixtimestamp64micro": {[]vtype{tInt}, tTime, fromMicro},
}

var aggregates = map[string]aggKind{
	"count": aggCount, "countif": aggCountIf, "sum": aggSum, "avg": aggAvg, "min": aggMin, "max": aggMax,
}

func (s *scope) call(e *ast, aliasFirst bool) (*node, error) {
	c := s.c
	name := strings.ToLower(e.s)
	if kind, ok := aggregates[name]; ok {
		return s.aggregate(e, kind, aliasFirst)
	}
	if e.distinct || e.star {
		return nil, fail(e, "DISTINCT and * are only for count")
	}
	switch name {
	case "arrayjoin":
		return nil, fail(e, "arrayJoin must be a whole select item")
	case "mapkeys":
		return nil, fail(e, "mapKeys is supported only inside arrayJoin")
	case "map":
		if len(e.args) != 0 {
			return nil, fail(e, "only the empty map() is supported")
		}
		empty := map[string]string{}
		return c.node(tMap, "map", func(*env) Value { return Value{Kind: KindMap, Map: empty} }), nil
	case "now":
		if len(e.args) != 0 {
			return nil, fail(e, "now takes no argument")
		}
		return c.node(tTime, "now", func(env *env) Value { return Value{Kind: KindTime, Int: env.now} }), nil
	}
	args, err := s.exprs(e.args, aliasFirst)
	if err != nil {
		return nil, err
	}
	arity := func(ok bool, want string) error {
		if ok {
			return nil
		}
		return fail(e, e.s+" takes "+want)
	}
	want := func(i int, t vtype) error {
		if args[i].typ != t && args[i].typ != tNull {
			return fail(e.args[i], e.s+" needs a "+t.String()+" here, not a "+args[i].typ.String())
		}
		return nil
	}
	switch name {
	case "if":
		if err := arity(len(args) == 3, "a condition and two values"); err != nil {
			return nil, err
		}
		return s.cases(e, args, true)
	case "multiif":
		if err := arity(len(args) >= 3 && len(args)%2 == 1, "condition and value pairs and a last value"); err != nil {
			return nil, err
		}
		return s.cases(e, args, true)
	case "coalesce":
		if err := arity(len(args) >= 1, "one value or more"); err != nil {
			return nil, err
		}
		typ, err := unify(e.args, args)
		if err != nil {
			return nil, err
		}
		return c.node(typ, "coalesce", coalesceFn(args), args...), nil
	case "nullif":
		if err := arity(len(args) == 2, "two values"); err != nil {
			return nil, err
		}
		if err := s.comparable(e.args, args); err != nil {
			return nil, err
		}
		return c.node(args[0].typ, "nullif", nullIfFn(args[0], args[1]), args...), nil
	case "match":
		if err := arity(len(args) == 2 && e.args[1].op == astString, "a string and a pattern literal"); err != nil {
			return nil, err
		}
		if err := want(0, tString); err != nil {
			return nil, err
		}
		if s.regexps++; s.regexps > maxRegexps {
			return nil, fail(e, "more than 8 match() in a SELECT")
		}
		if err := s.pattern(e, e.args[1].s); err != nil {
			return nil, err
		}
		re, err := compileRegexp(e.args[1].s)
		if err != nil {
			return nil, fail(e.args[1], err.Error())
		}
		n := c.node(tInt, "match", matchFn(args[0], re.MatchString), args...)
		n.hasPattern = true
		return n, nil
	case "parsedatetime64besteffort":
		ok := len(args) >= 1 && len(args) <= 3 &&
			(len(args) < 2 || e.args[1].op == astNumber) &&
			(len(args) < 3 || e.args[2].op == astString && strings.EqualFold(e.args[2].s, "UTC"))
		if err := arity(ok, "a string, a precision and 'UTC'"); err != nil {
			return nil, err
		}
		if err := want(0, tString); err != nil {
			return nil, err
		}
		if args[0].kind == nConst && args[0].typ == tString {
			t, ok := parseTime(args[0].lit.Str)
			if !ok {
				return nil, fail(e.args[0], "not a time: "+strconv.Quote(shorten(args[0].lit.Str)))
			}
			return c.constant(Value{Kind: KindTime, Int: t}, tTime), nil
		}
		x := args[0]
		return c.node(tTime, "parsetime", func(env *env) Value {
			if v := x.eval(env); v.Kind == KindString {
				if t, ok := parseTime(v.Str); ok {
					return Value{Kind: KindTime, Int: t}
				}
			}
			return Value{}
		}, x), nil
	}
	f, ok := functions[name]
	if !ok {
		return nil, fail(e, "unsupported function "+strconv.Quote(shorten(e.s)))
	}
	if err := arity(len(args) == len(f.args), strconv.Itoa(len(f.args))+" argument(s)"); err != nil {
		return nil, err
	}
	for i, t := range f.args {
		if t == tNull {
			if args[i].typ == tMap {
				return nil, fail(e.args[i], e.s+" does not take a map")
			}
		} else if err := want(i, t); err != nil {
			return nil, err
		}
	}
	n := c.node(f.result, name, scalarFn(args, f.fn), args...)
	if name == "tostring" {
		n.kind = nToString
	}
	return n, nil
}

// pattern counts a LIKE or match of the SELECT and bounds its text.
func (s *scope) pattern(e *ast, p string) error {
	if s.patterns++; s.patterns > maxPatterns {
		return fail(e, "more than 16 LIKE and match() in a SELECT")
	}
	if len(p) > maxPatternBytes {
		return fail(e, "a pattern is longer than 1 KiB")
	}
	return nil
}

func (s *scope) like(e *ast, aliasFirst bool) (*node, error) {
	args, err := s.exprs(e.args, aliasFirst)
	if err != nil {
		return nil, err
	}
	if args[0].typ != tString && args[0].typ != tNull {
		return nil, fail(e, "LIKE needs a string, not a "+args[0].typ.String())
	}
	if err := s.pattern(e, e.s); err != nil {
		return nil, err
	}
	match := compileLike(e.s, e.fold)
	key := "like " + strconv.FormatBool(e.fold) + " " + strconv.Quote(e.s)
	n := s.c.node(tInt, key, matchFn(args[0], match), args[0])
	n.hasPattern = true
	if e.neg {
		x := n
		n = s.c.node(tInt, "not", func(env *env) Value { return negate(truth(x.eval(env))) }, x)
	}
	return n, nil
}

func (s *scope) aggregate(e *ast, kind aggKind, aliasFirst bool) (*node, error) {
	name := strings.ToLower(e.s)
	switch {
	case e.star && (kind != aggCount || e.distinct):
		return nil, fail(e, "* is only for count(*)")
	case e.distinct && (kind != aggCount || len(e.args) != 1):
		return nil, fail(e, "DISTINCT is only for count(DISTINCT x)")
	case kind == aggCount && len(e.args) == 0:
		kind = aggRows
	case len(e.args) != 1:
		return nil, fail(e, e.s+" takes one argument")
	case e.distinct:
		kind = aggDistinct
	}
	spec := aggSpec{kind: kind}
	typ := tInt
	var args []*node
	if kind != aggRows {
		var err error
		if args, err = s.exprs(e.args, aliasFirst); err != nil {
			return nil, err
		}
		x := args[0]
		if x.hasAgg {
			return nil, fail(e, "aggregates cannot be nested")
		}
		switch kind {
		case aggCountIf:
			if err := isCondition(e.args[0], x); err != nil {
				return nil, err
			}
		case aggSum, aggAvg:
			if x.typ != tInt && x.typ != tNull {
				return nil, fail(e.args[0], name+" needs a number")
			}
			if kind == aggAvg {
				typ = tFloat
			}
		case aggMin, aggMax:
			if x.typ == tMap {
				return nil, fail(e.args[0], name+" does not take a map")
			}
			typ = x.typ
		default:
			if x.typ == tMap {
				return nil, fail(e.args[0], "count does not take a map")
			}
		}
		spec.arg = x
	}
	n := s.c.node(typ, "agg "+strconv.Itoa(int(kind)), nil, args...)
	slot, ok := s.aggSlots[n.id]
	if !ok {
		slot = len(s.arm.aggs)
		s.aggSlots[n.id] = slot
		s.arm.aggs = append(s.arm.aggs, spec)
	}
	n.fn = func(env *env) Value { return env.aggs[slot] }
	// The arguments are of the rows, not of the group: they are not part of the node's tree.
	n.kind, n.args, n.hasCol, n.hasAJ, n.hasAgg = nAggregate, nil, false, false, true
	return n, nil
}
