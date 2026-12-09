package query

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/logtest"
	"github.com/supavise/supavise/internal/mesh/peerapi"
)

// The postmaster names the statement of a backend that died in the DETAIL of its report.
func TestStatementOfACrashedBackendIsWithheld(t *testing.T) {
	s := logtest.New()
	put(s, logs.Postgres, time.Minute, "server process (PID 5) was terminated by signal 9: Killed",
		"parsed.detail", "Failed process was running: alter role app password 'hunter2'")
	e := newEngine(s)
	hidden := func(q *logs.QueryRequest) { q.Withhold = true }
	if n := count(t, ask(e, "select count() as n from logs where log_attributes['parsed.detail'] like '%hunter2%'", hidden)); n != 0 {
		t.Fatal("searchable", n)
	}
	got := rows(t, ask(e, "select log_attributes['parsed.detail'] as d from logs", hidden), 1)
	if got[0]["d"] != "Failed process was running: "+withheld {
		t.Fatal(got)
	}
}

// One project, or one caller over several projects, may not take every waiting place: the others
// could then not even wait.
func TestOneShareCannotFillTheQueue(t *testing.T) {
	for name, of := range map[string]func(i int) (ref, user string){
		"project": func(i int) (string, string) { return "p", fmt.Sprint("u", i) },
		"caller":  func(i int) (string, string) { return fmt.Sprint("p", i), "u" },
	} {
		t.Run(name, func(t *testing.T) {
			l := newLimiter(1)
			l.wait = time.Minute
			first, err := l.acquire(context.Background(), "p", "u")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, maxWaiting+1)
			wait := func(ref, user string) {
				go func() {
					release, err := l.acquire(ctx, ref, user)
					if err == nil {
						release()
					}
					done <- err
				}()
			}
			for i := range maxWaiting {
				wait(of(i))
			}
			// All but the share that may wait are turned away at once.
			for range maxWaiting - maxWaitingShare {
				select {
				case err := <-done:
					if !errors.Is(err, errBusy) {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("one share holds", l.waiting(), "places")
				}
			}
			until(t, func() bool { return l.waiting() == maxWaitingShare })
			wait("other", "someone")
			until(t, func() bool { return l.waiting() == maxWaitingShare+1 })
			cancel()
			for range maxWaitingShare + 1 {
				<-done
			}
			first()
			if l.running != 0 || l.waiting() != 0 {
				t.Fatal(l.running, l.waiting())
			}
		})
	}
}

// An answer without a node's records says nothing to the caller, so the daemon's log has to.
func TestANodeNotConnectedIsLogged(t *testing.T) {
	var out strings.Builder
	c := &cluster{nodes: []Node{{ID: "n3", State: "active"}}}
	e := newEngine(logtest.New(), func(o *Options) {
		o.Peers = c
		o.Log = slog.New(slog.NewTextHandler(&out, nil))
	})
	rows(t, ask(e, edgeList), 0)
	if !strings.Contains(out.String(), "node=n3") || !strings.Contains(out.String(), "is not connected") {
		t.Fatalf("not logged: %q", out.String())
	}
}

// The longest query the parser takes still fits the peer request cap when JSON escapes it.
func TestLongestQueryFitsThePeerCap(t *testing.T) {
	for _, c := range []string{"<", "\x01", `"`} {
		b, err := json.Marshal(peerapi.LogsRequest{V: peerapi.LogsVersion, SQL: strings.Repeat(c, 128<<10), From: now, To: now, Now: now, Withhold: true})
		if err != nil || len(b) > peerapi.LogsRequestMax {
			t.Errorf("%q: %d bytes, %v", c, len(b), err)
		}
	}
}
