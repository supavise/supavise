package logql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/logs"
)

// rec is a record at testNow minus ago.
func rec(stream logs.Stream, ago time.Duration, n int, msg string, attrs ...string) logs.Record {
	at := testNow.Add(-ago)
	r := logs.Record{Time: at.UnixMicro(), ID: logs.NewID(at, uint64(n)), Stream: stream,
		Severity: logs.Info, Message: msg, Attrs: map[string]string{}}
	for i := 0; i+1 < len(attrs); i += 2 {
		r.Attrs[attrs[i]] = attrs[i+1]
	}
	return r
}

func column(rows []map[string]any, name string) []any {
	out := make([]any, len(rows))
	for i, r := range rows {
		out[i] = r[name]
	}
	return out
}

func TestRefused(t *testing.T) {
	where := func(w string) string { return "select id from logs where " + w }
	cases := map[string]string{
		"empty":            "",
		"not select":       "delete from logs",
		"star":             "select * from logs",
		"other table":      "select id from postgres_logs",
		"join":             "select id from logs join logs on 1",
		"subquery":         "select id from logs where id in (select id from logs)",
		"cte":              "with a as (select 1) select id from a",
		"union distinct":   "select id from logs union select id from logs",
		"union width":      "select id from logs union all select id, source from logs",
		"trailing":         "select id from logs; select id from logs",
		"unterminated":     "select 'x from logs",
		"unknown column":   "select nope from logs",
		"unknown function": "select JSONExtractString(event_message, 'a') from logs",
		"unknown index":    "select event_message['a'] from logs",
		"own alias":        "select a as a from logs",
		"alias cycle":      "select upper(b) as a, upper(a) as b from logs",
		"agg in where":     where("count() > 1"),
		"agg alias where":  "select count() as n from logs where n > 1",
		"nested agg":       "select count(count()) from logs",
		"not grouped":      "select id, count() from logs",
		"order not group":  "select count() from logs order by id",
		"having alone":     "select id from logs having id = 'a'",
		"two arrayJoin":    "select arrayJoin(['a']) as a, arrayJoin(['b']) as b from logs",
		"arrayJoin inside": "select upper(arrayJoin(['a'])) from logs",
		"arrayJoin where":  "select arrayJoin(['a']) as a from logs where a = 'a'",
		"bare array":       "select ['a'] from logs",
		"mapKeys":          "select mapKeys(log_attributes) from logs",
		"map args":         "select map('a', 'b') from logs",
		"types":            where("id = 1"),
		"bad time":         where("timestamp > 'yesterday'"),
		"string condition": where("event_message"),
		"like non-string":  where("timestamp like 'a'"),
		"mixed case":       "select case when 1 then 'a' else 2 end from logs",
		"match variable":   where("match(id, event_message)"),
		"bad regexp":       where("match(id, '(')"),
		"large program":    where("match(id, '" + strings.Repeat("(?:.?){1000}", 85) + "')"),
		"large program 2":  where("match(id, 'a{600}b{600}')"),
		"long pattern":     where("id like '" + strings.Repeat("a", 1025) + "'"),
		"9 match":          where(strings.Repeat("match(id, 'a') or ", 8) + "match(id, 'a')"),
		"long string":      where("id = '" + strings.Repeat("a", 16<<10+1) + "'"),
		"order by number":  "select id from logs order by 1",
		"group by number":  "select source, count() from logs group by 1",
		"in types":         where("'5' in ('x', toInt32OrZero(id))"),
		"17 like":          where(strings.Repeat("id like 'a' or ", 16) + "id like 'a'"),
		"65 items":         "select " + manyItems(65) + " from logs",
		"65 array":         "select arrayJoin([" + strings.Repeat("'a',", 64) + "'a']) as a from logs",
		"9 group by":       "select count() from logs group by 'a','b','c','d','e','f','g','h','i'",
		"2001 in":          where("id in (" + strings.Repeat("'a',", 2000) + "'a')"),
		"17 arms":          strings.Repeat("select id from logs union all ", 16) + "select id from logs",
		"depth parens":     where(strings.Repeat("(", 70) + "1" + strings.Repeat(")", 70)),
		"depth not":        where(strings.Repeat("not ", 70) + "1"),
		"too long":         "select id from logs --" + strings.Repeat("x", 129<<10),
		"too many tokens":  where(strings.Repeat("1 or ", 17000) + "1"),
		"interval type":    where("id - interval 1 hour = 'a'"),
		"huge interval":    where("timestamp > now() - interval 999999999999 day"),
		"duplicate names":  "select id, source as id from logs",
	}
	for name, sql := range cases {
		_, err := Parse(sql)
		var e *Error
		if !errors.As(err, &e) {
			t.Errorf("%s: err = %v, want a refusal", name, err)
			continue
		}
		if e.Pos < 1 || !strings.Contains(err.Error(), fmt.Sprintf("position %d: ", e.Pos)) ||
			!strings.HasSuffix(err.Error(), "\n"+supported) {
			t.Errorf("%s: error %q", name, err)
		}
	}
}

func manyItems(n int) string {
	items := make([]string, n)
	for i := range items {
		items[i] = fmt.Sprintf("id as c%d", i)
	}
	return strings.Join(items, ", ")
}

