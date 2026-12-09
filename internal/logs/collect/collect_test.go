package collect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/logtest"
)

const (
	refA = "aaaaaaaaaaaaaaaaaaaa"
	refB = "bbbbbbbbbbbbbbbbbbbb"
	refC = "cccccccccccccccccccc"

	storageUnit = "supavise-storage.service"
	poolerUnit  = "supavise-supavisor.service"
)

func pgUnit(ref string) string   { return "supavise-postgres@" + ref + ".service" }
func authUnit(ref string) string { return "supavise-gotrue@" + ref + ".service" }
func restUnit(ref string) string { return "supavise-postgrest@" + ref + ".service" }

var epoch = time.Date(2026, 12, 8, 17, 0, 0, 0, time.UTC)

// fixture is a collector with an in-memory sink, driven line by line.
type fixture struct {
	t    *testing.T
	c    *Collector
	sink *logtest.Store
	dir  string
	n    int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	f := &fixture{t: t, sink: logtest.New(), dir: dir}
	f.c = New(Options{
		Sink:        func(logs.Control) logs.Sink { return f.sink },
		ControlPath: filepath.Join(dir, "control.json"),
		StatusPath:  filepath.Join(dir, "status.json"),
		CursorPath:  filepath.Join(dir, "cursor.json"),
		Log:         discard(),
	})
	f.c.t.tick, f.c.t.control = 5*time.Millisecond, 5*time.Millisecond
	f.c.live = true // the fixture's control file is the daemon's of now
	f.control(logs.Control{Generated: epoch.Add(time.Hour), Enabled: true, NodeID: "n1", Refs: []string{refA, refB}, PoolerJSON: true, PoolerJSONSince: epoch})
	return f
}

func (f *fixture) control(c logs.Control) {
	f.t.Helper()
	if err := logs.WriteControl(f.c.o.ControlPath, c); err != nil {
		f.t.Fatal(err)
	}
	f.c.readControl()
}

// line is one journal entry as journalctl writes it; msg may be any JSON value.
func line(cursor string, at time.Time, unit string, msg any) string {
	b, _ := json.Marshal(map[string]any{
		"__CURSOR": cursor, "__REALTIME_TIMESTAMP": strconv.FormatInt(at.UnixMicro(), 10),
		"_SYSTEMD_UNIT": unit, "MESSAGE": msg,
	})
	return string(b)
}

func (f *fixture) feed(unit string, msgs ...string) {
	f.t.Helper()
	for _, m := range msgs {
		f.n++
		l := line("c"+strconv.Itoa(f.n), epoch.Add(time.Duration(f.n)*time.Millisecond), unit, m)
		if err := f.c.handle(context.Background(), rawLine{b: []byte(l)}); err != nil {
			f.t.Fatal(err)
		}
	}
}

// done writes out the Postgres entries still waiting.
func (f *fixture) done() {
	for len(f.c.pg.order) > 0 {
		f.c.pgEmit(f.c.pg.order[0])
	}
}

func (f *fixture) records(ref string, stream logs.Stream) []logs.Record {
	var out []logs.Record
	for _, r := range f.sink.Records(ref) {
		if r.Stream == stream {
			out = append(out, r)
		}
	}
	return out
}

func (f *fixture) one(ref string, stream logs.Stream) logs.Record {
	f.t.Helper()
	rs := f.records(ref, stream)
	if len(rs) != 1 {
		f.t.Fatalf("%s %s: %d records, want 1: %+v", ref, stream, len(rs), rs)
	}
	return rs[0]
}

func wantAttrs(t *testing.T, r logs.Record, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if r.Attrs[k] != v {
			t.Errorf("%s: attribute %s = %q, want %q", r.Stream, k, r.Attrs[k], v)
		}
	}
}

func TestClassify(t *testing.T) {
	for unit, want := range map[string]unitOf{
		pgUnit(refA):   {stream: logs.Postgres, ref: refA},
		authUnit(refA): {stream: logs.Auth, ref: refA},
		restUnit(refA): {stream: logs.PostgREST, ref: refA},
		storageUnit:    {stream: logs.Storage},
		poolerUnit:     {stream: logs.Supavisor},
	} {
		got, ok := classify(unit)
		if !ok || got.stream != want.stream || got.ref != want.ref || got.name != unit {
			t.Errorf("classify(%q) = %+v, %v", unit, got, ok)
		}
	}
	for _, unit := range []string{
		"", "supavise.service", "supavise-logs.service", "supavise-realtime.service", "supavise-edge-runtime.service",
		"supavise-postgres@system.service", "supavise-gotrue@system.service", "supavise-postgres@" + refA,
		"supavise-postgres@" + refA + ".service.service", "supavise-postgres@" + refA + "x.service",
		"supavise-postgres@../" + refA + ".service", "supavise-backup@" + refA + ".service",
		"supavise-storage@" + refA + ".service", "x-supavise-storage.service", "sshd.service",
		"supavise-edge-bundle@" + refA + ".service",
	} {
		if got, ok := classify(unit); ok {
			t.Errorf("classify(%q) = %+v, want refused", unit, got)
		}
	}
}

