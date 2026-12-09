package logql

import (
	"cmp"
	"context"
	"errors"
	"math"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/supavise/supavise/internal/logs"
)

// env is what an expression is evaluated in: a row, or after grouping a group.
type env struct {
	ctx context.Context
	now int64 // unix microseconds
	err error

	rec     *logs.Record
	element Value // of arrayJoin

	gen  uint64 // changes with every row, which empties memo
	memo []memo // one per alias

	// Set after grouping only.
	keys     []Value
	keyIndex map[int]int
	aggs     []Value
}

type memo struct {
	gen uint64
	val Value
}

// alive reports whether the query still has time; it is asked before each pattern.
func (e *env) alive() bool {
	if e.err == nil && e.ctx != nil {
		e.err = e.ctx.Err()
	}
	return e.err == nil
}

func columnFn(bit uint8) func(*env) Value {
	str := func(get func(r *logs.Record) string) func(*env) Value {
		return func(e *env) Value { return Value{Kind: KindString, Str: get(e.rec)} }
	}
	switch bit {
	case colID:
		return str(func(r *logs.Record) string { return r.ID })
	case colTime:
		return func(e *env) Value { return Value{Kind: KindTime, Int: e.rec.Time} }
	case colMessage:
		return str(func(r *logs.Record) string { return r.Message })
	case colSource:
		return str(func(r *logs.Record) string { return string(r.Stream) })
	case colSeverity:
		return str(func(r *logs.Record) string { return r.Severity })
	}
	return func(e *env) Value {
		m := e.rec.Attrs
		if m == nil {
			m = map[string]string{}
		}
		return Value{Kind: KindMap, Map: m}
	}
}

func boolean(b bool) Value {
	v := Value{Kind: KindInt}
	if b {
		v.Int = 1
	}
	return v
}

// truth turns a condition into 1, 0 or NULL.
func truth(v Value) Value {
	switch v.Kind {
	case KindInt:
		return boolean(v.Int != 0)
	case kindFloat:
		return boolean(v.float() != 0)
	}
	return Value{}
}

func (v Value) true() bool {
	t := truth(v)
	return t.Kind == KindInt && t.Int == 1
}

func negate(v Value) Value {
	if v.Kind == KindNull {
		return v
	}
	return boolean(v.Int == 0)
}

func floatValue(f float64) Value { return Value{Kind: kindFloat, Int: int64(math.Float64bits(f))} }

func (v Value) float() float64 {
	if v.Kind == kindFloat {
		return math.Float64frombits(uint64(v.Int))
	}
	return float64(v.Int)
}

// compare orders two values that are not NULL and of comparable types.
func compare(a, b Value) int {
	switch {
	case a.Kind == kindFloat || b.Kind == kindFloat:
		return cmp.Compare(a.float(), b.float())
	case a.Kind != b.Kind:
		return cmp.Compare(a.Kind, b.Kind)
	case a.Kind == KindString:
		return strings.Compare(a.Str, b.Str)
	case a.Kind == KindMap:
		return strings.Compare(string(appendValue(nil, a)), string(appendValue(nil, b)))
	}
	return cmp.Compare(a.Int, b.Int)
}

// compareNullsLast orders a and b the way ORDER BY does: NULL is last in both directions.
func compareNullsLast(a, b Value, desc bool) int {
	switch {
	case a.Kind == KindNull && b.Kind == KindNull:
		return 0
	case a.Kind == KindNull:
		return 1
	case b.Kind == KindNull:
		return -1
	}
	if desc {
		return compare(b, a)
	}
	return compare(a, b)
}

// andFn and orFn follow SQL's three values: NULL decides nothing.
func andFn(args []*node) func(*env) Value {
	return func(e *env) Value {
		null := false
		for _, a := range args {
			switch v := truth(a.eval(e)); {
			case v.Kind == KindNull:
				null = true
			case v.Int == 0:
				return v
			}
		}
		if null {
			return Value{}
		}
		return boolean(true)
	}
}

func orFn(args []*node) func(*env) Value {
	return func(e *env) Value {
		null := false
		for _, a := range args {
			switch v := truth(a.eval(e)); {
			case v.Kind == KindNull:
				null = true
			case v.Int == 1:
				return v
			}
		}
		if null {
			return Value{}
		}
		return boolean(false)
	}
}

