package collect

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/logtest"
	"github.com/supavise/supavise/internal/secrets"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func seeds() []string {
	return []string{
		" 2026-12-08 17:00:00.101 UTC [812] LOG:  checkpoint starting: time",
		"127.0.0.1 2026-12-08 17:00:02.333 -0700 [902] a@b STATEMENT:  select 'x",
		"\t  id int primary key",
		`{"component":"api","level":"warning","msg":"request completed","status":400,"auth_event":{"a":1}}`,
		`127.0.0.1 - anon [08/Dec/2026:17:00:00 +0000] "GET /todos?a=1 HTTP/1.1" 401 - "" "x"`,
		`08/Dec/2026:17:00:01 +0000: {"code":"53300","message":"m"}`,
		storageLine(refA, `,"res":{"statusCode":500},"req":{"url":"/x"}`),
		poolerLine(refA, "info", ""),
		`{"tenantId":1,"tenantId":"x"}`,
		strings.Repeat("{", 100),
	}
}

// Every parser takes any text without failing, and a shared service's record always names a
// well-formed project.
func FuzzParsers(f *testing.F) {
	for _, s := range seeds() {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		parsePostgresLine(s)
		if p, v := parseAuth(s); v == accepted && utf8.ValidString(s) {
			if !json.Valid([]byte(fitJSON(p.message))) {
				t.Errorf("not JSON: %q", p.message)
			}
		}
		parsePostgREST(s)
		for _, parse := range []func(string) (parsed, verdict){parseStorage, parseSupavisor} {
			if p, v := parse(s); v == accepted && (!secrets.ValidRef(p.ref) || !strings.HasPrefix(p.identifier, p.ref)) {
				t.Errorf("%q: ref %q, identifier %q", s, p.ref, p.identifier)
			}
		}
	})
}

// A line of a project's own unit never reaches another project, whatever it says.
func FuzzEntries(f *testing.F) {
	for _, s := range seeds() {
		f.Add(line("c", epoch, pgUnit(refA), s))
		f.Add(line("c", epoch, authUnit(refA), s))
		f.Add(line("c", epoch, restUnit(refA), s))
	}
	f.Add(`{"MESSAGE":[1,2,null],"_SYSTEMD_UNIT":["x"]}`)
	f.Fuzz(func(t *testing.T, raw string) {
		sink := logtest.New()
		c := New(Options{Sink: func(logs.Control) logs.Sink { return sink }, Log: discard()})
		c.sink = sink
		c.setControl(logs.Control{Generated: time.Date(9000, 1, 1, 0, 0, 0, 0, time.UTC), Enabled: true, Refs: []string{refA, refB}})
		if err := c.handle(context.Background(), rawLine{b: []byte(raw)}); err != nil {
			t.Fatal(err)
		}
		for len(c.pg.order) > 0 {
			c.pgEmit(c.pg.order[0])
		}
		e, err := decodeEntry([]byte(raw))
		if err != nil {
			return
		}
		if u, ok := classify(e.unit); ok && u.ref != "" {
			for _, ref := range sink.Refs() {
				if ref != u.ref {
					t.Errorf("a line of %s reached %s", e.unit, ref)
				}
			}
		}
	})
}