func TestPostgresEntries(t *testing.T) {
	f := newFixture(t)
	f.feed(pgUnit(refA),
		" 2026-12-08 17:00:00.101 UTC [812] LOG:  checkpoint starting: time",
		"[local] 2026-12-08 17:00:01.222 UTC [901] postgres@postgres LOG:  statement: create table public.t (",
		"\t  id int primary key",
		"\t);",
		"127.0.0.1 2026-12-08 17:00:02.333 UTC [902] authenticator@postgres ERROR:  duplicate key value violates unique constraint \"users_email_key\"",
		// Another backend's message between an error and its details.
		"::1 2026-12-08 10:00:02.333 -07 [950] app@db1 WARNING:  there is no transaction in progress",
		"127.0.0.1 2026-12-08 17:00:02.333 UTC [902] authenticator@postgres DETAIL:  Key (email)=(a@example.com) already exists.",
		"127.0.0.1 2026-12-08 17:00:02.333 UTC [902] authenticator@postgres HINT:  use another",
		"127.0.0.1 2026-12-08 17:00:02.333 UTC [902] authenticator@postgres QUERY:  select 1",
		"127.0.0.1 2026-12-08 17:00:02.333 UTC [902] authenticator@postgres CONTEXT:  PL/pgSQL function f() line 3",
		"127.0.0.1 2026-12-08 17:00:02.333 UTC [902] authenticator@postgres LOCATION:  exec_stmt, pl_exec.c:1",
		"\tnot kept after LOCATION",
		"127.0.0.1 2026-12-08 17:00:02.333 UTC [902] authenticator@postgres STATEMENT:  insert into users(email)",
		"\t values ($1)",
		"supabase-postgres: starting",
		"\torphan after noise",
		"127.0.0.1 2026-12-08 17:00:03.444 UTC [999] postgres@postgres DETAIL:  detail of nothing",
		"2026-12-08 22:30:03.444 +0530 [903] DEBUG2:  a background line whose leading space is gone",
		"203.0.113.7 2026-12-08 10:00:04.000 MST [904] my user@my db FATAL:  password authentication failed for user \"my user\"",
	)
	f.done()
	got := map[string]logs.Record{}
	for _, r := range f.records(refA, logs.Postgres) {
		got[r.Attrs["parsed.process_id"]] = r
		if r.Attrs["identifier"] != refA || r.Attrs["parsed.error_severity"] != r.Severity {
			t.Errorf("record %+v", r)
		}
		if at, ok := logs.IDTime(r.ID); !ok || at.UnixMicro() != r.Time {
			t.Errorf("id %q does not hold the time %d", r.ID, r.Time)
		}
	}
	if len(got) != 6 {
		t.Fatalf("records = %+v", got)
	}
	if r := got["812"]; r.Severity != logs.Log || r.Message != "checkpoint starting: time" || r.Attrs["parsed.user_name"] != "" || r.Attrs["parsed.connection_from"] != "" {
		t.Errorf("background: %+v", r)
	}
	if r := got["901"]; r.Message != "statement: create table public.t (\n  id int primary key\n);" {
		t.Errorf("continuation: %q", r.Message)
	}
	r := got["902"]
	if r.Severity != logs.Error {
		t.Errorf("severity %q", r.Severity)
	}
	wantAttrs(t, r, map[string]string{
		"parsed.detail": "Key (email)=(a@example.com) already exists.", "parsed.hint": "use another",
		"parsed.internal_query": "select 1", "parsed.context": "PL/pgSQL function f() line 3",
		"parsed.query": "insert into users(email)\n values ($1)", "parsed.user_name": "authenticator",
		"parsed.database_name": "postgres", "parsed.connection_from": "127.0.0.1",
	})
	if r.Time != epoch.Add(5*time.Millisecond).UnixMicro() {
		t.Errorf("an entry takes the time of its first line, got %d", r.Time)
	}
	if got["903"].Severity != logs.Debug {
		t.Errorf("DEBUG2: %+v", got["903"])
	}
	wantAttrs(t, got["950"], map[string]string{"parsed.connection_from": "::1", "parsed.user_name": "app", "parsed.database_name": "db1"})
	wantAttrs(t, got["904"], map[string]string{"parsed.user_name": "my user", "parsed.database_name": "my db"})
	if got["904"].Severity != logs.Fatal {
		t.Errorf("FATAL: %+v", got["904"])
	}
	if len(f.sink.Refs()) != 1 {
		t.Errorf("refs: %v", f.sink.Refs())
	}
}

func TestPostgresSecretsAreRedactedAfterAssembly(t *testing.T) {
	f := newFixture(t)
	f.feed(pgUnit(refA),
		"127.0.0.1 2026-12-08 17:00:03.444 UTC [903] postgres@postgres LOG:  statement: create role app login password",
		"\t'EXAMPLE-plaintext'",
		"127.0.0.1 2026-12-08 17:00:03.444 UTC [904] postgres@postgres ERROR:  syntax error",
		"127.0.0.1 2026-12-08 17:00:03.444 UTC [904] postgres@postgres STATEMENT:  alter role app password 'EXAMPLE-second'",
	)
	f.done()
	for _, r := range f.records(refA, logs.Postgres) {
		b, _ := json.Marshal(r)
		if strings.Contains(string(b), "EXAMPLE-") {
			t.Errorf("a password is stored: %s", b)
		}
	}
}

func TestPostgresBounds(t *testing.T) {
	f := newFixture(t)
	for i := range pgPendingMax + 10 {
		f.feed(pgUnit(refA), "[local] 2026-12-08 17:00:00.000 UTC ["+strconv.Itoa(1000+i)+"] u@d LOG:  x")
	}
	if n := len(f.c.pg.order); n != pgPendingMax || len(f.c.pg.pending) != n {
		t.Errorf("%d entries wait (%d by key)", n, len(f.c.pg.pending))
	}
	if n := len(f.records(refA, logs.Postgres)); n != 10 {
		t.Errorf("%d records written for room", n)
	}
	long := strings.Repeat("y ", pgFieldMax)
	f.feed(pgUnit(refA), "[local] 2026-12-08 17:00:00.000 UTC [7] u@d LOG:  "+long, "\t"+long)
	p := f.c.pg.pending[pgKey{pgUnit(refA), "7"}]
	if p == nil || p.fields[""].Len() > pgFieldMax {
		t.Fatalf("the message is not bounded")
	}
	f.done()
	if f.c.pg.bytes != 0 || len(f.c.pg.order) != 0 || len(f.c.pg.tails) != 0 {
		t.Errorf("left over: %d bytes, %d entries, %d tails", f.c.pg.bytes, len(f.c.pg.order), len(f.c.pg.tails))
	}
}

