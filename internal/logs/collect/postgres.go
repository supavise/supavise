package collect

import (
	"regexp"
	"strings"
	"time"

	"github.com/supavise/supavise/internal/logs"
)

// pgPrefix is a line of Postgres with the artifact's log_line_prefix, '%h %m [%p] %q%u@%d '. The
// host is [local], an address, or empty for a background process, whose line then starts with a
// space and has no user@database. The zone is any abbreviation or numeric offset: log_timezone is
// the project's to set. The first "SEVERITY:  " after the process id ends the prefix.
var pgPrefix = regexp.MustCompile(`(?s)^(?:(\[local\]|[0-9A-Za-z.:%_-]*) )?` +
	`\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)? (?:[A-Za-z]{1,10}|[+-]\d{2}(?::?\d{2}){0,2}) ` +
	`\[(\d{1,10})\] ` +
	`(?:([^\n]*?) )??` +
	`(DEBUG[1-5]?|INFO|NOTICE|WARNING|LOG|ERROR|FATAL|PANIC|DETAIL|HINT|QUERY|CONTEXT|STATEMENT|LOCATION):  (.*)$`)

// pgDetail maps the lines that add to an entry onto the attribute they become. LOCATION, which
// names a place in the server's source, is dropped.
var pgDetail = map[string]string{
	"DETAIL":    "parsed.detail",
	"HINT":      "parsed.hint",
	"QUERY":     "parsed.internal_query",
	"CONTEXT":   "parsed.context",
	"STATEMENT": "parsed.query",
	"LOCATION":  "",
}

// pgNoise are the lines of the unit that are not Postgres' and are expected: the launcher's and
// those of the archive commands.
var pgNoise = []string{"supabase-postgres:", "supavise:"}

// pgLine is one prefixed line.
type pgLine struct {
	from, pid, user, database, severity, text string
}

func parsePostgresLine(line string) (pgLine, bool) {
	m := pgPrefix.FindStringSubmatch(line)
	if m == nil {
		return pgLine{}, false
	}
	l := pgLine{from: m[1], pid: m[2], severity: m[4], text: m[5]}
	if who := m[3]; who != "" {
		if i := strings.LastIndexByte(who, '@'); i >= 0 {
			l.user, l.database = who[:i], who[i+1:]
		}
	}
	return l, true
}

const (
	// pgFieldMax bounds what is assembled of one field. It is far above what the store keeps, so
	// that the redaction reads the text before anything cuts it.
	pgFieldMax = 256 << 10
	// The entries waiting for more lines are bounded in number and in bytes.
	pgPendingMax      = 256
	pgPendingBytesMax = 8 << 20
)

type pgKey struct{ unit, pid string }

// pgEntry is a message that further lines may still add to.
type pgEntry struct {
	key pgKey
	u   unitOf
	// message is under the key "".
	fields map[string]*strings.Builder
	// cut names the fields that reached their bound.
	cut  map[string]bool
	size int
	// admitted is what the rate limit said when the entry began.
	admitted bool
	line     pgLine
	at       time.Time
	cursor   string
	// before is the place in the journal from which a new follow would read the whole entry.
	before  position
	touched time.Time
}

// pgTail is where a TAB line of a unit continues: the last line of the unit that was kept.
type pgTail struct {
	e     *pgEntry
	field string
}

// pgState assembles the entries of every Postgres unit.
type pgState struct {
	pending map[pgKey]*pgEntry
	order   []*pgEntry // oldest first
	tails   map[string]pgTail
	bytes   int
}

func newPGState() pgState {
	return pgState{pending: map[pgKey]*pgEntry{}, tails: map[string]pgTail{}}
}

func (s *pgState) add(e *pgEntry, field, text string, newline bool) {
	b := e.fields[field]
	if b == nil {
		b, newline = &strings.Builder{}, false
		e.fields[field] = b
	}
	if newline {
		text = "\n" + text
	}
	// A field that was cut takes nothing more: what came after the gap would be read, and
	// redacted, as if it followed what is before it.
	if e.cut[field] {
		return
	}
	if room := pgFieldMax - b.Len(); len(text) > room {
		text = logs.Cut(text, room)
		e.cut[field] = true
	}
	b.WriteString(text)
	e.size += len(text)
	s.bytes += len(text)
}

