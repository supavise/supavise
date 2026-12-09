package redact

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/supavise/supavise/internal/logs"
)

const secret = "hunter2-Zq9"

func TestSQLLiterals(t *testing.T) {
	for name, in := range map[string]string{
		"plain":              `create role app login password 'hunter2-Zq9'`,
		"doubled quote":      `alter role app password 'it''s hunter2-Zq9'`,
		"escape string":      `alter role app password E'a\'hunter2-Zq9'`,
		"lower escape":       `alter role app password e'\\hunter2-Zq9'`,
		"dollar":             `alter role app password $$hunter2-Zq9$$`,
		"tagged dollar":      `alter role app password $pw$a $$ hunter2-Zq9$pw$`,
		"two dollar quotes":  `select set_secret($$a$$$$hunter2-Zq9$$)`,
		"unterminated":       `alter role app password 'hunter2-Zq9`,
		"unterminated E":     `alter role app password E'hunter2-Zq9\`,
		"unterminated $":     `alter role app password $x$hunter2-Zq9`,
		"block comment":      `alter role app password /* don't */ 'hunter2-Zq9'`,
		"nested comment":     `alter role app password /* a /* it's */ b' */ 'hunter2-Zq9'`,
		"line comment":       "alter role app password -- it's new\n 'hunter2-Zq9'",
		"secret in comment":  `select 1 -- password is 'hunter2-Zq9'`,
		"quoted identifier":  `create user "o'brien" password 'hunter2-Zq9'`,
		"user mapping":       `CREATE USER MAPPING FOR app SERVER f OPTIONS (user 'a', pw 'hunter2-Zq9')`,
		"user /**/ mapping":  `ALTER USER /* x */ MAPPING FOR app SERVER f OPTIONS (SET pw 'hunter2-Zq9')`,
		"quoted function":    `select "vault"."create_secret"('hunter2-Zq9', 'name')`,
		"unqualified":        `SELECT create_secret('hunter2-Zq9')`,
		"jwt setting":        `ALTER DATABASE postgres SET "app.settings.jwt_secret" TO 'hunter2-Zq9'`,
		"subscription":       `create subscription s connection 'host=a dbname=b hunter2-Zq9' publication p`,
		"dblink":             `select * from dblink('host=a hunter2-Zq9', 'select 1')`,
		"quoted by an error": `unterminated quoted string at or near "'hunter2-Zq9" while setting password`,
		"in a context":       `SQL statement "alter role a password 'hunter2-Zq9'"`,
		"dollar in quotes":   `syntax error at or near "$$hunter2-Zq9" (password)`,
		"upper case":         `ALTER ROLE app PASSWORD 'hunter2-Zq9'`,
	} {
		got := SQL(in)
		if strings.Contains(got, "hunter2") {
			t.Errorf("%s: %q -> %q", name, in, got)
		}
		if again := SQL(got); again != got {
			t.Errorf("%s: not idempotent: %q -> %q", name, got, again)
		}
	}
}

