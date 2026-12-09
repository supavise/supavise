package collect

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/logs"
)

// A pooler that writes text prints client-chosen names unescaped, so a name with a newline in it
// becomes a journal entry of its own that reads as JSON. Nothing of such a pooler is attributed.
func TestTextPoolerCannotForgeAnotherProject(t *testing.T) {
	f := newFixture(t)
	f.control(logs.Control{Generated: epoch.Add(time.Hour), Enabled: true, Refs: []string{refA, refB}})
	f.feed(poolerUnit,
		"17:00:00.123 project="+refA+" user=postgres app_name=x",
		poolerLine(refB, "error", ""), // the rest of that app_name
	)
	if rs := f.sink.Records(refB); len(rs) != 0 {
		t.Fatalf("a client of one project wrote into another: %+v", rs)
	}
	if f.c.units[poolerUnit] != nil || f.c.rejected != 2 {
		t.Errorf("health %+v, rejected %d", f.c.units[poolerUnit], f.c.rejected)
	}
}

// An entry is written when it is complete, which can be long after later entries of the same
// stream. That must not set the rate limit's clock back and refill the bucket again.
func TestRateLimitHoldsWhenEntriesAreWrittenLate(t *testing.T) {
	f := newFixture(t)
	n := 0
	log := func(pid int, at time.Time) {
		n++
		l := line("c"+strconv.Itoa(n), at, pgUnit(refA), "[local] 2026-12-08 17:00:00.000 UTC ["+strconv.Itoa(pid)+"] u@d LOG:  x")
		if err := f.c.handle(context.Background(), rawLine{b: []byte(l)}); err != nil {
			t.Fatal(err)
		}
	}
	const slow = 20
	for pid := range slow {
		log(100+pid, epoch)
	}
	later := epoch.Add(1500 * time.Millisecond)
	for range rateBurst + 100 {
		log(2, later)
	}
	for pid := range slow {
		log(100+pid, later) // writes the entry that began at epoch
		for range 300 {
			log(2, later)
		}
	}
	f.done()
	// The burst, the entries of the start, and what 1.5 s refill.
	if got, most := len(f.records(refA, logs.Postgres)), rateBurst+slow+300; got > most {
		t.Fatalf("%d records written, at most %d allowed", got, most)
	}
	if f.c.dropped == 0 {
		t.Error("nothing was counted as dropped")
	}
}

// Once a field is cut, nothing more is added to it: text after a gap would be read, and redacted,
// as if it followed what came before the gap.
func TestPostgresCutFieldTakesNoMore(t *testing.T) {
	f := newFixture(t)
	f.feed(pgUnit(refA),
		"[local] 2026-12-08 17:00:00.000 UTC [7] u@d LOG:  "+strings.Repeat("x ", (pgFieldMax-10)/2),
		"\t"+strings.Repeat("y", 100),
		"\tz",
	)
	p := f.c.pg.pending[pgKey{pgUnit(refA), "7"}]
	if p == nil {
		t.Fatal("no entry")
	}
	if s := p.fields[""].String(); !strings.HasSuffix(s, "…") {
		t.Errorf("text was added after the cut: %q", s[len(s)-20:])
	}
}
