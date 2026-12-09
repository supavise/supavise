package query

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/logs"
)

func TestCollectorAvailability(t *testing.T) {
	dir := t.TempDir()
	statusPath, controlPath := filepath.Join(dir, "status.json"), filepath.Join(dir, "control.json")
	a := CollectorAvailability(statusPath, controlPath, func() time.Time { return now })
	check := func(s logs.Stream, want string) {
		t.Helper()
		if got := a.Unavailable(s); got != want && (want == "" || !strings.Contains(got, want)) {
			t.Errorf("%s: %q, want %q", s, got, want)
		}
	}
	status := func(st logs.Status) {
		t.Helper()
		if err := logs.WriteStatus(statusPath, st); err != nil {
			t.Fatal(err)
		}
	}
	control := func(c logs.Control) {
		t.Helper()
		if err := logs.WriteControl(controlPath, c); err != nil {
			t.Fatal(err)
		}
	}
	check(logs.Edge, "")
	check(logs.Postgres, "sudo supavise system converge")

	control(logs.Control{Enabled: true, PoolerJSON: true, PoolerJSONSince: now.Add(-time.Hour)})
	status(logs.Status{Updated: now.Add(-31 * time.Second), Following: true})
	check(logs.Postgres, "is not running")
	check(logs.FunctionEdge, "")
	status(logs.Status{Updated: now.Add(-29 * time.Second), Following: true})
	for _, s := range logs.Streams() {
		check(s, "")
	}
	status(logs.Status{Updated: now, Reason: "waiting for control.json"})
	check(logs.Auth, "not following the journal: waiting for control.json")
	status(logs.Status{Updated: now})
	check(logs.Auth, "not following the journal")
	check(logs.Realtime, "")

	status(logs.Status{Updated: now, Following: true})
	control(logs.Control{Enabled: true})
	check(logs.Supavisor, "does not write structured logs")
	check(logs.Storage, "")
	// JSON with no time it started: the collector parses nothing, so the stream says so.
	control(logs.Control{Enabled: true, PoolerJSON: true})
	check(logs.Supavisor, "does not write structured logs")
	control(logs.Control{})
	check(logs.Edge, PeerDisabled)
	check(logs.Postgres, PeerDisabled)
}