func TestAuth(t *testing.T) {
	f := newFixture(t)
	f.feed(authUnit(refA),
		`{"component":"api","error":"400: Invalid login credentials","error_code":"invalid_credentials","grant_type":"password","level":"warning","method":"POST","msg":"request completed","path":"/token","referer":"http://localhost:3000/cb?a=1\u0026code=EXAMPLEcode","remote_addr":"203.0.113.7","request_id":"r1","status":400,"duration":81234567890123,"auth_event":{"action":"login","actor_id":"u1","actor_via_sso":false},"time":"2026-12-08T17:00:00Z"}`,
		`not json`,
		`{"msg":"no level"}`,
		`{"level":"info","msg":"two"} {"level":"info","msg":"objects"}`,
	)
	r := f.one(refA, logs.Auth)
	if r.Severity != logs.Warning {
		t.Errorf("severity %q", r.Severity)
	}
	wantAttrs(t, r, map[string]string{
		"identifier": refA, "level": "warning", "msg": "request completed", "status": "400", "path": "/token", "method": "POST",
		"error_code": "invalid_credentials", "request_id": "r1", "grant_type": "password", "component": "api",
		"duration": "81234567890123", "auth_event.action": "login", "auth_event.actor_id": "u1", "auth_event.actor_via_sso": "false",
	})
	var m map[string]any
	if err := json.Unmarshal([]byte(r.Message), &m); err != nil {
		t.Fatalf("the message is not JSON: %v", err)
	}
	if strings.Contains(r.Message, "EXAMPLEcode") || strings.Contains(r.Message, `\u0026`) {
		t.Errorf("message %s", r.Message)
	}
	if f.c.rejected != 3 {
		t.Errorf("rejected = %d", f.c.rejected)
	}
	for level, want := range map[string]string{"trace": logs.Debug, "debug": logs.Debug, "info": logs.Info, "error": logs.Error, "fatal": logs.Fatal, "panic": logs.Panic, "other": logs.Info} {
		if p, v := parseAuth(`{"level":"` + level + `","msg":"m"}`); v != accepted || p.severity != want {
			t.Errorf("level %s: %q, %v", level, p.severity, v)
		}
	}
}

func TestAuthMessageStaysJSONWhenLarge(t *testing.T) {
	f := newFixture(t)
	big := strings.Repeat("word ", 10000)
	f.feed(authUnit(refA), `{"level":"error","msg":"m","error":"`+big+`"}`)
	many := &strings.Builder{}
	for i := range 4000 {
		many.WriteString(`,"k` + strconv.Itoa(i) + `":"vvvvvvvv"`)
	}
	f.feed(authUnit(refB), `{"level":"error","msg":"m","status":500`+many.String()+`}`)
	for _, ref := range []string{refA, refB} {
		r := f.one(ref, logs.Auth)
		var m map[string]any
		if len(r.Message) > jsonMax || json.Unmarshal([]byte(r.Message), &m) != nil || m["level"] != "error" {
			t.Errorf("%s: %d bytes: %.200s", ref, len(r.Message), r.Message)
		}
	}
}

func TestPostgREST(t *testing.T) {
	f := newFixture(t)
	f.control(logs.Control{Generated: epoch, Enabled: true, Refs: []string{refA}, Identifiers: map[string]string{refA: refA + "-rr-local-a1b2c3"}})
	f.feed(restUnit(refA),
		`127.0.0.1 - anon [08/Dec/2026:17:00:00 +0000] "GET /todos?email=eq.a%40example.com&apikey=EXAMPLEKEY HTTP/1.1" 401 - "" "supabase-js/2.0"`,
		`::1 - service_role [08/Dec/2026:10:00:01 -0700] "POST /rpc/do_it HTTP/1.1" 500 - "" "curl/8.0"`,
		`127.0.0.1 - - [08/Dec/2026:22:30:03 +0530] "GET /todos HTTP/1.1" 200 12 "http://x/ HTTP/1.1\" 500" "a \"b\""`,
		`08/Dec/2026:10:00:01 -0700: {"code":"53300","details":null,"hint":null,"message":"sorry, too many clients already"}`,
		`08/Dec/2026:17:00:02 +0000: Schema cache loaded in 12.3 milliseconds`,
		`08/Dec/2026:17:00:02 +0000: Failed to query database settings`,
		`some stray output`,
	)
	rs := f.records(refA, logs.PostgREST)
	var sev []string
	for _, r := range rs {
		sev = append(sev, r.Severity)
		if r.Attrs["identifier"] != refA+"-rr-local-a1b2c3" {
			t.Errorf("identifier %q", r.Attrs["identifier"])
		}
		if strings.Contains(r.Message+r.Attrs["request.search"], "EXAMPLEKEY") {
			t.Errorf("key stored: %+v", r)
		}
	}
	if want := []string{logs.Warning, logs.Error, logs.Info, logs.Error, logs.Log, logs.Error}; !slices.Equal(sev, want) {
		t.Fatalf("severities %v, want %v", sev, want)
	}
	wantAttrs(t, rs[0], map[string]string{"request.method": "GET", "request.path": "/todos", "response.status_code": "401"})
	if s := rs[0].Attrs["request.search"]; !strings.HasPrefix(s, "?email=eq.a%40example.com&apikey=") {
		t.Errorf("search %q", s)
	}
	wantAttrs(t, rs[2], map[string]string{"response.status_code": "200", "request.search": ""})
}

func storageLine(tenant string, extra string) string {
	return `{"level":40,"time":1796749200000,"type":"request","tenantId":"` + tenant + `","project":"` + tenant + `"` + extra + `,"msg":"m"}`
}

func TestStorage(t *testing.T) {
	f := newFixture(t)
	f.feed(storageUnit,
		storageLine(refA, `,"reqId":"req-1","sbReqId":"sb-1","req":{"method":"GET","url":"/object/sign/b/f.png?token=EXAMPLETOKEN","headers":{"authorization":"EXAMPLEHEADER"}},"res":{"statusCode":400},"responseTime":4.2,"error":{"message":"Invalid JWT","errorCode":"InvalidJWT","stack":"EXAMPLESTACK"},"operation":"storage.object.get_signed","role":"anon"`),
		storageLine(refB, `,"req":{"method":"PUT","url":"/object/b/f"},"res":{"statusCode":500},"error":{"message":"connect EXAMPLEPATH","errorCode":"InternalError"},"operation":{"type":"storage.object.upload"}`),
		`{"level":50,"time":1796749202000,"type":"queue","error":{"name":"Error","message":"queue error"},"msg":"[Queue] error"}`,
	)
	a := f.one(refA, logs.Storage)
	if a.Severity != logs.Warning || a.Message != "m" {
		t.Errorf("%+v", a)
	}
	wantAttrs(t, a, map[string]string{
		"identifier": refA, "res.statusCode": "400", "req.method": "GET", "responseTime": "4.2", "error.errorCode": "InvalidJWT",
		"error.message": "Invalid JWT", "reqId": "req-1", "request_id": "sb-1", "operation": "storage.object.get_signed", "role": "anon",
	})
	b := f.one(refB, logs.Storage)
	if b.Message != "PUT /object/b/f 500 InternalError" || b.Attrs["error.message"] != "" || b.Attrs["operation"] != "storage.object.upload" {
		t.Errorf("a server error: %+v", b)
	}
	for _, r := range []logs.Record{a, b} {
		x, _ := json.Marshal(r)
		for _, secret := range []string{"EXAMPLETOKEN", "EXAMPLEHEADER", "EXAMPLESTACK", "EXAMPLEPATH"} {
			if strings.Contains(string(x), secret) {
				t.Errorf("%s is stored: %s", secret, x)
			}
		}
	}
	// Without a status, an error line is taken as a server error.
	p, v := parseStorage(`{"level":50,"time":1,"tenantId":"` + refA + `","error":{"message":"/var/lib/x"},"msg":"failed /var/lib/x"}`)
	if v != accepted || p.message != "storage: server error" || p.attrs["error.message"] != "" {
		t.Errorf("%+v %v", p, v)
	}
	// An aborted request has no status and keeps its message.
	p, v = parseStorage(storageLine(refA, `,"req":{"method":"POST","url":"/object/b/big.bin"}`))
	if v != accepted || p.message != "m" {
		t.Errorf("aborted: %+v %v", p, v)
	}
	for level, want := range map[int]string{10: logs.Debug, 20: logs.Debug, 30: logs.Info, 40: logs.Warning, 50: logs.Error, 60: logs.Fatal} {
		p, _ := parseStorage(`{"level":` + strconv.Itoa(level) + `,"time":1,"tenantId":"` + refA + `"}`)
		if p.severity != want {
			t.Errorf("level %d: %q", level, p.severity)
		}
	}
}

