package logql

import (
	"strconv"
	"strings"
)

type tokenKind uint8

const (
	tokEOF tokenKind = iota
	tokWord
	tokString
	tokNumber
	tokPunct
)

type token struct {
	kind     tokenKind
	text     string // word, punctuation or number as written; the value of a string
	pos, end int    // byte offsets
}

// lex splits sql into tokens. Comments ("--" to the end of the line) and space are dropped.
func lex(sql string) ([]token, error) {
	if len(sql) > maxSQLBytes {
		return nil, &Error{Pos: maxSQLBytes + 1, Msg: "the query is longer than 128 KiB"}
	}
	var out []token
	i := 0
	for {
		for i < len(sql) {
			c := sql[i]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v' {
				i++
			} else if strings.HasPrefix(sql[i:], "--") {
				if n := strings.IndexByte(sql[i:], '\n'); n >= 0 {
					i += n + 1
				} else {
					i = len(sql)
				}
			} else {
				break
			}
		}
		if len(out) >= maxTokens {
			return nil, &Error{Pos: i + 1, Msg: "the query has too many tokens"}
		}
		if i >= len(sql) {
			return append(out, token{kind: tokEOF, pos: i, end: i}), nil
		}
		start, c := i, sql[i]
		switch {
		case isLetter(c):
			for i < len(sql) && (isLetter(sql[i]) || isDigit(sql[i])) {
				i++
			}
			out = append(out, token{tokWord, sql[start:i], start, i})
		case isDigit(c):
			for i < len(sql) && isDigit(sql[i]) {
				i++
			}
			if i < len(sql) && (isLetter(sql[i]) || sql[i] == '.') {
				return nil, &Error{Pos: start + 1, Msg: "only whole numbers are supported"}
			}
			out = append(out, token{tokNumber, sql[start:i], start, i})
		case c == '\'':
			s, n, ok := unquote(sql[i:])
			if !ok {
				return nil, &Error{Pos: start + 1, Msg: "the string is not closed"}
			}
			if len(s) > maxStringBytes {
				return nil, &Error{Pos: start + 1, Msg: "a string is longer than 16 KiB"}
			}
			i += n
			out = append(out, token{tokString, s, start, i})
		default:
			n := 1
			switch {
			case strings.HasPrefix(sql[i:], "!="), strings.HasPrefix(sql[i:], "<>"),
				strings.HasPrefix(sql[i:], "<="), strings.HasPrefix(sql[i:], ">="):
				n = 2
			case strings.IndexByte("()[],;=<>-*", c) < 0:
				return nil, &Error{Pos: start + 1, Msg: "unexpected character " + strconv.QuoteRune(rune(c))}
			}
			i += n
			out = append(out, token{tokPunct, sql[start:i], start, i})
		}
	}
}

func isLetter(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func isDigit(c byte) bool  { return c >= '0' && c <= '9' }

// unquote reads the single-quoted string s begins with and returns its value and length. The
// escapes are ”, \\, \', \n, \t and \r; any other \x stays as two characters.
func unquote(s string) (string, int, bool) {
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'':
			if i+1 < len(s) && s[i+1] == '\'' {
				b.WriteByte('\'')
				i++
				continue
			}
			return b.String(), i + 1, true
		case c == '\\' && i+1 < len(s):
			i++
			switch s[i] {
			case '\\', '\'':
				b.WriteByte(s[i])
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			default:
				b.WriteByte('\\')
				b.WriteByte(s[i])
			}
		default:
			b.WriteByte(c)
		}
	}
	return "", 0, false
}

type astOp uint8

const (
	astIdent   astOp = iota // s: name
	astAttr                 // log_attributes['s']
	astString               // s
	astNumber               // n
	astNull                 //
	astOr                   // args
	astAnd                  // args
	astNot                  // args[0]
	astCmp                  // s: operator
	astBetween              // args: value, low, high; neg
	astIn                   // args: value, items...; neg
	astLike                 // args[0]; s: pattern; fold: ILIKE; neg
	astIsNull               // args[0]; neg
	astSub                  // args[0] minus n microseconds
	astArray                // args: strings
	astCase                 // args: when, then, ...[, else]
	astCall                 // s: name as written; distinct, star
)

type ast struct {
	op                  astOp
	pos, end            int
	args                []*ast
	s                   string
	n                   int64
	neg, fold           bool
	distinct, star, els bool
}

type orderAST struct {
	e    *ast
	desc bool
}

type itemAST struct {
	e     *ast
	alias string
	pos   int
}

type selectAST struct {
	pos      int
	distinct bool
	items    []itemAST
	where    *ast
	groupBy  []*ast
	having   *ast
	orderBy  []orderAST
	limit    int // -1: none written
}