func TestSQLKeepsTheRest(t *testing.T) {
	for in, want := range map[string]string{
		`select 'hello' from t`:                         `select 'hello' from t`,
		`select a where password = $1 and b = $2`:       `select a where password = $1 and b = $2`,
		`update "Users" set token = 'abc' -- ok`:        `update "Users" set token = 'REDACTED' -- ok`,
		`password authentication failed for user "bob"`: `password authentication failed for user "bob"`,
		`select secret, 'x', e'y', col$a from t`:        `select secret, 'REDACTED', 'REDACTED', col$a from t`,
	} {
		if got := SQL(in); got != want {
			t.Errorf("SQL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestShapes(t *testing.T) {
	const jwtValue = "eyJhbGciOiJIUzI1NiJ9.eyJyb2xlIjoiYW5vbiJ9.c2lnbmF0dXJlLXZhbHVl"
	for in, want := range map[string]string{
		`connecting host=a password=hunter2 dbname=b`:              `connecting host=a password=REDACTED dbname=b`,
		`host=a PASSWORD = 'two words' x`:                          `host=a PASSWORD = 'REDACTED' x`,
		`PGPASSWORD=hunter2`:                                       `PGPASSWORD=REDACTED`,
		`host=a password=ab&hunter2 dbname=b`:                      `host=a password=REDACTED dbname=b`,
		`conninfo "password=a&b#c host=x"`:                         `conninfo "password=REDACTED host=x"`,
		`GET /a?password=x&keep=1`:                                 `GET /a?password=REDACTED&keep=1`,
		`dial postgres://u:p%40ss@db:5432/x failed`:                `dial postgres://REDACTED@db:5432/x failed`,
		`https://a:b@c@example.com/p`:                              `https://REDACTED@example.com/p`,
		`see https://example.com/a@b`:                              `see https://example.com/a@b`,
		`v SCRAM-SHA-256$4096:c2FsdA==$a2V5:c2Vy end`:              `v REDACTED end`,
		`md50123456789abcdef0123456789abcdef`:                      `REDACTED`,
		`key ` + jwtValue + ` end`:                                 `key REDACTED end`,
		`cut eyJhbGciOiJIUzI1NiJ9.eyJyb2xl`:                        `cut REDACTED`,
		`sb_secret_AbC-123_x and sb_publishable_zz9`:               `sb_secret_REDACTED and sb_publishable_REDACTED`,
		`sbp_0123456789abcdef0123456789abcdef`:                     `sbp_REDACTED`,
		`Authorization: Bearer abcDEF123456==`:                     `Authorization: Bearer REDACTED`,
		`bearer%20abcDEF123456`:                                    `bearer%20REDACTED`,
		`Bearer ` + jwtValue:                                       `Bearer REDACTED`,
		`GET /a?select=*&apikey=abc&Token=d#access_token=e&type=f`: `GET /a?select=*&apikey=REDACTED&Token=REDACTED#access_token=REDACTED&type=f`,
		`/a?%61ccess_%54oken=abc&CODE=1&key=2&sig=3&pwd=4&pass=5`:  `/a?%61ccess_%54oken=REDACTED&CODE=REDACTED&key=REDACTED&sig=REDACTED&pwd=REDACTED&pass=REDACTED`,
		`/a?X-Amz-Signature=ab&X-Amz-Credential=c&code_verifier=d`: `/a?X-Amz-Signature=REDACTED&X-Amz-Credential=REDACTED&code_verifier=REDACTED`,
		`/a?monkey=1&error_code=2&passenger=3`:                     `/a?monkey=1&error_code=2&passenger=3`,
		"The failed archive command was: wal-g push x --k s3cr3t":  `The failed archive command was: REDACTED`,
		`recovery_end_command "rm -f /x s3cr3t": exit code 1`:      `recovery_end_command "REDACTED": exit code 1`,
		`could not execute restore command "fetch s3cr3t"`:         `could not execute restore command "REDACTED"`,
	} {
		got := String(in)
		if got != want {
			t.Errorf("String(%q)\n got %q\nwant %q", in, got, want)
		}
		if again := String(got); again != got {
			t.Errorf("not idempotent: %q -> %q", got, again)
		}
	}
}

func TestRecordQueryRules(t *testing.T) {
	for _, tc := range []struct {
		stream       logs.Stream
		path, search string
		want         string
	}{
		{logs.Edge, "/rest/v1/t", "?select=a&name=eq.bob&token=x'y", "?select=a&name=eq.bob&token=REDACTED"},
		{logs.Edge, "/graphql/v1", "query=abc&apikey=k", "query=abc&apikey=REDACTED"},
		{logs.Edge, "/storage/v1/object/a", "download=f&token=t", "download=f&token=REDACTED"},
		{logs.Edge, "/auth/v1/verify", "?type=signup&email=a%40b.c&flag&x=", "?type=REDACTED&email=REDACTED&flag&x="},
		{logs.Edge, "/functions/v1/hello", "?a=1#b=2", "?a=REDACTED#b=REDACTED"},
		{logs.Edge, "/realtime/v1/websocket", "?vsn=1.0.0", "?vsn=REDACTED"},
		{logs.Edge, "/restful", "?a=1", "?a=REDACTED"},
		{logs.PostgREST, "/t", "?id=eq.1&secret=a", "?id=eq.1&secret=REDACTED"},
		{logs.Edge, "/rest/v1/t", "password=eq.a&select=b", "password=REDACTED&select=b"},
	} {
		r := logs.Record{Stream: tc.stream, Attrs: map[string]string{"request.path": tc.path, "request.search": tc.search}}
		Record(&r)
		if got := r.Attrs["request.search"]; got != tc.want {
			t.Errorf("%s %s%s: search %q, want %q", tc.stream, tc.path, tc.search, got, tc.want)
		}
		before := maps.Clone(r.Attrs)
		Record(&r)
		if !maps.Equal(before, r.Attrs) {
			t.Errorf("%s %s: not idempotent: %v -> %v", tc.stream, tc.path, before, r.Attrs)
		}
	}
	r := logs.Record{Stream: logs.Storage, Attrs: map[string]string{"req.url": "/object/sign/a?token=abc&w=1"}}
	Record(&r)
	if got := r.Attrs["req.url"]; got != "/object/sign/a?token=REDACTED&w=1" {
		t.Errorf("req.url %q", got)
	}
}

func TestRecordPostgresAsAWhole(t *testing.T) {
	r := logs.Record{Stream: logs.Postgres, Message: "duplicate key", Attrs: map[string]string{
		"parsed.query":     "select set_password($1)",
		"parsed.detail":    "parameters: $1 = 'hunter2-Zq9'",
		"parsed.context":   `SQL statement "select 'hunter2-Zq9'"`,
		"parsed.user_name": "o'brien",
	}}
	Record(&r)
	for k, v := range r.Attrs {
		if strings.Contains(v, "hunter2") {
			t.Errorf("%s kept the secret: %q", k, v)
		}
	}
	if r.Attrs["parsed.user_name"] != "o'brien" {
		t.Errorf("user name changed: %q", r.Attrs["parsed.user_name"])
	}
	r = logs.Record{Stream: logs.Postgres, Message: "statement: select 'plain'"}
	Record(&r)
	if r.Message != "statement: select 'plain'" {
		t.Errorf("message changed: %q", r.Message)
	}
}

func TestRecordKeepsJSONValid(t *testing.T) {
	// As GoTrue writes it: the ampersand escaped.
	raw := `{"level":"warning","referer":"http://x/cb?a=1\u0026token=` + secret + `","error":"password=` + secret + `\"","status":400,"n":12345678901234567,"list":["<&>","Bearer abcdefgh12345"]}`
	r := logs.Record{Stream: logs.Auth, Message: raw}
	Record(&r)
	var v map[string]any
	if err := json.Unmarshal([]byte(r.Message), &v); err != nil {
		t.Fatalf("not JSON: %v: %s", err, r.Message)
	}
	if strings.Contains(r.Message, "hunter2") || strings.Contains(r.Message, "abcdefgh12345") {
		t.Fatalf("secret kept: %s", r.Message)
	}
	if got := v["referer"]; got != "http://x/cb?a=REDACTED&token=REDACTED" {
		t.Errorf("referer %q", got)
	}
	for _, want := range []string{`"n":12345678901234567`, `"<&>"`, `&token=`} {
		if !strings.Contains(r.Message, want) {
			t.Errorf("missing %s in %s", want, r.Message)
		}
	}
	before := r.Message
	Record(&r)
	if r.Message != before {
		t.Errorf("not idempotent: %s", r.Message)
	}
	clean := `{"b":1, "a":"x\u0026y"}`
	r = logs.Record{Stream: logs.Auth, Message: clean}
	Record(&r)
	if r.Message != clean {
		t.Errorf("a clean message was rewritten: %s", r.Message)
	}
}

// pino writes a key twice when a binding and a field share its name; decoding keeps the last only.
func TestRecordJSONRepeatedAndSecretKeys(t *testing.T) {
	for _, in := range []string{
		`{"url":"/o?token=` + secret + `","url":"/clean"}`,
		`{"a":{"e":"Bearer ` + secret + `","e":1},"b":2}`,
		`{"Bearer ` + secret + `":1}`,
		`{"list":[{"postgres://u:` + secret + `@h/db":"x"}]}`,
	} {
		r := logs.Record{Stream: logs.Storage, Message: in}
		Record(&r)
		if strings.Contains(r.Message, "hunter2") || !json.Valid([]byte(r.Message)) {
			t.Errorf("%s -> %s", in, r.Message)
		}
	}
}

func TestExact(t *testing.T) {
	long := "Zx8!k2Lm9Qp4Rt6Vw1Yb3Nc5Hd7Fg0Js-tail-of-the-value"
	mid := "sixteen-chars-ok"
	short := "short-password!"
	quoted := `smtp"pa\ss<word>&123`
	header := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9"
	sig := "Sg1abcdefghijklmnopqrstuvwxyz0123456789ABCD"
	key := header + ".eyJyb2xlIjoic2VydmljZSJ9." + sig
	x := NewExact([]string{long, mid, short, quoted, key, ""})
	other := header + ".eyJvdGhlciI6dHJ1ZX0.unrelated"
	asJSON, _ := json.Marshal(quoted)
	r := logs.Record{Message: "a " + long + " b " + mid + " c " + short, Attrs: map[string]string{
		"prefix": "cut " + long[:30] + " end",
		"under":  long[:23],
		"json":   string(asJSON),
		"mid":    mid[:15],
		"key":    key,
		"sig":    "x " + sig[:26],
		"other":  other,
	}}
	x.Record(&r)
	if want := "a REDACTED b REDACTED c " + short; r.Message != want {
		t.Errorf("message %q, want %q", r.Message, want)
	}
	for k, want := range map[string]string{
		"prefix": "cut REDACTED end",
		"under":  long[:23],
		"mid":    mid[:15],
		"key":    "REDACTED",
		"sig":    "x REDACTED",
		"other":  other,
	} {
		if r.Attrs[k] != want {
			t.Errorf("%s: %q, want %q", k, r.Attrs[k], want)
		}
	}
	if strings.Contains(r.Attrs["json"], "word") {
		t.Errorf("escaped form kept: %q", r.Attrs["json"])
	}
	// The remainder after a prefix goes whether or not it agrees with the secret.
	g := logs.Record{Message: long[:24] + "WRONGGUESS next"}
	x.Record(&g)
	if g.Message != "REDACTED next" {
		t.Errorf("guess: %q", g.Message)
	}
	// Many runs of one prefix in one field.
	g = logs.Record{Message: strings.Repeat(long[:24]+"xyz, ", 1000) + "end"}
	x.Record(&g)
	if want := strings.Repeat("REDACTED, ", 1000) + "end"; g.Message != want {
		t.Errorf("repeated prefix: %d bytes", len(g.Message))
	}
	(*Exact)(nil).Record(&g)
	NewExact(nil).Record(&g)
}

func FuzzRecord(f *testing.F) {
	f.Add(`alter role a password 'x' /* y */ "z'" $$ a`)
	f.Add(`{"a":"?token=1&password=2"}`)
	f.Fuzz(func(t *testing.T, s string) {
		for _, stream := range []logs.Stream{logs.Postgres, logs.Auth, logs.Edge} {
			r := logs.Record{Stream: stream, Message: s, Attrs: map[string]string{"request.search": s, "request.path": s, "parsed.query": s}}
			Record(&r)
		}
		SQL(s)
	})
}

// Whatever surrounds it, the literal after PASSWORD in a well-formed statement goes.
func FuzzPasswordLiteral(f *testing.F) {
	f.Add("app", "it's /* here */")
	f.Add(`o"'brien`, "-- $$")
	f.Fuzz(func(t *testing.T, role, comment string) {
		if strings.Contains(comment, "*/") || strings.Contains(comment, "/*") {
			return
		}
		in := `alter role "` + strings.ReplaceAll(role, `"`, `""`) + `" /*` + comment + `*/ password 'Zq9hunter2Zq9'`
		if got := SQL(in); strings.Contains(got, "Zq9hunter2Zq9") && !strings.Contains(role+comment, "Zq9hunter2Zq9") {
			t.Errorf("%q -> %q", in, got)
		}
	})
}