func poolerLine(project, level, extra string) string {
	return `{"event_message":"ClientHandler: Connection authenticated","project":"` + project + `","metadata":{"project":"` + project +
		`","user":"postgres","mode":"transaction","level":"` + level + `"` + extra + `},"timestamp":1796749200123000}`
}

func TestSupavisor(t *testing.T) {
	f := newFixture(t)
	f.feed(poolerUnit, poolerLine(refA, "info", ""), poolerLine(refB+"-rr-local-a1b2c3", "error", ""))
	a := f.one(refA, logs.Supavisor)
	if a.Severity != logs.Info || a.Message != "ClientHandler: Connection authenticated" {
		t.Errorf("%+v", a)
	}
	wantAttrs(t, a, map[string]string{"identifier": refA, "project": refA, "level": "info", "user": "postgres", "mode": "transaction"})
	b := f.one(refB, logs.Supavisor)
	if b.Severity != logs.Error {
		t.Errorf("%+v", b)
	}
	wantAttrs(t, b, map[string]string{"identifier": refB + "-rr-local-a1b2c3", "project": refB + "-rr-local-a1b2c3"})
	for level, want := range map[string]string{"debug": logs.Debug, "notice": logs.Notice, "warn": logs.Warning, "warning": logs.Warning, "critical": logs.Fatal, "alert": logs.Fatal, "emergency": logs.Fatal} {
		if p, _ := parseSupavisor(poolerLine(refA, level, "")); p.severity != want {
			t.Errorf("level %s: %q", level, p.severity)
		}
	}
}

// A client chooses text in the shared services' lines; none of it moves a line to another project.
func TestTwoProjectIsolation(t *testing.T) {
	f := newFixture(t)
	forged := `tenantId=` + refB + ` project=` + refB + ` {\"tenantId\":\"` + refB + `\"}`
	f.feed(storageUnit,
		// refB in the URL, headers, host, message and a nested object: the line is refA's.
		`{"level":40,"time":1,"tenantId":"`+refA+`","project":"`+refA+`","req":{"url":"/object/`+refB+`?x=`+forged+`","headers":{"x_forwarded_host":"`+refB+`.example.com"},"hostname":"`+refB+`.example.com","tenantId":"`+refB+`"},"res":{"statusCode":404},"msg":"`+refB+` | GET | 404 | `+forged+`"}`,
		// No tenant field, a ref only in text.
		`{"level":40,"time":1,"msg":"`+forged+`","reqMetadata":{"tenantId":"`+refB+`"}}`,
		// Two answers to which project: neither.
		`{"level":40,"time":1,"tenantId":"`+refA+`","tenantId":"`+refB+`","msg":"twice"}`,
		`{"level":40,"time":1,"tenantId":"`+refA+`","project":"`+refB+`","msg":"differs"}`,
		`{"level":40,"time":1,"tenantId":["`+refB+`"],"msg":"array"}`,
		`{"level":40,"time":1,"TenantID":"`+refB+`","msg":"another case"}`,
		// Text lines.
		`tenantId=`+refB+` GET 500`,
		`error: {"level":40,"time":1,"tenantId":"`+refB+`"}`,
		`{"level":40,"time":1,"tenantId":"`+refB+`"} trailing`,
	)
	f.feed(poolerUnit,
		// The user and application name are the client's.
		`{"event_message":"password authentication failed for user \"x project=`+refB+`\"","project":"`+refA+`","metadata":{"project":"`+refA+`","user":"x\"},\"project\":\"`+refB+`","app_name":"project=`+refB+`","level":"error"}}`,
		`{"event_message":"`+refB+`","metadata":{"project":"`+refB+`","level":"info"}}`,
		poolerLine(refA, "info", `,"project":"`+refB+`"`),
		`{"event_message":"m","project":"`+refA+`","project":"`+refB+`","metadata":{}}`,
		`{"event_message":"m","project":"`+refB+`.postgres","metadata":{}}`,
		`17:00:00.123 project=`+refB+` user=postgres [info] ClientHandler: Connection authenticated`,
	)
	if rs := f.sink.Records(refB); len(rs) != 0 {
		t.Fatalf("lines reached another project: %+v", rs)
	}
	// What is attributed to refA is the URL line and the two pooler lines whose project field is refA.
	var streams []logs.Stream
	for _, r := range f.sink.Records(refA) {
		streams = append(streams, r.Stream)
	}
	if want := []logs.Stream{logs.Storage, logs.Supavisor}; !slices.Equal(streams, want) {
		t.Errorf("refA has %v, want %v", streams, want)
	}
	// A per-project unit's text never chooses the project either.
	f.feed(authUnit(refA), `{"level":"error","msg":"m","tenantId":"`+refB+`","project":"`+refB+`"}`)
	f.feed(pgUnit(refA), "[local] 2026-12-08 17:00:00.000 UTC [1] u@d LOG:  statement: select '"+pgUnit(refB)+"'")
	f.done()
	if rs := f.sink.Records(refB); len(rs) != 0 {
		t.Fatalf("lines reached another project: %+v", rs)
	}
}