func TestLimitsAccepted(t *testing.T) {
	for _, sql := range []string{
		"select " + manyItems(64) + " from logs",
		"select arrayJoin([" + strings.Repeat("'a',", 63) + "'a']) as a from logs",
		"select count() from logs group by 'a','b','c','d','e','f','g','h'",
		"select id from logs where id in (" + strings.Repeat("'a',", 1999) + "'a')",
		strings.Repeat("select id from logs union all ", 15) + "select id from logs;",
		// OR and AND chains are not nesting.
		"select id from logs where " + strings.Repeat("1 or ", 500) + "0",
		"SeLeCt id FrOm logs -- a comment\nWhErE source = 'edge_logs' LIMIT 5 ;",
	} {
		mustParse(t, sql)
	}
}

// 64 aliases that each use the next twice would be 2^63 evaluations without memoizing.
func TestAliasChain(t *testing.T) {
	items := make([]string, 64)
	for i := range 63 {
		items[i] = fmt.Sprintf("if(a%d = a%d, a%d, a%d) as a%d", i+1, i+1, i+1, i+1, i)
	}
	items[63] = "event_message as a63"
	sql := "select " + strings.Join(items, ", ") + " from logs where a0 = 'x' order by a0"
	rows := run(t, sql, []logs.Record{rec(logs.Edge, time.Minute, 1, "x")})
	if len(rows) != 1 || rows[0]["a0"] != "x" {
		t.Fatalf("rows %v", rows)
	}
	grouped := "select " + strings.Join(items, ", ") + ", count() as n from logs group by a63 having a0 = 'x' and a0 is not null"
	if _, err := Parse(grouped); err == nil {
		t.Fatal("65 items accepted")
	}
	items[62] = "count() as n"
	items[61] = "if(a63 = a63, a63, a63) as a61"
	rows = run(t, "select "+strings.Join(items, ", ")+" from logs group by a63 having a0 = 'x'",
		[]logs.Record{rec(logs.Edge, time.Minute, 1, "x")})
	if len(rows) != 1 || rows[0]["a0"] != "x" || rows[0]["n"] != int64(1) {
		t.Fatalf("grouped rows %v", rows)
	}
}

func TestPatterns(t *testing.T) {
	msg := "first line\nSELECT it's 50% \\ done_x\nlast ÉTÉ"
	recs := []logs.Record{rec(logs.Postgres, time.Minute, 1, msg)}
	for pattern, want := range map[string]bool{
		`event_message like '%first%last%'`:         true,
		`event_message like 'first line_SELECT%'`:   true,
		`event_message like 'first%'`:               true,
		`event_message like 'First%'`:               false,
		`event_message ilike 'FIRST%été'`:           true,
		`event_message like '%été'`:                 false,
		`event_message like '%_T_'`:                 true,
		`event_message ilike '%it''s 50% \\ done%'`: true,
		`event_message like '%50\% \\ done\_x%'`:    true,
		`event_message like '%50\_%'`:               false,
		`event_message like '%done\%%'`:             false,
		`event_message like '%\ done%'`:             true,
		`event_message not like '%first%'`:          false,
		`event_message like '%'`:                    true,
		`event_message like ''`:                     false,
		`match(event_message, 'line.SELECT')`:       true,
		`match(event_message, 'first.*last')`:       true,
		`match(event_message, '50% \\\\ done')`:     true,
		`match(event_message, '\\bdone_x\\b')`:      true,
		`match(event_message, '^last')`:             false,
		`startsWith(event_message, 'first')`:        true,
		`log_attributes['nope'] = ''`:               true,
		`log_attributes['nope'] like '%'`:           true,
	} {
		got := len(run(t, "select id from logs where "+pattern, recs)) == 1
		if got != want {
			t.Errorf("%s = %v", pattern, got)
		}
	}
}