type parser struct {
	toks  []token
	i     int
	depth int
	end   int // end of the last token taken
}

// reserved words cannot be column or alias names.
var reserved = map[string]bool{
	"select": true, "from": true, "where": true, "group": true, "by": true, "having": true,
	"order": true, "limit": true, "union": true, "as": true, "and": true, "or": true, "not": true,
	"between": true, "in": true, "like": true, "ilike": true, "is": true, "null": true,
	"case": true, "when": true, "then": true, "else": true, "end": true, "distinct": true,
	"asc": true, "desc": true,
}

func parseSQL(sql string) ([]*selectAST, error) {
	toks, err := lex(sql)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks}
	var out []*selectAST
	for {
		s, err := p.parseSelect()
		if err != nil {
			return nil, err
		}
		out = append(out, s)
		if !p.keyword("union") {
			break
		}
		if !p.keyword("all") {
			return nil, p.errorf("only UNION ALL is supported")
		}
		if len(out) == maxArms {
			return nil, p.errorf("more than 16 SELECTs in a UNION ALL")
		}
	}
	p.punct(";")
	if p.peek().kind != tokEOF {
		return nil, p.unexpected("the end of the query")
	}
	return out, nil
}

func (p *parser) peek() token { return p.toks[p.i] }

func (p *parser) next() token {
	t := p.toks[p.i]
	if t.kind != tokEOF {
		p.i++
		p.end = t.end
	}
	return t
}

func (p *parser) isKeyword(k string) bool {
	t := p.peek()
	return t.kind == tokWord && strings.EqualFold(t.text, k)
}

func (p *parser) keyword(k string) bool {
	if p.isKeyword(k) {
		p.next()
		return true
	}
	return false
}

func (p *parser) isPunct(s string) bool {
	t := p.peek()
	return t.kind == tokPunct && t.text == s
}

func (p *parser) punct(s string) bool {
	if p.isPunct(s) {
		p.next()
		return true
	}
	return false
}

func (p *parser) errorf(msg string) error { return &Error{Pos: p.peek().pos + 1, Msg: msg} }

func (p *parser) unexpected(want string) error {
	t := p.peek()
	found := "the end of the query"
	if t.kind == tokString {
		found = "a string"
	} else if t.kind != tokEOF {
		found = strconv.Quote(shorten(t.text))
	}
	return p.errorf("expected " + want + ", found " + found)
}

func shorten(s string) string {
	if len(s) > 40 {
		return s[:40] + "..."
	}
	return s
}

func (p *parser) expectKeyword(k string) error {
	if !p.keyword(k) {
		return p.unexpected(strings.ToUpper(k))
	}
	return nil
}

func (p *parser) expectPunct(s string) error {
	if !p.punct(s) {
		return p.unexpected(strconv.Quote(s))
	}
	return nil
}

// name takes a column or alias name.
func (p *parser) name(what string) (string, error) {
	t := p.peek()
	if t.kind != tokWord || reserved[strings.ToLower(t.text)] {
		return "", p.unexpected(what)
	}
	p.next()
	return t.text, nil
}

func (p *parser) uint(what string) (int64, error) {
	t := p.peek()
	if t.kind != tokNumber {
		return 0, p.unexpected(what)
	}
	n, err := strconv.ParseInt(t.text, 10, 64)
	if err != nil {
		return 0, p.errorf("the number is too large")
	}
	p.next()
	return n, nil
}