func TestUnknownRef(t *testing.T) {
	f := newFixture(t)
	// The control file is newer than the line, so it is known that there is no such project.
	f.feed(storageUnit, storageLine(refC, ""))
	if len(f.sink.Records(refC)) != 0 || f.c.rejected != 1 || f.c.last.Cursor != "c1" {
		t.Fatalf("records %v, rejected %d, last %+v", f.sink.Records(refC), f.c.rejected, f.c.last)
	}
	// A control file older than the line: the project may be new. A newer file is waited for.
	f.control(logs.Control{Generated: epoch.Add(-time.Minute), Enabled: true, Refs: []string{refA}})
	f.c.t.wait = 10 * time.Second
	wrote := make(chan struct{})
	go func() {
		defer close(wrote)
		time.Sleep(50 * time.Millisecond)
		_ = logs.WriteControl(f.c.o.ControlPath, logs.Control{Generated: epoch, Enabled: true, Refs: []string{refA, refC}})
	}()
	f.feed(storageUnit, storageLine(refC, ""))
	<-wrote
	f.one(refC, logs.Storage)

	// No newer file: the line is dropped after the wait, and the same file is not waited for again.
	f.control(logs.Control{Generated: epoch.Add(-time.Minute), Enabled: true, Refs: []string{refA}, PoolerJSON: true, PoolerJSONSince: epoch})
	f.c.t.wait = 50 * time.Millisecond
	began := time.Now()
	f.feed(poolerUnit, poolerLine(refB, "info", ""))
	if time.Since(began) < 50*time.Millisecond || len(f.sink.Records(refB)) != 0 {
		t.Fatalf("not waited for, or kept")
	}
	f.c.t.wait = time.Hour
	f.feed(poolerUnit, poolerLine(refB, "info", ""), poolerLine(refA, "info", ""))
	if len(f.sink.Records(refB)) != 0 || len(f.records(refA, logs.Supavisor)) != 1 {
		t.Fatalf("after giving up: %v %v", f.sink.Records(refB), f.sink.Records(refA))
	}
}

// A wait that is cut short leaves the line for the next start.
func TestWaitCutShortKeepsTheCursorBefore(t *testing.T) {
	f := newFixture(t)
	f.control(logs.Control{Generated: epoch.Add(-time.Minute), Enabled: true, Refs: []string{refA}})
	f.feed(storageUnit, storageLine(refA, ""))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := f.c.handle(ctx, rawLine{b: []byte(line("next", epoch, storageUnit, storageLine(refC, "")))})
	if err == nil || f.c.last.Cursor != "c1" {
		t.Fatalf("err %v, last %+v", err, f.c.last)
	}
}

// A new project's own units are collected before the control file lists it, and a control file
// that stays old (the registry cannot be read) drops nothing of a listed project.
func TestFirstBootAndStaleControl(t *testing.T) {
	f := newFixture(t)
	f.control(logs.Control{Generated: epoch.Add(-24 * time.Hour), Enabled: true, Refs: []string{refA}, PoolerJSON: true, PoolerJSONSince: epoch})
	f.feed(pgUnit(refC), " 2026-12-08 17:00:00.101 UTC [1] LOG:  database system is ready to accept connections")
	f.feed(authUnit(refC), `{"level":"fatal","msg":"cannot start"}`)
	f.feed(restUnit(refC), `08/Dec/2026:17:00:02 +0000: Listening on port 3000`)
	f.feed(storageUnit, storageLine(refA, ""))
	f.feed(poolerUnit, poolerLine(refA, "info", ""))
	f.done()
	if len(f.sink.Records(refC)) != 3 || len(f.sink.Records(refA)) != 2 || f.c.rejected != 0 {
		t.Fatalf("%d, %d, rejected %d", len(f.sink.Records(refC)), len(f.sink.Records(refA)), f.c.rejected)
	}
}

func TestMessageForms(t *testing.T) {
	text := "\x1b[31mERROR\x1b[0m"
	bytesOf := func(s string) []int {
		var out []int
		for _, b := range []byte(s) {
			out = append(out, int(b))
		}
		return out
	}
	for _, c := range []struct {
		in   any
		want string
	}{
		{"plain", "plain"},
		{bytesOf(text), text},
		{bytesOf("a\xffb"), "a\uFFFDb"},
		{nil, ""},
		{[]any{"one", nil, bytesOf("two")}, "one\ntwo"},
		{[]any{300}, ""},
		{map[string]int{"x": 1}, ""},
		{12, ""},
	} {
		e, err := decodeEntry([]byte(line("c", epoch, storageUnit, c.in)))
		if err != nil || e.msg != c.want || e.unit != storageUnit || e.cursor != "c" || !e.at.Equal(epoch) {
			t.Errorf("MESSAGE %v: %q, %v (%+v)", c.in, e.msg, err, e)
		}
	}
	f := newFixture(t)
	l := line("c1", epoch, authUnit(refA), bytesOf(`{"level":"info","msg":"é`+"\t"+`"}`))
	if err := f.c.handle(context.Background(), rawLine{b: []byte(l)}); err != nil {
		t.Fatal(err)
	}
	// A raw tab is not valid inside a JSON string, so that line is not an Auth line.
	l = line("c2", epoch, authUnit(refA), bytesOf(`{"level":"info","msg":"é"}`))
	if err := f.c.handle(context.Background(), rawLine{b: []byte(l)}); err != nil {
		t.Fatal(err)
	}
	if r := f.one(refA, logs.Auth); r.Attrs["msg"] != "é" {
		t.Errorf("%+v", r)
	}
	// A two-valued MESSAGE of a shared unit is two objects, which is no line.
	l = line("c3", epoch, storageUnit, []any{storageLine(refA, ""), storageLine(refB, "")})
	if err := f.c.handle(context.Background(), rawLine{b: []byte(l)}); err != nil {
		t.Fatal(err)
	}
	if len(f.records(refA, logs.Storage))+len(f.records(refB, logs.Storage)) != 0 {
		t.Error("a joined MESSAGE was attributed")
	}
}

