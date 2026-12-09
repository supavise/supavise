package collect

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/secrets"
)

// maxLine bounds one line of journalctl's output. A longer one is skipped.
const maxLine = 1 << 20

// journalArgs are the arguments of the follow, and without follow those of the backlog's read. All of them are constants of this program, but for
// where to start: a cursor journalctl itself printed, or a time. Nothing of Control reaches them.
//
// --all keeps long fields whole (journalctl -o json prints a field of 4096 bytes or more as null
// without it), and --no-tail makes --follow print everything from the start position.
func journalArgs(cursor string, since time.Time, follow bool) []string {
	from := "--since=@" + strconv.FormatInt(since.Unix(), 10)
	if cursor != "" {
		from = "--after-cursor=" + cursor
	}
	args := []string{"--quiet"}
	if follow {
		args = append(args, "--follow")
	}
	return append(args,
		"--no-tail", "--all", "--output=json", "--output-fields=MESSAGE,_SYSTEMD_UNIT",
		from, "_SYSTEMD_SLICE=supavise.slice",
	)
}

// rawLine is one line of journalctl's output, or the mark of one that was too long.
type rawLine struct {
	b        []byte
	oversize bool
}

// readLines sends each line of r to fn until r ends or fn returns false. A line of more than
// maxLine bytes is passed on as oversize, without its bytes. A last line without its newline is
// not a whole entry and is left out.
func readLines(r io.Reader, fn func(rawLine) bool) {
	br := bufio.NewReaderSize(r, 64<<10)
	var line []byte
	over := false
	for {
		part, err := br.ReadSlice('\n')
		if !over {
			if len(line)+len(part) > maxLine+1 {
				over, line = true, nil
			} else {
				line = append(line, part...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return
		}
		out := rawLine{oversize: over}
		if !over {
			out.b = bytes.TrimSuffix(line, []byte("\n"))
		}
		line, over = nil, false
		if !fn(out) {
			return
		}
	}
}

// entry is what the collector takes of one journal entry.
type entry struct {
	cursor string
	at     time.Time // zero when the entry has no time
	unit   string
	msg    string
}

// decodeEntry reads one object of `journalctl --output=json`.
func decodeEntry(b []byte) (entry, error) {
	var f map[string]json.RawMessage
	if err := json.Unmarshal(b, &f); err != nil {
		return entry{}, err
	}
	e := entry{cursor: field(f["__CURSOR"]), unit: field(f["_SYSTEMD_UNIT"]), msg: message(f["MESSAGE"])}
	if us, err := strconv.ParseInt(field(f["__REALTIME_TIMESTAMP"]), 10, 64); err == nil && us > 0 {
		e.at = time.UnixMicro(us).UTC()
	}
	return e, nil
}

// field returns a journal field that is a plain string, and "" for anything else.
func field(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// message reads MESSAGE, which journalctl writes as a string, as an array of byte values when it
// is not printable UTF-8, as null when there is none, or as an array of those when the entry has
// the field more than once (systemd, docs/JOURNAL_EXPORT_FORMATS.md). Invalid UTF-8 is replaced.
func message(raw json.RawMessage) string {
	var s string
	if len(raw) == 0 {
		return ""
	}
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	if b, ok := byteArray(raw); ok {
		return strings.ToValidUTF8(string(b), "\uFFFD")
	}
	var many []json.RawMessage
	if json.Unmarshal(raw, &many) != nil {
		return ""
	}
	var parts []string
	for _, m := range many {
		var s string
		if json.Unmarshal(m, &s) == nil {
			if s != "" {
				parts = append(parts, s)
			}
		} else if b, ok := byteArray(m); ok {
			parts = append(parts, strings.ToValidUTF8(string(b), "\uFFFD"))
		}
	}
	return strings.Join(parts, "\n")
}

func byteArray(raw json.RawMessage) ([]byte, bool) {
	var ns []*int
	if json.Unmarshal(raw, &ns) != nil {
		return nil, false
	}
	b := make([]byte, len(ns))
	for i, n := range ns {
		if n == nil || *n < 0 || *n > 255 {
			return nil, false
		}
		b[i] = byte(*n)
	}
	return b, true
}

// unitOf is a unit the collector takes lines from. ref is the project of a per-project unit and ""
// for a service shared by every project.
type unitOf struct {
	name   string
	stream logs.Stream
	ref    string
}

// classify matches a unit name exactly. The name is journald's (_SYSTEMD_UNIT), which a service
// cannot choose, so for a per-project unit it is the proof of the project.
func classify(unit string) (unitOf, bool) {
	switch unit {
	case config.UnitName(config.SvcStorage, ""):
		return unitOf{name: unit, stream: logs.Storage}, true
	case config.UnitName(config.SvcSupavisor, ""):
		return unitOf{name: unit, stream: logs.Supavisor}, true
	}
	name, ok := strings.CutSuffix(unit, ".service")
	if !ok {
		return unitOf{}, false
	}
	name, ref, ok := strings.Cut(name, "@")
	if !ok || !secrets.ValidRef(ref) { // not "system": the dashboard's own services are no project
		return unitOf{}, false
	}
	for svc, stream := range map[string]logs.Stream{
		config.SvcPostgres:  logs.Postgres,
		config.SvcGoTrue:    logs.Auth,
		config.SvcPostgREST: logs.PostgREST,
	} {
		if name == "supavise-"+svc {
			return unitOf{name: unit, stream: stream, ref: ref}, true
		}
	}
	return unitOf{}, false
}