// The matcher agrees with the pattern written as a regular expression.
func TestLikeAgainstRegexp(t *testing.T) {
	alphabet := []string{"a", "b", "é", "\n", "%", "_", `\`}
	r := rand.New(rand.NewPCG(1, 2))
	word := func(max int) string {
		var b strings.Builder
		for range r.IntN(max) {
			b.WriteString(alphabet[r.IntN(len(alphabet))])
		}
		return b.String()
	}
	for range 20000 {
		pattern, s := word(9), word(12)
		var re strings.Builder
		re.WriteString(`(?s)^`)
		runes := []rune(pattern)
		for i := 0; i < len(runes); i++ {
			switch c := runes[i]; {
			case c == '%':
				re.WriteString(".*")
			case c == '_':
				re.WriteString(".")
			case c == '\\' && i+1 < len(runes) && strings.ContainsRune(`%_\`, runes[i+1]):
				i++
				re.WriteString(regexp.QuoteMeta(string(runes[i])))
			default:
				re.WriteString(regexp.QuoteMeta(string(c)))
			}
		}
		re.WriteString("$")
		want := regexp.MustCompile(re.String()).MatchString(s)
		if got := compileLike(pattern, false)(s); got != want {
			t.Fatalf("%q LIKE %q = %v", s, pattern, got)
		}
	}
}

func TestValues(t *testing.T) {
	recs := []logs.Record{
		rec(logs.Edge, 90*time.Second, 1, "a", "response.status_code", "503", "k", "v"),
		rec(logs.Edge, 3*time.Hour, 2, "b", "response.status_code", "oops"),
	}
	rows := run(t, `select timestamp, toStartOfHour(timestamp) as h, toStartOfDay(timestamp) as d,
		toInt32OrZero(log_attributes['response.status_code']) as s, toString(1) as one, null as nothing,
		map() as m, log_attributes, upper(source) as u, nullIf(log_attributes['k'], '') as k,
		coalesce(nullIf(log_attributes['k'], ''), severity_text) as c, null = 1 as n,
		not (null = 1) as nn, null is null as isn, (null = 1) or 1 as o, (null = 1) and 0 as a,
		multiIf(0, 'x', null, 'y', 'z') as mi, case when source = 'x' then 1 end as nocase
		from logs`, recs)
	want := map[string]any{
		"timestamp": "2026-12-08T11:58:30.000000Z", "h": "2026-12-08T11:00:00.000000Z",
		"d": "2026-12-08T00:00:00.000000Z", "s": int64(503), "one": "1", "nothing": nil,
		"m": map[string]string{}, "log_attributes": recs[0].Attrs, "u": "EDGE_LOGS", "k": "v", "c": "v",
		"n": nil, "nn": nil, "isn": int64(1), "o": int64(1), "a": int64(0), "mi": "z", "nocase": nil,
	}
	if !reflect.DeepEqual(rows[0], want) {
		t.Fatalf("got %#v", rows[0])
	}
	if rows[1]["s"] != int64(0) || rows[1]["k"] != nil || rows[1]["c"] != "INFO" {
		t.Fatalf("second row %#v", rows[1])
	}

	rows = run(t, `select count() as n, count(*) as star, max(timestamp) as last, min(timestamp) as first,
		min(event_message) as lo, max(toInt32OrZero(log_attributes['response.status_code'])) as hi,
		sum(toInt32OrZero(log_attributes['response.status_code'])) as total,
		avg(toInt32OrZero(log_attributes['response.status_code'])) as mean,
		count(nullIf(log_attributes['k'], '')) as ks, count(distinct source) as sources,
		countIf(event_message = 'a') as as_, toString(count()) as text from logs`, recs)
	want = map[string]any{
		"n": int64(2), "star": int64(2), "last": "2026-12-08T11:58:30.000000Z", "first": "2026-12-08T09:00:00.000000Z",
		"lo": "a", "hi": int64(503), "total": int64(503), "mean": 251.5, "ks": int64(1), "sources": int64(1),
		"as_": int64(1), "text": "2",
	}
	if len(rows) != 1 || !reflect.DeepEqual(rows[0], want) {
		t.Fatalf("got %#v", rows)
	}

	// An aggregate over nothing is one row; a grouped one is none.
	rows = run(t, "select 'k' as k, count() as n, max(timestamp) as t, sum(1) as s, avg(1) as a from logs where 0", recs)
	if want := []map[string]any{{"k": "k", "n": int64(0), "t": nil, "s": int64(0), "a": nil}}; !reflect.DeepEqual(rows, want) {
		t.Fatalf("got %#v", rows)
	}
	if rows = run(t, "select source, count() from logs where 0 group by source", recs); len(rows) != 0 || rows == nil {
		t.Fatalf("got %#v", rows)
	}
	rows = run(t, "select source, count() from logs group by source", recs)
	if len(rows) != 1 || rows[0]["count()"] != int64(2) {
		t.Fatalf("unaliased names: %#v", rows)
	}

	for sql, want := range map[string]int{
		"timestamp >= now() - interval 2 hour":                                   1,
		"timestamp < '2026-12-08 10:00:00'":                                      1,
		"timestamp between '2026-12-08T09:00:00Z' and '2026-12-08'":              0,
		"timestamp = fromUnixTimestamp64Micro(1796720400000000)":                 1,
		"timestamp > parseDateTime64BestEffort('2026-12-08 11:00:00', 9, 'UTC')": 1,
		"toInt32OrZero(log_attributes['response.status_code']) = '503'":          1,
		"event_message not in ('a')":                                             1,
		"event_message in (severity_text, 'b')":                                  1,
	} {
		if got := len(run(t, "select id from logs where "+sql, recs)); got != want {
			t.Errorf("%s: %d rows, want %d", sql, got, want)
		}
	}
}

func TestGroups(t *testing.T) {
	var recs []logs.Record
	for i := range 30 {
		recs = append(recs, rec(logs.Edge, time.Duration(i)*time.Second, i, "m",
			"p", fmt.Sprint("/", i%3), "s", fmt.Sprint(i%2)))
	}
	rows := run(t, "select log_attributes['p'] as p, count() as n from logs group by p having n > 0 order by p desc limit 2", recs)
	if !reflect.DeepEqual(column(rows, "p"), []any{"/2", "/1"}) {
		t.Fatalf("got %v", rows)
	}
	rows = run(t, "select distinct log_attributes['s'] as s from logs order by s", recs)
	if !reflect.DeepEqual(column(rows, "s"), []any{"0", "1"}) {
		t.Fatalf("got %v", rows)
	}
	rows = run(t, "select distinct count() as n from logs group by log_attributes['p']", recs)
	if len(rows) != 1 || rows[0]["n"] != int64(10) {
		t.Fatalf("got %v", rows)
	}
	rows = run(t, "select upper(log_attributes['p']) as u from logs group by log_attributes['p'] order by count() desc, u", recs)
	if len(rows) != 3 {
		t.Fatalf("got %v", rows)
	}
	rows = run(t, "select arrayJoin(['total','p']) as facet, multiIf(facet = 'total', 'all', log_attributes['p']) as value, count() as c from logs group by facet, value order by c desc, value", recs)
	if len(rows) != 4 || rows[0]["value"] != "all" || rows[0]["c"] != int64(30) {
		t.Fatalf("got %v", rows)
	}
	rows = run(t, "select arrayJoin(mapKeys(log_attributes)) as key, count() as n from logs group by key order by key", recs)
	if !reflect.DeepEqual(column(rows, "key"), []any{"p", "s"}) {
		t.Fatalf("got %v", rows)
	}
	rows = run(t, "select id from logs limit 3 union all select source from logs limit 2", recs)
	if len(rows) != 5 || rows[0]["id"] != recs[0].ID || rows[3]["id"] != "edge_logs" {
		t.Fatalf("the first SELECT names a union: %v", rows)
	}
}

func TestRowLimits(t *testing.T) {
	var recs []logs.Record
	for i := range 1500 {
		recs = append(recs, rec(logs.Edge, time.Duration(i)*time.Second, i, "m"))
	}
	for sql, want := range map[string]int{
		"select id from logs":            100,
		"select id from logs limit 5000": 1000,
		"select id from logs limit 0":    0,
		"select id from logs limit 7":    7,
	} {
		if got := len(run(t, sql, recs)); got != want {
			t.Errorf("%s: %d rows", sql, got)
		}
	}
	rows := run(t, "select id from logs order by timestamp asc limit 2", recs)
	if rows[0]["id"] != recs[1499].ID || rows[1]["id"] != recs[1498].ID {
		t.Fatalf("got %v", rows)
	}
	// Grouped results have no default limit and no clamp.
	if got := len(run(t, "select id, count() from logs group by id", recs)); got != 1500 {
		t.Errorf("grouped: %d rows", got)
	}
	if got := len(run(t, "select distinct id from logs", recs)); got != 1500 {
		t.Errorf("distinct: %d rows", got)
	}
}

func TestChartHas720Buckets(t *testing.T) {
	var recs []logs.Record
	for i := range 720 {
		recs = append(recs, rec(logs.Edge, time.Duration(i)*time.Minute+time.Second, i, "m", "response.status_code", "200"))
	}
	for _, c := range corpus(t) {
		if c.ID != "edge_logs.chart" && c.ID != "unified.chart" {
			continue
		}
		rows := run(t, c.SQL, recs)
		if len(rows) != 720 {
			t.Fatalf("%s: %d buckets", c.ID, len(rows))
		}
		first, last := "timestamp", "ok_count"
		if c.ID == "unified.chart" {
			first, last = "time_bucket", "success"
		}
		if rows[0][first] != "2026-12-08T00:00:00.000000Z" || rows[719][first] != "2026-12-08T11:59:00.000000Z" || rows[0][last] != int64(1) {
			t.Fatalf("%s: %v ... %v", c.ID, rows[0], rows[719])
		}
	}
}

func TestLastHourStatsOf150Functions(t *testing.T) {
	var recs []logs.Record
	var ids []string
	for i := range 150 {
		id := fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
		ids = append(ids, "'"+id+"'")
		recs = append(recs,
			rec(logs.FunctionEdge, time.Minute, 2*i, "m", "function_id", id, "response.status_code", "200"),
			rec(logs.FunctionEdge, 2*time.Minute, 2*i+1, "m", "function_id", id, "response.status_code", "500"))
	}
	for _, c := range corpus(t) {
		if c.ID != "functions.last-hour-stats" {
			continue
		}
		sql := strings.Replace(c.SQL, "'"+testFn+"', '"+testUUID+"'", strings.Join(ids, ", "), 1)
		if sql == c.SQL {
			t.Fatal("the corpus query changed")
		}
		rows := run(t, sql, recs)
		if len(rows) != 150 || rows[0]["requests_count"] != int64(2) || rows[0]["server_err_count"] != int64(1) {
			t.Fatalf("%d rows, first %v", len(rows), rows[0])
		}
		return
	}
	t.Fatal("not in the corpus")
}

// Every severity a producer may set reads right in Unified Logs, with and without a status.
func TestUnifiedLevel(t *testing.T) {
	var sql string
	for _, c := range corpus(t) {
		if c.ID == "unified.rows" {
			sql = c.SQL
		}
	}
	level := map[string]string{
		logs.Debug: "success", logs.Log: "success", logs.Info: "success", logs.Notice: "success",
		logs.Warning: "warning", logs.Error: "error", logs.Fatal: "error", logs.Panic: "error",
	}
	for severity, want := range level {
		for _, stream := range []logs.Stream{logs.Edge, logs.Postgres} {
			r := rec(stream, time.Minute, 1, "m")
			r.Severity = severity
			if rows := run(t, sql, []logs.Record{r}); len(rows) != 1 || rows[0]["level"] != want {
				t.Errorf("%s %s: %v", stream, severity, rows)
			}
		}
	}
	for status, want := range map[string]string{"200": "success", "404": "warning", "502": "error"} {
		r := rec(logs.Edge, time.Minute, 1, "m", "response.status_code", status)
		rows := run(t, sql, []logs.Record{r})
		if rows[0]["level"] != want || rows[0]["status"] != status || rows[0]["log_type"] != "edge" {
			t.Errorf("status %s: %v", status, rows[0])
		}
	}
}

func TestBudgets(t *testing.T) {
	var recs []logs.Record
	for i := range 200 {
		recs = append(recs, rec(logs.Edge, time.Duration(i)*time.Second, i, strings.Repeat("x", 1000)+fmt.Sprint(i)))
	}
	src := store(recs)
	try := func(sql string, change func(*Limits)) error {
		l := DefaultLimits()
		change(&l)
		e, _, err := scan(t, mustParse(t, sql), src, time.Time{}, time.Time{}, l)
		if err == nil {
			_, err = e.Rows()
		}
		return err
	}
	for name, err := range map[string]error{
		"groups":         try("select id, count() from logs group by id", func(l *Limits) { l.MaxGroups = 199 }),
		"distinct":       try("select count(distinct id) from logs", func(l *Limits) { l.MaxDistinct = 199 }),
		"state":          try("select event_message, count() from logs group by event_message", func(l *Limits) { l.MaxStateBytes = 100 << 10 }),
		"result":         try("select event_message, count() from logs group by event_message", func(l *Limits) { l.MaxResultBytes = 100 << 10 }),
		"sets":           try("select source, count(distinct id) from logs group by source", func(l *Limits) { l.MaxStateBytes = 4 << 10 }),
		"unordered rows": try("select event_message from logs order by event_message limit 1000", func(l *Limits) { l.MaxResultBytes = 100 << 10 }),
		"arms": try("select id, count() from logs group by id union all select id, count() from logs group by id",
			func(l *Limits) { l.MaxGroups = 300 }),
	} {
		if !errors.Is(err, ErrTooMuch) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := try("select id, count() from logs group by id", func(l *Limits) { l.MaxGroups = 200 }); err != nil {
		t.Error(err)
	}
}

// A list of rows over its bytes loses whole milliseconds at the old end, on every node alike.
func TestRowsDropOldestForSize(t *testing.T) {
	var recs []logs.Record
	for i := range 300 {
		// Three records per millisecond.
		recs = append(recs, rec(logs.Edge, time.Duration(i/3)*time.Millisecond+time.Second, i, strings.Repeat("x", 500)))
	}
	l := DefaultLimits()
	l.MaxResultBytes = 50 << 10
	q := mustParse(t, "select id, timestamp, event_message from logs order by timestamp desc, id desc limit 1000")
	check := func(e *Exec, newest []logs.Record) int {
		t.Helper()
		rows, err := e.Rows()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(rows)
		if len(rows) == 0 || len(rows) >= 300 || len(rows)%3 != 0 || len(b) > l.MaxResultBytes {
			t.Fatalf("%d rows, %d bytes", len(rows), len(b))
		}
		var want []any
		for _, r := range newest {
			want = append(want, r.ID)
		}
		got := column(rows, "id")
		slices.SortFunc(want, func(a, b any) int { return strings.Compare(a.(string), b.(string)) })
		slices.SortFunc(got, func(a, b any) int { return strings.Compare(a.(string), b.(string)) })
		for _, id := range got {
			if !slices.Contains(want[len(want)-len(got):], id) {
				t.Fatalf("a row older than a dropped one was kept")
			}
		}
		return len(rows)
	}
	one, _, err := scan(t, q, store(recs), time.Time{}, time.Time{}, l)
	if err != nil {
		t.Fatal(err)
	}
	check(one, recs)

	// One node was cut, the other holds only older rows: they must not come back after the gap.
	older := []logs.Record{rec(logs.Edge, time.Hour, 1000, "old")}
	a, _, _ := scan(t, q, store(recs), time.Time{}, time.Time{}, l)
	for _, first := range []bool{true, false} {
		b, _, _ := scan(t, q, store(older), time.Time{}, time.Time{}, l)
		peer, _, _ := scan(t, q, store(recs), time.Time{}, time.Time{}, l)
		var into *Exec
		if first {
			into, err = peer, peer.Merge(overWire(t, b.Partial()))
		} else {
			into, err = b, b.Merge(overWire(t, a.Partial()))
		}
		if err != nil {
			t.Fatal(err)
		}
		check(into, recs)
	}

	l.MaxResultBytes = 1000
	e, _, err := scan(t, q, store(recs), time.Time{}, time.Time{}, l)
	if err == nil {
		_, err = e.Rows()
	}
	if !errors.Is(err, ErrTooMuch) {
		t.Fatalf("one millisecond over the bytes: %v", err)
	}
}

// Studio asks for the next page before the millisecond of the last row, so a page keeps every row
// of that millisecond.
func TestPagingTie(t *testing.T) {
	var recs []logs.Record
	add := func(ago time.Duration, n int) {
		for range n {
			recs = append(recs, rec(logs.Edge, ago, len(recs), "m"))
		}
	}
	add(time.Second, 3)
	add(2*time.Second, 2)
	add(2*time.Second+300*time.Microsecond, 2) // 57.999700, the millisecond before
	add(2*time.Second-300*time.Microsecond, 2) // 58.000300, the millisecond of 58.000000
	add(3*time.Second, 1)

	q := "select id, timestamp from logs order by timestamp desc limit "
	// The 4th to 7th newest rows share the millisecond 11:59:58.000; the 8th and 9th the one before.
	for limit, want := range map[string]int{"3": 3, "4": 7, "6": 7, "7": 7, "8": 9, "10": 10} {
		if got := len(run(t, q+limit, recs)); got != want {
			t.Errorf("limit %s: %d rows, want %d", limit, got, want)
		}
	}
	// Every row exactly once over all pages.
	seen := map[any]int{}
	to := time.Time{}
	for range 20 {
		e, _, err := scan(t, mustParse(t, q+"4"), store(recs), time.Time{}, to, DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		rows, err := e.Rows()
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 {
			break
		}
		for _, r := range rows {
			seen[r["id"]]++
		}
		last, err := time.Parse(time.RFC3339, rows[len(rows)-1]["timestamp"].(string))
		if err != nil {
			t.Fatal(err)
		}
		to = last.Truncate(time.Millisecond)
	}
	if len(seen) != len(recs) {
		t.Fatalf("paging saw %d of %d rows", len(seen), len(recs))
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("%v seen %d times", id, n)
		}
	}
	// Without id, or with a second sort key, the LIMIT is the LIMIT.
	if got := len(run(t, "select timestamp from logs order by timestamp desc limit 4", recs)); got != 4 {
		t.Errorf("no id: %d", got)
	}
	if got := len(run(t, "select id from logs order by timestamp desc, id desc limit 4", recs)); got != 4 {
		t.Errorf("two keys: %d", got)
	}
	var many []logs.Record
	for i := range 1500 {
		many = append(many, rec(logs.Edge, time.Second, i, "m"))
	}
	if got := len(run(t, q+"10", many)); got != 1010 {
		t.Errorf("at most 1000 extra: %d", got)
	}
}

func TestEarlyStop(t *testing.T) {
	var recs []logs.Record
	for i := range 10 {
		for j := range 5 {
			recs = append(recs, rec(logs.Edge, time.Duration(i)*time.Hour+time.Duration(j+1)*time.Second, i*5+j, "m"))
		}
	}
	for sql, read := range map[string]int{
		"select id from logs order by timestamp desc limit 7":                                                               10,
		"select id from logs order by timestamp desc, id desc limit 5":                                                      5,
		"select id from logs order by timestamp desc limit 0":                                                               5,
		"select id from logs order by timestamp asc limit 7":                                                                50,
		"select id from logs limit 7":                                                                                       50,
		"select count() from logs":                                                                                          50,
		"select id from logs order by timestamp desc limit 5 union all select count() from logs":                            50,
		"select id from logs order by timestamp desc limit 5 union all select id from logs where 0 order by timestamp desc": 50,
	} {
		e, st, err := scan(t, mustParse(t, sql), store(recs), time.Time{}, time.Time{}, DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Rows(); err != nil {
			t.Fatal(err)
		}
		if st.Records != read {
			t.Errorf("%s: read %d records, want %d", sql, st.Records, read)
		}
	}
}

// After a scan cut short, only the rows newer than its horizon are complete.
func TestSince(t *testing.T) {
	recs := []logs.Record{
		rec(logs.Edge, time.Minute, 1, "new"), rec(logs.Edge, time.Hour, 2, "edge"),
		rec(logs.Edge, 2*time.Hour, 3, "old"),
	}
	exec := func(sql string) *Exec {
		e, _, err := scan(t, mustParse(t, sql), store(recs), time.Time{}, time.Time{}, DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	for _, sql := range []string{"select event_message from logs", "select event_message from logs order by timestamp desc limit 5"} {
		e := exec(sql)
		if !e.Since(testNow.Add(-time.Hour)) {
			t.Fatal(sql)
		}
		rows, err := e.Rows()
		if err != nil || !reflect.DeepEqual(column(rows, "event_message"), []any{"new", "edge"}) {
			t.Fatal(sql, rows, err)
		}
	}
	for _, sql := range []string{
		"select id from logs order by timestamp asc", "select id from logs order by event_message",
		"select count() from logs", "select id from logs union all select source from logs group by source",
	} {
		if exec(sql).Since(testNow) {
			t.Error(sql)
		}
	}
}

func TestPlan(t *testing.T) {
	from, to := testNow.Add(-24*time.Hour), testNow
	hour := testNow.Add(-time.Hour)
	at := testNow.Add(-5 * time.Hour)
	id := logs.NewID(at, 7)
	streams := func(s ...logs.Stream) []logs.Stream { return append([]logs.Stream{}, s...) }
	for sql, want := range map[string]Plan{
		"select id from logs":                                                                                     {From: from, To: to},
		"select id from logs where source = 'edge_logs'":                                                          {Streams: streams(logs.Edge), From: from, To: to},
		"select id from logs where 'edge_logs' = source and 1":                                                    {Streams: streams(logs.Edge), From: from, To: to},
		"select id from logs where source in ('edge_logs','function_logs')":                                       {Streams: streams(logs.Edge, "function_logs"), From: from, To: to},
		"select id from logs where (source = 'edge_logs') or (source = 'auth_logs' and 1)":                        {Streams: streams(logs.Edge, logs.Auth), From: from, To: to},
		"select id from logs where source = 'edge_logs' and source = 'auth_logs'":                                 {Streams: streams(), From: from, To: to},
		"select id from logs where source = 'edge_logs' or id = 'x'":                                              {From: from, To: to},
		"select id from logs where source != 'edge_logs'":                                                         {From: from, To: to},
		"select id from logs where not source = 'edge_logs'":                                                      {From: from, To: to},
		"select id from logs where source = 'edge_logs' union all select id from logs where source = 'auth_logs'": {Streams: streams(logs.Edge, logs.Auth), From: from, To: to},
		"select id from logs where source = 'edge_logs' union all select id from logs":                            {From: from, To: to},
		"select id from logs where timestamp >= now() - interval 1 hour":                                          {From: hour, To: to},
		"select id from logs where now() - interval 1 hour < timestamp":                                           {From: hour, To: to},
		"select id from logs where timestamp < now() - interval 1 hour":                                           {From: from, To: hour},
		"select id from logs where timestamp < now() - interval 1 hour or 1":                                      {From: from, To: to},
		"select id from logs where timestamp < now() - interval 1 hour or timestamp = now() - interval 1 hour":    {From: from, To: hour.Add(time.Microsecond)},
		"select now() - interval 1 hour as t from logs where timestamp between t and now()":                       {From: hour, To: to},
		"select id from logs where timestamp not between now() - interval 1 hour and now()":                       {From: from, To: to},
		"select id from logs where id = '" + id + "'":                                                             {From: at.Add(-time.Second), To: at.Add(time.Second), ByID: true},
		"select id from logs where toString(id) = '" + id + "' and source = 'edge_logs'":                          {Streams: streams(logs.Edge), From: at.Add(-time.Second), To: at.Add(time.Second), ByID: true},
		"select id from logs where id = '" + testUUID + "'":                                                       {From: from, To: to, ByID: true},
		"select id from logs where id = 'a' or source = 'edge_logs'":                                              {From: from, To: to},
		"select distinct source from logs":                                                                        {From: from, To: to, Aggregate: true, ListStreams: true},
		"select source from logs group by source order by source":                                                 {From: from, To: to, Aggregate: true, ListStreams: true},
		"select distinct source from logs where timestamp > now() - interval 1 hour":                              {From: hour, To: to, Aggregate: true},
		"select source, count() from logs group by source":                                                        {From: from, To: to, Aggregate: true},
		"select source from logs":                                                                                 {From: from, To: to},
		"select count() from logs":                                                                                {From: from, To: to, Aggregate: true},
	} {
		got := mustParse(t, sql).Plan(testNow, from, to)
		if !got.From.Equal(want.From) || !got.To.Equal(want.To) {
			t.Errorf("%s: %s to %s", sql, got.From, got.To)
		}
		got.From, got.To, want.From, want.To = time.Time{}, time.Time{}, time.Time{}, time.Time{}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", sql, got, want)
		}
	}
	p := mustParse(t, "select id from logs").Plan(testNow, time.Time{}, time.Time{})
	if !p.From.IsZero() || !p.To.IsZero() {
		t.Errorf("open bounds: %+v", p)
	}
	// The cursors of Unified Logs bound the scan.
	for _, c := range corpus(t) {
		p := mustParse(t, c.SQL).Plan(testNow, time.Time{}, time.Time{})
		switch c.ID {
		case "unified.rows.next-page.micro-cursor":
			if p.To.UnixMicro() != 1796729000123457 || !p.From.IsZero() {
				t.Errorf("%s: %+v", c.ID, p)
			}
		case "unified.rows.refresh-boundary":
			if p.From.UnixMicro() != 1796729000123456 || !p.To.IsZero() {
				t.Errorf("%s: %+v", c.ID, p)
			}
		case "mcp.query_logs.discover":
			if !p.ListStreams {
				t.Errorf("%s: %+v", c.ID, p)
			}
		case "single-log":
			if !p.ByID {
				t.Errorf("%s: %+v", c.ID, p)
			}
		}
	}
}

// ListStreams queries run over one record per present stream, which has only its source.
func TestListStreams(t *testing.T) {
	q := mustParse(t, "select distinct source from logs")
	e := q.NewExec(context.Background(), testNow, DefaultLimits())
	for _, s := range []logs.Stream{logs.Postgres, logs.Edge, logs.Edge} {
		if err := e.Visit(&logs.Record{Stream: s}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := e.Rows()
	if err != nil || !reflect.DeepEqual(column(rows, "source"), []any{"edge_logs", "postgres_logs"}) {
		t.Fatal(rows, err)
	}
}

func TestMatched(t *testing.T) {
	recs := []logs.Record{rec(logs.Edge, time.Second, 1, "a"), rec(logs.Auth, time.Second, 2, "b")}
	e, _, err := scan(t, mustParse(t, "select count() from logs where event_message = 'a' union all select count() from logs where 1"),
		store(recs), time.Time{}, time.Time{}, DefaultLimits())
	if err != nil || e.Matched() != 2 {
		t.Fatal(e.Matched(), err)
	}
	e, _, _ = scan(t, mustParse(t, "select count() from logs where 0"), store(recs), time.Time{}, time.Time{}, DefaultLimits())
	if e.Matched() != 0 {
		t.Fatal(e.Matched())
	}
}

func TestBadPartial(t *testing.T) {
	q := mustParse(t, `select id, timestamp from logs order by timestamp desc limit 2
		union all select source, count(distinct id) from logs group by source
		union all select source, max(timestamp) from logs group by source`)
	src := store([]logs.Record{rec(logs.Edge, time.Second, 1, "a")})
	e, _, err := scan(t, q, src, time.Time{}, time.Time{}, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	before, err := e.Rows()
	if err != nil {
		t.Fatal(err)
	}
	good := func() Partial { return overWire(t, e.Partial()) }
	for name, spoil := range map[string]func(p *Partial){
		"no branches":    func(p *Partial) { p.Branches = nil },
		"extra branch":   func(p *Partial) { p.Branches = append(p.Branches, Branch{}) },
		"negative":       func(p *Partial) { p.Matched = -1 },
		"short row":      func(p *Partial) { p.Branches[0].Rows[0].Cols = p.Branches[0].Rows[0].Cols[:1] },
		"no order":       func(p *Partial) { p.Branches[0].Rows[0].Order = nil },
		"order type":     func(p *Partial) { p.Branches[0].Rows[0].Order[0] = Value{Kind: KindString, Str: "x"} },
		"null time":      func(p *Partial) { p.Branches[0].Rows[0].Order[0] = Value{} },
		"column type":    func(p *Partial) { p.Branches[0].Rows[0].Cols[0] = Value{Kind: KindInt} },
		"unknown kind":   func(p *Partial) { p.Branches[0].Rows[0].Cols[0] = Value{Kind: 99} },
		"float":          func(p *Partial) { p.Branches[0].Rows[0].Cols[0] = floatValue(1) },
		"too many rows":  func(p *Partial) { r := p.Branches[0].Rows[0]; p.Branches[0].Rows = slices.Repeat([]Row{r}, 1003) },
		"groups in rows": func(p *Partial) { p.Branches[0].Groups = []Group{{}} },
		"rows in groups": func(p *Partial) { p.Branches[1].Rows = []Row{{}} },
		"floor":          func(p *Partial) { p.Branches[1].Floor = 1 },
		"short key":      func(p *Partial) { p.Branches[1].Groups[0].Key = nil },
		"key type":       func(p *Partial) { p.Branches[1].Groups[0].Key[0] = Value{Kind: KindTime} },
		"cols":           func(p *Partial) { p.Branches[1].Groups[0].Cols = []Value{{}} },
		"no aggs":        func(p *Partial) { p.Branches[1].Groups[0].Aggs = nil },
		"negative n":     func(p *Partial) { p.Branches[1].Groups[0].Aggs[0].N = -1 },
		"bad hash":       func(p *Partial) { p.Branches[1].Groups[0].Aggs[0].Set = []string{"zz"} },
		"short hash":     func(p *Partial) { p.Branches[1].Groups[0].Aggs[0].Set = []string{"ab"} },
		"set on max":     func(p *Partial) { p.Branches[2].Groups[0].Aggs[0].Set = p.Branches[1].Groups[0].Aggs[0].Set },
		"max type":       func(p *Partial) { p.Branches[2].Groups[0].Aggs[0].Max = Value{Kind: KindString, Str: "x"} },
		"max null":       func(p *Partial) { p.Branches[2].Groups[0].Aggs[0].Max = Value{} },
	} {
		p := good()
		spoil(&p)
		if err := e.Merge(p); !errors.Is(err, ErrBadPartial) {
			t.Errorf("%s: %v", name, err)
		}
	}
	after, err := e.Rows()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("a refused partial changed the result: %v %v", after, err)
	}
	if err := e.Merge(good()); err != nil {
		t.Fatal(err)
	}
}

func TestMergeBounds(t *testing.T) {
	q := mustParse(t, "select id, count() from logs group by id")
	l := DefaultLimits()
	l.MaxGroups = 3
	node := func(from int) *Exec {
		var recs []logs.Record
		for i := range 2 {
			recs = append(recs, rec(logs.Edge, time.Second, from+i, "m"))
		}
		e, _, err := scan(t, q, store(recs), time.Time{}, time.Time{}, l)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := node(0)
	if err := e.Merge(node(10).Partial()); !errors.Is(err, ErrTooMuch) {
		t.Fatal(err)
	}
	if _, err := e.Rows(); !errors.Is(err, ErrTooMuch) {
		t.Fatal(err)
	}
}

func TestCancel(t *testing.T) {
	q := mustParse(t, "select id from logs where event_message like '%a%'")
	ctx, cancel := context.WithCancel(context.Background())
	e := q.NewExec(ctx, testNow, DefaultLimits())
	r := rec(logs.Edge, time.Second, 1, "a")
	if err := e.Visit(&r); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := e.Visit(&r); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if e.Continue(testNow) {
		t.Fatal("continue after an error")
	}
	if _, err := e.Rows(); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := e.Merge(Partial{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}

	// Cancelled between two patterns of one record.
	ctx2 := &countdown{Context: context.Background(), left: 2}
	q = mustParse(t, "select id from logs where event_message like '%a%' and event_message like '%a%a%' and match(event_message, 'a')")
	e = q.NewExec(ctx2, testNow, DefaultLimits())
	if err := e.Visit(&r); !errors.Is(err, context.Canceled) || e.Matched() != 0 {
		t.Fatal(err, e.Matched())
	}

	// A grouped result is not finished after the deadline.
	ctx3, cancel3 := context.WithCancel(context.Background())
	e = mustParse(t, "select source, count() from logs group by source").NewExec(ctx3, testNow, DefaultLimits())
	if err := e.Visit(&r); err != nil {
		t.Fatal(err)
	}
	cancel3()
	if _, err := e.Rows(); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// countdown is cancelled after Err was asked left times.
type countdown struct {
	context.Context
	left int
}

func (c *countdown) Err() error {
	if c.left--; c.left < 0 {
		return context.Canceled
	}
	return nil
}

func BenchmarkUnifiedChart(b *testing.B) {
	var sql string
	for _, c := range corpus(b) {
		if c.ID == "unified.chart" {
			sql = c.SQL
		}
	}
	recs := synthetic()
	q := mustParse(b, sql)
	e := q.NewExec(context.Background(), testNow, DefaultLimits())
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		if err := e.Visit(&recs[i%len(recs)]); err != nil {
			b.Fatal(err)
		}
	}
}