func TestReadLinesSkipsAnOversizedLine(t *testing.T) {
	in := "a\n" + strings.Repeat("x", 3*maxLine) + "\n" + strings.Repeat("y", maxLine) + "\nb\n" + "partial"
	var got []string
	readLines(strings.NewReader(in), func(l rawLine) bool {
		switch {
		case l.oversize:
			got = append(got, "over")
		default:
			got = append(got, strconv.Itoa(len(l.b)))
		}
		return true
	})
	if want := []string{"1", "over", strconv.Itoa(maxLine), "1"}; !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
	f := newFixture(t)
	if err := f.c.handle(context.Background(), rawLine{oversize: true}); err != nil || f.c.rejected != 1 {
		t.Errorf("err %v, rejected %d", err, f.c.rejected)
	}
}

type panicSink struct{ *logtest.Store }

func (s panicSink) Append(ref string, r logs.Record) {
	if strings.Contains(r.Message, "poison") {
		panic("poison")
	}
	s.Store.Append(ref, r)
}

func TestPanicSkipsTheLineAndMovesOn(t *testing.T) {
	f := newFixture(t)
	f.c.sink = panicSink{f.sink}
	f.feed(authUnit(refA), `{"level":"info","msg":"poison"}`)
	if f.c.last.Cursor != "c1" || f.c.rejected != 1 {
		t.Fatalf("last %+v, rejected %d", f.c.last, f.c.rejected)
	}
	f.feed(pgUnit(refA), "[local] 2026-12-08 17:00:00.000 UTC [1] u@d LOG:  poison")
	f.done()
	f.feed(authUnit(refA), `{"level":"info","msg":"fine"}`)
	f.one(refA, logs.Auth)
	f.c.checkpoint()
	if f.c.saved.Cursor != "c3" {
		t.Errorf("saved %+v", f.c.saved)
	}
}

type flushSink struct {
	*logtest.Store
	flushed *[]string
	cursor  string
}

func (s flushSink) Flush(string) {
	b, _ := os.ReadFile(s.cursor)
	*s.flushed = append(*s.flushed, string(b))
}
func (s flushSink) Dropped() int64 { return 7 }

// The cursor never passes a record that is not written and flushed.
func TestCheckpoint(t *testing.T) {
	f := newFixture(t)
	var flushed []string
	f.c.sink = flushSink{f.sink, &flushed, f.c.o.CursorPath}
	f.feed(authUnit(refA), `{"level":"info","msg":"one"}`)
	f.feed(pgUnit(refA), "[local] 2026-12-08 17:00:00.000 UTC [1] u@d ERROR:  boom")
	f.feed(authUnit(refA), `{"level":"info","msg":"two"}`)
	f.c.checkpoint()
	if len(flushed) != 1 || flushed[0] != "" {
		t.Fatalf("the sink is flushed before the cursor is written: %q", flushed)
	}
	if f.c.saved.Cursor != "c1" {
		t.Fatalf("saved %+v, want before the entry that waits", f.c.saved)
	}
	// A restart reads the entry again, from before its first line.
	g := New(f.c.o)
	g.loadCursor()
	if g.last.Cursor != "c1" || !g.last.Time.Equal(epoch.Add(time.Millisecond)) {
		t.Fatalf("loaded %+v", g.last)
	}
	f.c.rewind()
	if f.c.last.Cursor != "c1" || len(f.c.pg.order) != 0 {
		t.Fatalf("rewound to %+v", f.c.last)
	}
	f.c.writeStatus()
	st, err := logs.ReadStatus(f.c.o.StatusPath)
	if err != nil || st.Dropped != 7 {
		t.Errorf("%+v %v", st, err)
	}
}

func TestSameEntrySameID(t *testing.T) {
	a, b := newFixture(t), newFixture(t)
	for _, f := range []*fixture{a, b} {
		f.feed(authUnit(refA), `{"level":"info","msg":"one"}`)
	}
	if x, y := a.one(refA, logs.Auth).ID, b.one(refA, logs.Auth).ID; x != y {
		t.Errorf("%s != %s", x, y)
	}
	if recordID("n1", "c1", epoch) == recordID("n2", "c1", epoch) || recordID("n1", "c1", epoch) == recordID("n1", "c2", epoch) {
		t.Error("ids collide")
	}
}

func TestStartPosition(t *testing.T) {
	f := newFixture(t)
	now := epoch
	f.c.o.Now = func() time.Time { return now }
	window := now.Add(-28 * 24 * time.Hour)
	if cur, since := f.c.start(false); cur != "" || !since.Equal(window) {
		t.Errorf("no cursor: %q %v", cur, since)
	}
	f.c.last = position{"abc", now.Add(-time.Hour)}
	if cur, _ := f.c.start(false); cur != "abc" {
		t.Errorf("a fresh cursor: %q", cur)
	}
	if cur, since := f.c.start(true); cur != "" || !since.Equal(f.c.last.Time) {
		t.Errorf("a refused cursor: %q %v", cur, since)
	}
	f.c.last = position{"abc", now.Add(-29 * 24 * time.Hour)}
	if cur, since := f.c.start(false); cur != "" || !since.Equal(window) {
		t.Errorf("a stale cursor: %q %v", cur, since)
	}
	f.c.ctl.RetentionSeconds = 90 * 24 * 3600 // a longer retention reads further back
	f.c.last = position{}
	if _, since := f.c.start(false); !since.Equal(now.Add(-90 * 24 * time.Hour)) {
		t.Errorf("a 90 day retention: %v", since)
	}
	f.c.ctl.RetentionSeconds = 3600
	f.c.last = position{"abc", now.Add(-2 * time.Hour)}
	if cur, since := f.c.start(false); cur != "" || !since.Equal(now.Add(-time.Hour)) {
		t.Errorf("older than the retention: %q %v", cur, since)
	}
	args := journalArgs("", time.Unix(1700000000, 5), true)
	want := []string{"--quiet", "--follow", "--no-tail", "--all", "--output=json", "--output-fields=MESSAGE,_SYSTEMD_UNIT", "--since=@1700000000", "_SYSTEMD_SLICE=supavise.slice"}
	if !slices.Equal(args, want) {
		t.Errorf("args %v", args)
	}
	if got := journalArgs("s=1;i=2", time.Unix(1, 0), true); got[6] != "--after-cursor=s=1;i=2" {
		t.Errorf("args %v", got)
	}
}