func (s *pgState) remove(e *pgEntry) {
	if s.pending[e.key] == e {
		delete(s.pending, e.key)
	}
	for i, o := range s.order {
		if o == e {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	if t, ok := s.tails[e.key.unit]; ok && t.e == e {
		delete(s.tails, e.key.unit)
	}
	s.bytes -= e.size
}

// postgres takes one message of a Postgres unit.
func (c *Collector) postgres(u unitOf, e entry) verdict {
	s := &c.pg
	if text, ok := strings.CutPrefix(e.msg, "\t"); ok {
		t, ok := s.tails[u.name]
		if !ok {
			return ignored
		}
		s.add(t.e, t.field, text, true)
		t.e.touched = c.o.Now()
		c.pgBound()
		return accepted
	}
	l, ok := parsePostgresLine(e.msg)
	if !ok {
		delete(s.tails, u.name) // what follows with a TAB is not known to continue anything kept
		for _, p := range pgNoise {
			if strings.HasPrefix(e.msg, p) {
				return ignored
			}
		}
		return unrecognized
	}
	key := pgKey{u.name, l.pid}
	if field, more := pgDetail[l.severity]; more {
		p := s.pending[key]
		if p == nil || field == "" {
			delete(s.tails, u.name)
			return ignored
		}
		s.add(p, field, l.text, true)
		s.tails[u.name] = pgTail{p, field}
		p.touched = c.o.Now()
		c.pgBound()
		return accepted
	}
	if old := s.pending[key]; old != nil {
		c.pgEmit(old)
	}
	// The token is taken now, in the order of the journal, which is the order of the records'
	// times. Entries are written when they are complete, which is another order.
	p := &pgEntry{
		key: key, u: u, fields: map[string]*strings.Builder{}, cut: map[string]bool{}, line: l,
		at: e.at, cursor: e.cursor, before: c.last, touched: c.o.Now(),
		admitted: c.allow(series{u.ref, u.stream}, e.at),
	}
	if !p.admitted {
		c.dropped++
	}
	s.add(p, "", l.text, false)
	s.pending[key] = p
	s.order = append(s.order, p)
	s.tails[u.name] = pgTail{p, ""}
	c.pgBound()
	return accepted
}

// pgBound writes out the oldest entries while there are too many or they are too large.
func (c *Collector) pgBound() {
	for len(c.pg.order) > 0 && (len(c.pg.order) > pgPendingMax || c.pg.bytes > pgPendingBytesMax) {
		c.pgEmit(c.pg.order[0])
	}
}

// pgEmit writes an entry as one record. A panic loses this entry only.
func (c *Collector) pgEmit(p *pgEntry) {
	c.pg.remove(p)
	if !p.admitted {
		return // counted when it began
	}
	defer c.recovered("writing a Postgres entry")
	sev := p.line.severity
	if strings.HasPrefix(sev, "DEBUG") {
		sev = logs.Debug
	}
	attrs := map[string]string{"parsed.error_severity": sev}
	set(attrs, "parsed.user_name", p.line.user)
	set(attrs, "parsed.database_name", p.line.database)
	set(attrs, "parsed.process_id", p.line.pid)
	set(attrs, "parsed.connection_from", p.line.from)
	msg := ""
	for k, b := range p.fields {
		if k == "" {
			msg = b.String()
		} else {
			set(attrs, k, b.String())
		}
	}
	set(attrs, "identifier", c.identifier(p.u.ref))
	c.store(p.u.ref, p.u.stream, p.at, p.cursor, parsed{severity: sev, message: msg, attrs: attrs})
}

// pgExpire writes out the entries nothing was added to for a while.
func (c *Collector) pgExpire(now time.Time) {
	for _, p := range append([]*pgEntry(nil), c.pg.order...) {
		if now.Sub(p.touched) >= c.t.pending {
			c.pgEmit(p)
		}
	}
}
