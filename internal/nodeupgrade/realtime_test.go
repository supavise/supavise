package nodeupgrade

import (
	"strings"
	"testing"
)

func TestRealtimeBeforeFiltersHash(t *testing.T) {
	for tag, want := range map[string]bool{
		"realtime-v2.143.3-r0": true,
		"realtime-v2.148.4-r0": true,
		"realtime-v2.148.5-r0": false, // the first release with the migration and the new upsert
		"realtime-v2.148.6-r0": false,
		"realtime-v2.149.0-r0": false,
		"realtime-v2.181.0-r0": false,
		"realtime-v2.9.0-r0":   true, // numeric, not lexical
		"realtime-v3.0.0-r0":   false,
		"":                     false,
		"garbage":              false,
	} {
		if got := RealtimeBeforeFiltersHash(tag); got != want {
			t.Errorf("RealtimeBeforeFiltersHash(%q) = %v, want %v", tag, got, want)
		}
	}
}

func TestRealtimeNotes(t *testing.T) {
	old, mid, newer := "realtime-v2.143.3-r0", "realtime-v2.150.0-r0", "realtime-v2.181.0-r0"
	if n := RealtimeRollbackNote(newer, old); !strings.Contains(n, "Postgres Changes") || !strings.Contains(n, "CREATE UNIQUE INDEX") {
		t.Errorf("a rollback across the swap says nothing useful: %q", n)
	}
	for _, c := range [][2]string{{newer, mid}, {old, newer}, {old, old}} {
		if n := RealtimeRollbackNote(c[0], c[1]); n != "" {
			t.Errorf("rollback %s -> %s: unexpected note %q", c[0], c[1], n)
		}
	}
	if n := RealtimeUpgradeNote(old, newer); !strings.Contains(n, "only go forward") {
		t.Errorf("an upgrade across the swap says nothing: %q", n)
	}
	for _, c := range [][2]string{{mid, newer}, {newer, old}, {"", newer}} {
		if n := RealtimeUpgradeNote(c[0], c[1]); n != "" {
			t.Errorf("upgrade %s -> %s: unexpected note %q", c[0], c[1], n)
		}
	}
}