func TestRateLimit(t *testing.T) {
	f := newFixture(t)
	now := epoch
	f.c.o.Now = func() time.Time { return now }
	k := series{refA, logs.Auth}
	for i := range rateBurst + 25 {
		f.c.write(refA, logs.Auth, epoch, strconv.Itoa(i), parsed{message: "{}", attrs: map[string]string{}})
	}
	if n := len(f.sink.Records(refA)); n != rateBurst || f.c.dropped != 25 {
		t.Fatalf("%d records, %d dropped", n, f.c.dropped)
	}
	// Another stream and another project have their own bucket; record time refills.
	if !f.c.allow(series{refA, logs.Postgres}, epoch) || !f.c.allow(series{refB, logs.Auth}, epoch) || !f.c.allow(k, epoch.Add(time.Second)) {
		t.Error("refused")
	}
	f.c.notices(now, false)
	f.c.buckets[k].dropped = 3
	f.c.notices(now.Add(time.Second), false)
	var notes []string
	for _, r := range f.sink.Records(refA) {
		if strings.Contains(r.Message, "dropped") {
			notes = append(notes, r.Message)
			if r.Severity != logs.Warning || r.Attrs["identifier"] != refA || r.Attrs["level"] != "warning" {
				t.Errorf("notice %+v", r)
			}
		}
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "supavise: dropped 25 log records (rate limit)") {
		t.Fatalf("notices %v", notes)
	}
	f.c.notices(now.Add(time.Minute), false)
	if f.c.buckets[k].dropped != 0 {
		t.Error("the second notice was not written after a minute")
	}
}

func TestUnrecognizedFormatIsReported(t *testing.T) {
	f := newFixture(t)
	now := epoch
	f.c.o.Now = func() time.Time { return now }
	f.c.nextControl = epoch.Add(time.Hour)
	for range unrecognizedMin {
		f.feed(authUnit(refA), "plain text")
		f.feed(pgUnit(refA), "supabase-postgres: noise")
		f.feed(storageUnit, "plain text")
	}
	for range unrecognizedMin - 1 {
		f.feed(restUnit(refA), "few")
	}
	f.c.checkHealth(now)
	if len(f.sink.Records(refA)) != 0 {
		t.Fatal("reported before the time")
	}
	now = now.Add(unrecognizedFor)
	f.c.checkHealth(now)
	f.c.checkHealth(now.Add(time.Hour))
	r := f.one(refA, logs.Auth)
	if r.Severity != logs.Warning || !strings.Contains(r.Message, "do not match the expected format; run supavise logs") {
		t.Errorf("%+v", r)
	}
	if len(f.sink.Records(refA)) != 1 {
		t.Errorf("other streams were told: %+v", f.sink.Records(refA))
	}
	// A good line forgets the count; a pooler that writes text was not asked for anything else.
	f.feed(authUnit(refA), `{"level":"info","msg":"ok"}`)
	if f.c.units[authUnit(refA)] != nil {
		t.Error("the count stayed")
	}
	f.control(logs.Control{Generated: epoch, Enabled: true})
	f.feed(poolerUnit, "17:00:00.123 [info] text")
	if f.c.units[poolerUnit] != nil {
		t.Error("a text pooler is counted")
	}
}

// fakeJournal hands out one scripted follow per start of a follow, and one scripted read, which
// ends after its output, per start without --follow (the backlog).
type fakeJournal struct {
	mu                  sync.Mutex
	args, backArgs      [][]string
	follows, backFollow []follow
}

type follow struct {
	out  string
	fail error // returned by Close after the output ended; the follow does not stay open
	// hold keeps a read that is not a follow open, as a follow is; more gives it lines later.
	hold bool
	more chan string
}

func (j *fakeJournal) Start(ctx context.Context, args []string) (io.ReadCloser, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	following := slices.Contains(args, "--follow")
	list, queue := &j.args, &j.follows
	if !following {
		list, queue = &j.backArgs, &j.backFollow
	}
	*list = append(*list, args)
	var fo follow
	if len(*queue) > 0 {
		fo, *queue = (*queue)[0], (*queue)[1:]
	}
	r, w := io.Pipe()
	go func() {
		_, _ = io.WriteString(w, fo.out)
		for open := fo.fail == nil && (following || fo.hold); open; {
			select {
			case m := <-fo.more:
				_, _ = io.WriteString(w, m)
			case <-ctx.Done():
				open = false
			}
		}
		_ = w.Close()
	}()
	return &fakeProc{r, fo.fail}, nil
}

func (j *fakeJournal) starts() [][]string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.args)
}

func (j *fakeJournal) reads() [][]string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.backArgs)
}

type fakeProc struct {
	*io.PipeReader
	err error
}