func compareFn(op string, a, b *node) func(*env) Value {
	var ok func(int) bool
	switch op {
	case "=":
		ok = func(c int) bool { return c == 0 }
	case "!=":
		ok = func(c int) bool { return c != 0 }
	case "<":
		ok = func(c int) bool { return c < 0 }
	case "<=":
		ok = func(c int) bool { return c <= 0 }
	case ">":
		ok = func(c int) bool { return c > 0 }
	default:
		ok = func(c int) bool { return c >= 0 }
	}
	return func(e *env) Value {
		x, y := a.eval(e), b.eval(e)
		if x.Kind == KindNull || y.Kind == KindNull {
			return Value{}
		}
		return boolean(ok(compare(x, y)))
	}
}

func betweenFn(x, low, high *node, neg bool) func(*env) Value {
	return func(e *env) Value {
		v, l, h := x.eval(e), low.eval(e), high.eval(e)
		if v.Kind == KindNull || l.Kind == KindNull || h.Kind == KindNull {
			return Value{}
		}
		return boolean((compare(v, l) >= 0 && compare(v, h) <= 0) != neg)
	}
}

func inFn(x *node, list []*node, neg bool) func(*env) Value {
	// A list of constants of x's type is looked up, not walked.
	strs, ints := map[string]bool{}, map[int64]bool{}
	var other []*node
	for _, n := range list {
		switch {
		case n.kind == nConst && n.lit.Kind == KindString:
			strs[n.lit.Str] = true
		case n.kind == nConst && n.lit.Kind == KindInt && x.typ == tInt:
			ints[n.lit.Int] = true
		default:
			other = append(other, n)
		}
	}
	return func(e *env) Value {
		v := x.eval(e)
		if v.Kind == KindNull {
			return Value{}
		}
		found := v.Kind == KindString && strs[v.Str] || v.Kind == KindInt && ints[v.Int]
		for i := 0; !found && i < len(other); i++ {
			o := other[i].eval(e)
			found = o.Kind != KindNull && compare(v, o) == 0
		}
		return boolean(found != neg)
	}
}

func caseFn(args []*node, pairs int, els bool) func(*env) Value {
	return func(e *env) Value {
		for i := 0; i < pairs; i += 2 {
			if args[i].eval(e).true() {
				return args[i+1].eval(e)
			}
		}
		if els {
			return args[pairs].eval(e)
		}
		return Value{}
	}
}

func coalesceFn(args []*node) func(*env) Value {
	return func(e *env) Value {
		for _, a := range args {
			if v := a.eval(e); v.Kind != KindNull {
				return v
			}
		}
		return Value{}
	}
}

func nullIfFn(a, b *node) func(*env) Value {
	return func(e *env) Value {
		x, y := a.eval(e), b.eval(e)
		if x.Kind != KindNull && y.Kind != KindNull && compare(x, y) == 0 {
			return Value{}
		}
		return x
	}
}

// scalarFn evaluates the arguments of a function and returns NULL when one of them is.
func scalarFn(args []*node, f func(*env, []Value) Value) func(*env) Value {
	return func(e *env) Value {
		var buf [2]Value
		v := buf[:len(args)]
		for i, a := range args {
			if v[i] = a.eval(e); v[i].Kind == KindNull {
				return Value{}
			}
		}
		return f(e, v)
	}
}

func startOf(unit int64) func(*env, []Value) Value {
	return func(_ *env, v []Value) Value {
		m := v[0].Int % unit
		if m < 0 {
			m += unit
		}
		return Value{Kind: KindTime, Int: v[0].Int - m}
	}
}

func toInt32OrZero(_ *env, v []Value) Value {
	n, err := strconv.ParseInt(v[0].Str, 10, 32)
	if err != nil {
		n = 0
	}
	return Value{Kind: KindInt, Int: n}
}

func upperFn(_ *env, v []Value) Value {
	return Value{Kind: KindString, Str: strings.ToUpper(v[0].Str)}
}

func lowerFn(_ *env, v []Value) Value {
	return Value{Kind: KindString, Str: strings.ToLower(v[0].Str)}
}

func startsWithFn(_ *env, v []Value) Value { return boolean(strings.HasPrefix(v[0].Str, v[1].Str)) }

func fromMicro(_ *env, v []Value) Value { return Value{Kind: KindTime, Int: v[0].Int} }