func (p *parser) parseSelect() (*selectAST, error) {
	s := &selectAST{pos: p.peek().pos, limit: -1}
	if err := p.expectKeyword("select"); err != nil {
		return nil, err
	}
	s.distinct = p.keyword("distinct")
	for {
		if p.isPunct("*") {
			return nil, p.errorf("SELECT * is not supported; name the columns")
		}
		if len(s.items) == maxItems {
			return nil, p.errorf("more than 64 columns")
		}
		it := itemAST{pos: p.peek().pos}
		e, err := p.expr()
		if err != nil {
			return nil, err
		}
		it.e = e
		if p.keyword("as") {
			if it.alias, err = p.name("a name after AS"); err != nil {
				return nil, err
			}
		}
		s.items = append(s.items, it)
		if !p.punct(",") {
			break
		}
	}
	if err := p.expectKeyword("from"); err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != tokWord || t.text != "logs" {
		return nil, p.unexpected(`the table "logs"`)
	}
	p.next()
	var err error
	if p.keyword("where") {
		if s.where, err = p.expr(); err != nil {
			return nil, err
		}
	}
	if p.keyword("group") {
		if err := p.expectKeyword("by"); err != nil {
			return nil, err
		}
		for {
			if len(s.groupBy) == maxGroupBy {
				return nil, p.errorf("more than 8 GROUP BY expressions")
			}
			e, err := p.expr()
			if err != nil {
				return nil, err
			}
			s.groupBy = append(s.groupBy, e)
			if !p.punct(",") {
				break
			}
		}
	}
	if p.keyword("having") {
		if s.having, err = p.expr(); err != nil {
			return nil, err
		}
	}
	if p.keyword("order") {
		if err := p.expectKeyword("by"); err != nil {
			return nil, err
		}
		for {
			if len(s.orderBy) == maxOrderBy {
				return nil, p.errorf("more than 64 ORDER BY expressions")
			}
			e, err := p.expr()
			if err != nil {
				return nil, err
			}
			o := orderAST{e: e}
			if p.keyword("desc") {
				o.desc = true
			} else {
				p.keyword("asc")
			}
			s.orderBy = append(s.orderBy, o)
			if !p.punct(",") {
				break
			}
		}
	}
	if p.keyword("limit") {
		n, err := p.uint("a number after LIMIT")
		if err != nil {
			return nil, err
		}
		s.limit = int(min(n, 1<<30))
	}
	return s, nil
}

// enter counts one level of nesting.
func (p *parser) enter() error {
	if p.depth++; p.depth > maxDepth {
		return p.errorf("the expression is nested more than 64 deep")
	}
	return nil
}

func (p *parser) expr() (*ast, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	return p.chain("or", astOr, func() (*ast, error) { return p.chain("and", astAnd, p.not) })
}

// chain reads next { word next } into one node.
func (p *parser) chain(word string, op astOp, next func() (*ast, error)) (*ast, error) {
	first, err := next()
	if err != nil || !p.isKeyword(word) {
		return first, err
	}
	n := &ast{op: op, pos: first.pos, args: []*ast{first}}
	for p.keyword(word) {
		a, err := next()
		if err != nil {
			return nil, err
		}
		n.args = append(n.args, a)
	}
	n.end = p.end
	return n, nil
}

func (p *parser) not() (*ast, error) {
	pos := p.peek().pos
	if !p.keyword("not") {
		return p.pred()
	}
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	a, err := p.not()
	if err != nil {
		return nil, err
	}
	return &ast{op: astNot, pos: pos, end: p.end, args: []*ast{a}}, nil
}