func (p *fakeProc) Close() error { _ = p.PipeReader.Close(); return p.err }

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Run waits for a control file, follows, restarts a journalctl that ended, falls back from a
// refused cursor, stops when logs are turned off and saves its place.
func TestRun(t *testing.T) {
	dir := t.TempDir()
	sink := logtest.New()
	at := time.Now().Add(-time.Minute)
	j := &fakeJournal{follows: []follow{
		{out: line("c1", at, authUnit(refA), `{"level":"info","msg":"one"}`) + "\n", fail: errors.New("journalctl: gone")},
		{fail: errors.New("journalctl: Failed to seek to cursor")},
		{out: line("c2", at.Add(time.Second), pgUnit(refA), "[local] 2026-12-08 17:00:00.000 UTC [1] u@d LOG:  two") + "\n"},
	}}
	c := New(Options{
		Sink: func(logs.Control) logs.Sink { return sink }, Journal: j,
		ControlPath: filepath.Join(dir, "control.json"), StatusPath: filepath.Join(dir, "status.json"),
		CursorPath: filepath.Join(dir, "cursor.json"), Log: discard(),
	})
	c.t = timing{
		tick: 5 * time.Millisecond, flush: 10 * time.Millisecond, control: 5 * time.Millisecond, status: 10 * time.Millisecond,
		pending: 30 * time.Millisecond, wait: time.Second, healthy: 50 * time.Millisecond,
		backoff: 5 * time.Millisecond, maxBack: 20 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	status := func() logs.Status { s, _ := logs.ReadStatus(c.o.StatusPath); return s }
	waitFor(t, "the status without a control file", func() bool { return strings.Contains(status().Reason, "control file") })
	if len(j.starts()) != 0 {
		t.Fatal("followed without a control file")
	}
	ctl := logs.Control{Generated: time.Now(), Enabled: true, NodeID: "n1", Refs: []string{refA}}
	if err := logs.WriteControl(c.o.ControlPath, ctl); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "three follows", func() bool { return len(j.starts()) >= 3 })
	waitFor(t, "both records", func() bool { return len(sink.Records(refA)) >= 2 })
	waitFor(t, "a healthy follow", func() bool { return status().Following })
	starts := j.starts()
	if !strings.HasPrefix(starts[0][6], "--since=@") || starts[1][6] != "--after-cursor=c1" || starts[2][6] != "--since=@"+strconv.FormatInt(at.Unix(), 10) {
		t.Errorf("starts %v", starts)
	}
	cursor := func() string { b, _ := os.ReadFile(c.o.CursorPath); return string(b) }
	waitFor(t, "the cursor", func() bool { return strings.Contains(cursor(), `"c2"`) })

	ctl.Enabled = false
	if err := logs.WriteControl(c.o.ControlPath, ctl); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the status of disabled logs", func() bool { s := status(); return !s.Following && strings.Contains(s.Reason, "disabled") })
	n := len(j.starts())
	time.Sleep(50 * time.Millisecond)
	if len(j.starts()) != n {
		t.Error("followed with logs disabled")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
}

// A follow that keeps ending is not a healthy one.
func TestRunReportsAFollowThatKeepsFailing(t *testing.T) {
	f := newFixture(t)
	j := &fakeJournal{}
	for range 1000 {
		j.follows = append(j.follows, follow{fail: errors.New("journalctl: no permission")})
	}
	f.c.o.Journal = j
	var logged bytes.Buffer // the collector's goroutine writes it; read after Run returned
	f.c.o.Log = slog.New(slog.NewTextHandler(&logged, nil))
	f.c.t.status, f.c.t.backoff, f.c.t.maxBack = 5*time.Millisecond, time.Millisecond, 5*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.c.Run(ctx) }()
	waitFor(t, "several starts", func() bool { return len(j.starts()) > 5 })
	var reason string
	waitFor(t, "the reason", func() bool {
		s, _ := logs.ReadStatus(f.c.o.StatusPath)
		reason = s.Reason
		return !s.Following && s.Reason == whyFollowFailed
	})
	cancel()
	<-done
	// Callers of the API read the reason; what journalctl said stays on the server.
	if strings.Contains(reason, "no permission") || !strings.Contains(logged.String(), "no permission") {
		t.Errorf("reason %q, log %q", reason, logged.String())
	}
}

// Lines the pooler printed before it wrote JSON are not parsed, whatever they look like.
func TestPoolerTextHistoryIsNotParsed(t *testing.T) {
	f := newFixture(t)
	since := epoch.Add(time.Minute)
	f.control(logs.Control{Generated: epoch.Add(time.Hour), Enabled: true, Refs: []string{refA}, PoolerJSON: true, PoolerJSONSince: since})
	feed := func(cursor string, at time.Time) {
		t.Helper()
		l := line(cursor, at, poolerUnit, poolerLine(refA, "info", ""))
		if err := f.c.handle(context.Background(), rawLine{b: []byte(l)}); err != nil {
			t.Fatal(err)
		}
	}
	feed("old", since.Add(-time.Microsecond))
	if len(f.sink.Records(refA)) != 0 || f.c.units[poolerUnit] != nil || f.c.last.Cursor != "old" {
		t.Fatalf("records %v, health %v, last %+v", f.sink.Records(refA), f.c.units[poolerUnit], f.c.last)
	}
	feed("new", since)
	f.one(refA, logs.Supavisor)

	f.control(logs.Control{Generated: epoch.Add(time.Hour), Enabled: true, Refs: []string{refA}, PoolerJSON: true})
	feed("unknown", since.Add(time.Second))
	f.one(refA, logs.Supavisor)
}

func TestJournalStore(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 8, 17, 30, 0, 0, time.UTC)
	var offset atomic.Int64 // the store's own goroutine reads the clock too
	clock := func() time.Time { return now.Add(time.Duration(offset.Load())) }
	j := &JournalStore{Root: root, Now: clock, Log: discard(),
		Free: func(string) (uint64, uint64, error) { return 1 << 40, 1 << 40, nil }}
	defer j.Close()
	if keep, ok := j.keep(refA); keep || ok {
		t.Error("without a control file something may be deleted")
	}
	sink := j.Sink(logs.Control{Generated: now, Refs: []string{refA}})
	if sink == nil {
		t.Fatal("no sink")
	}
	if again := j.Sink(logs.Control{Generated: now, Refs: []string{refA}, MaxProjectBytes: 1 << 20}); again != sink {
		t.Error("a second store was opened")
	}
	if keep, ok := j.keep(refA); !keep || !ok {
		t.Errorf("a listed ref: %v %v", keep, ok)
	}
	if keep, ok := j.keep(refB); keep || !ok {
		t.Errorf("an unlisted ref: %v %v", keep, ok)
	}
	// The daemon stopped renewing the file: nothing is deleted.
	offset.Store(int64(keepFresh))
	if _, ok := j.keep(refB); ok {
		t.Error("an old control file deletes")
	}
	sink.Append(refA, logs.Record{Time: now.UnixMicro(), ID: logs.NewID(now, 1), Stream: logs.Auth, Message: "x"})
	sink.Append(refA, logs.Record{Time: now.UnixMicro(), ID: logs.NewID(now, 2), Stream: logs.Edge, Message: "x"})
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if m, _ := filepath.Glob(filepath.Join(root, refA, "*", "*.jsonl")); len(m) != 1 || !strings.Contains(m[0], string(logs.Auth)) {
		t.Errorf("files %v: only the journal streams are this store's", m)
	}
	if r, p, total := limits(logs.Control{}); r != 28*24*time.Hour || p != 512<<20 || total != 5120<<20 {
		t.Errorf("default limits %v %d %d", r, p, total)
	}
	bad := &JournalStore{Root: filepath.Join(root, refA, string(logs.Auth), "x\x00"), Log: discard()}
	if s := bad.Sink(logs.Control{}); s != nil {
		t.Errorf("a store that cannot be opened gives %v", s)
	}
}