func toStringFn(_ *env, v []Value) Value {
	x := v[0]
	switch x.Kind {
	case KindInt:
		x = Value{Kind: KindString, Str: strconv.FormatInt(x.Int, 10)}
	case kindFloat:
		x = Value{Kind: KindString, Str: strconv.FormatFloat(x.float(), 'f', -1, 64)}
	case KindTime:
		x = Value{Kind: KindString, Str: time.UnixMicro(x.Int).UTC().Format("2006-01-02 15:04:05.000000")}
	}
	return x
}

// timeLayouts are what a time can be written as. One without a zone is UTC. A fraction of a
// second is accepted after the seconds of every layout.
var timeLayouts = []string{
	time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05",
	"2006-01-02T15:04", "2006-01-02 15:04", "2006-01-02",
}

func parseTime(s string) (int64, bool) {
	for _, layout := range timeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMicro(), true
		}
	}
	return 0, false
}

// matchFn runs a LIKE or a regular expression on the value of x.
func matchFn(x *node, match func(string) bool) func(*env) Value {
	return func(e *env) Value {
		v := x.eval(e)
		if v.Kind != KindString || !e.alive() {
			return Value{}
		}
		return boolean(match(v.Str))
	}
}

// compileRegexp compiles the pattern of match() as ClickHouse does, with "." matching newlines.
// A pattern whose program is large is refused: it could take seconds on one record.
func compileRegexp(pattern string) (*regexp.Regexp, error) {
	parsed, err := syntax.Parse(pattern, syntax.Perl|syntax.DotNL)
	if err != nil {
		return nil, errors.New("not a regular expression: " + shorten(err.Error()))
	}
	prog, err := syntax.Compile(parsed.Simplify())
	if err != nil || len(prog.Inst) > maxProgram {
		return nil, errors.New("the regular expression is too complex")
	}
	return regexp.Compile("(?s)" + pattern)
}

type likeToken struct {
	r    rune
	wild byte // '%', '_' or 0 for the rune r
}

// compileLike returns the matcher of a LIKE pattern: "%" is any run and "_" one character,
// newlines included; "\%", "\_" and "\\" are literals and any other backslash is itself. It does
// not backtrack. fold makes it ILIKE.
func compileLike(pattern string, fold bool) func(string) bool {
	if fold {
		pattern = strings.ToLower(pattern)
	}
	var toks []likeToken
	for i := 0; i < len(pattern); {
		r, size := utf8.DecodeRuneInString(pattern[i:])
		i += size
		switch r {
		case '%', '_':
			toks = append(toks, likeToken{wild: byte(r)})
			continue
		case '\\':
			if i < len(pattern) && (pattern[i] == '%' || pattern[i] == '_' || pattern[i] == '\\') {
				r = rune(pattern[i])
				i++
			}
		}
		toks = append(toks, likeToken{r: r})
	}
	var match func(string) bool
	if slices.ContainsFunc(toks, func(t likeToken) bool { return t.wild == '_' }) {
		match = func(s string) bool { return wildcard(toks, s) }
	} else {
		// Only "%": the literal parts must follow each other.
		parts := []string{""}
		for _, t := range toks {
			if t.wild == '%' {
				parts = append(parts, "")
			} else {
				parts[len(parts)-1] += string(t.r)
			}
		}
		match = func(s string) bool { return segments(parts, s) }
	}
	if !fold {
		return match
	}
	return func(s string) bool { return match(strings.ToLower(s)) }
}

// segments matches parts[0] % parts[1] % ... % parts[n].
func segments(parts []string, s string) bool {
	if len(parts) == 1 {
		return s == parts[0]
	}
	first, last := parts[0], parts[len(parts)-1]
	if len(s) < len(first)+len(last) || !strings.HasPrefix(s, first) || !strings.HasSuffix(s, last) {
		return false
	}
	s = s[len(first) : len(s)-len(last)]
	for _, p := range parts[1 : len(parts)-1] {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return true
}

// wildcard is the two-pointer match: on a mismatch the last "%" takes one more character.
func wildcard(pat []likeToken, s string) bool {
	i, p, star, mark := 0, 0, -1, 0
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case p < len(pat) && pat[p].wild == '%':
			star, mark = p, i
			p++
		case p < len(pat) && (pat[p].wild == '_' || pat[p].r == r):
			i += size
			p++
		case star >= 0:
			_, skip := utf8.DecodeRuneInString(s[mark:])
			mark += skip
			i, p = mark, star+1
		default:
			return false
		}
	}
	for p < len(pat) && pat[p].wild == '%' {
		p++
	}
	return p == len(pat)
}