func (p *parser) pred() (*ast, error) {
	left, err := p.term()
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind == tokPunct {
		switch t.text {
		case "=", "!=", "<>", "<", "<=", ">", ">=":
			p.next()
			right, err := p.term()
			if err != nil {
				return nil, err
			}
			op := t.text
			if op == "<>" {
				op = "!="
			}
			return &ast{op: astCmp, s: op, pos: left.pos, end: p.end, args: []*ast{left, right}}, nil
		}
		return left, nil
	}
	neg := p.keyword("not")
	switch {
	case p.keyword("between"):
		low, err := p.term()
		if err != nil {
			return nil, err
		}
		if err := p.expectKeyword("and"); err != nil {
			return nil, err
		}
		high, err := p.term()
		if err != nil {
			return nil, err
		}
		return &ast{op: astBetween, neg: neg, pos: left.pos, end: p.end, args: []*ast{left, low, high}}, nil
	case p.keyword("in"):
		if err := p.expectPunct("("); err != nil {
			return nil, err
		}
		n := &ast{op: astIn, neg: neg, pos: left.pos, args: []*ast{left}}
		for {
			if len(n.args) > maxInValues {
				return nil, p.errorf("more than 2000 values in IN")
			}
			v, err := p.expr()
			if err != nil {
				return nil, err
			}
			n.args = append(n.args, v)
			if !p.punct(",") {
				break
			}
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
		n.end = p.end
		return n, nil
	case p.isKeyword("like") || p.isKeyword("ilike"):
		fold := strings.EqualFold(p.next().text, "ilike")
		t := p.peek()
		if t.kind != tokString {
			return nil, p.unexpected("a string pattern")
		}
		p.next()
		return &ast{op: astLike, neg: neg, fold: fold, s: t.text, pos: left.pos, end: p.end, args: []*ast{left}}, nil
	case neg:
		return nil, p.unexpected("BETWEEN, IN, LIKE or ILIKE after NOT")
	case p.keyword("is"):
		not := p.keyword("not")
		if err := p.expectKeyword("null"); err != nil {
			return nil, err
		}
		return &ast{op: astIsNull, neg: not, pos: left.pos, end: p.end, args: []*ast{left}}, nil
	}
	return left, nil
}

// intervalUnits are the units of "- interval n unit", in microseconds.
var intervalUnits = map[string]int64{
	"second": 1e6, "minute": 60e6, "hour": 3600e6, "day": 86400e6,
}

func (p *parser) term() (*ast, error) {
	left, err := p.primary()
	if err != nil || !p.punct("-") {
		return left, err
	}
	if !p.keyword("interval") {
		return nil, p.unexpected("INTERVAL; the only arithmetic is time - interval n unit")
	}
	n, err := p.uint("a number after INTERVAL")
	if err != nil {
		return nil, err
	}
	t := p.peek()
	unit, ok := intervalUnits[strings.ToLower(t.text)]
	if t.kind != tokWord || !ok {
		return nil, p.unexpected("second, minute, hour or day")
	}
	if n > (1<<62)/unit {
		return nil, p.errorf("the interval is too large")
	}
	p.next()
	return &ast{op: astSub, n: n * unit, pos: left.pos, end: p.end, args: []*ast{left}}, nil
}

func (p *parser) primary() (*ast, error) {
	t := p.peek()
	switch t.kind {
	case tokString:
		p.next()
		return &ast{op: astString, s: t.text, pos: t.pos, end: t.end}, nil
	case tokNumber:
		n, err := p.uint("a number")
		if err != nil {
			return nil, err
		}
		return &ast{op: astNumber, n: n, pos: t.pos, end: t.end}, nil
	case tokPunct:
		switch t.text {
		case "(":
			p.next()
			if p.isKeyword("select") {
				return nil, p.errorf("subqueries are not supported")
			}
			e, err := p.expr()
			if err != nil {
				return nil, err
			}
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
			return e, nil
		case "[":
			return p.array()
		}
	case tokWord:
		lower := strings.ToLower(t.text)
		switch lower {
		case "null":
			p.next()
			return &ast{op: astNull, pos: t.pos, end: t.end}, nil
		case "case":
			return p.caseExpr()
		}
		if reserved[lower] {
			break
		}
		p.next()
		if p.punct("(") {
			return p.call(t)
		}
		if p.isPunct("[") {
			if t.text != "log_attributes" {
				return nil, p.errorf("only log_attributes can be indexed")
			}
			p.next()
			k := p.peek()
			if k.kind != tokString {
				return nil, p.unexpected("a string key")
			}
			p.next()
			if err := p.expectPunct("]"); err != nil {
				return nil, err
			}
			return &ast{op: astAttr, s: k.text, pos: t.pos, end: p.end}, nil
		}
		return &ast{op: astIdent, s: t.text, pos: t.pos, end: t.end}, nil
	}
	return nil, p.unexpected("an expression")
}

func (p *parser) array() (*ast, error) {
	n := &ast{op: astArray, pos: p.next().pos}
	for {
		t := p.peek()
		if t.kind != tokString {
			return nil, p.unexpected("a string in the array")
		}
		if len(n.args) == maxArrayJoin {
			return nil, p.errorf("more than 64 elements in an array")
		}
		p.next()
		n.args = append(n.args, &ast{op: astString, s: t.text, pos: t.pos, end: t.end})
		if !p.punct(",") {
			break
		}
	}
	if err := p.expectPunct("]"); err != nil {
		return nil, err
	}
	n.end = p.end
	return n, nil
}

func (p *parser) caseExpr() (*ast, error) {
	n := &ast{op: astCase, pos: p.next().pos}
	if !p.isKeyword("when") {
		return nil, p.unexpected("WHEN")
	}
	for p.keyword("when") {
		when, err := p.expr()
		if err != nil {
			return nil, err
		}
		if err := p.expectKeyword("then"); err != nil {
			return nil, err
		}
		then, err := p.expr()
		if err != nil {
			return nil, err
		}
		n.args = append(n.args, when, then)
	}
	if p.keyword("else") {
		e, err := p.expr()
		if err != nil {
			return nil, err
		}
		n.args, n.els = append(n.args, e), true
	}
	if err := p.expectKeyword("end"); err != nil {
		return nil, err
	}
	n.end = p.end
	return n, nil
}

// call reads the arguments of a function; the name and "(" are taken.
func (p *parser) call(name token) (*ast, error) {
	n := &ast{op: astCall, s: name.text, pos: name.pos}
	switch {
	case p.punct("*"):
		n.star = true
	case !p.isPunct(")"):
		n.distinct = p.keyword("distinct")
		for {
			a, err := p.expr()
			if err != nil {
				return nil, err
			}
			n.args = append(n.args, a)
			if !p.punct(",") {
				break
			}
		}
	}
	if err := p.expectPunct(")"); err != nil {
		return nil, err
	}
	n.end = p.end
	return n, nil
}
