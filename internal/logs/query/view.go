package query

import (
	"regexp"
	"time"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/redact"
)

// view is what a query sees of the records: it changes each one before the evaluator does, so that
// WHERE, counts and groups run over the same text the rows show.
type view struct {
	next     logs.Visitor
	exact    *redact.Exact
	withhold bool
}

func newView(next logs.Visitor, secrets []string, withhold bool) *view {
	return &view{next: next, exact: redact.NewExact(secrets), withhold: withhold}
}

func (v *view) Visit(r *logs.Record) error {
	if v.withhold {
		withholdStatements(r)
	}
	v.exact.Record(r)
	return v.next.Visit(r)
}

func (v *view) Continue(olderThan time.Time) bool { return v.next.Continue(olderThan) }

const withheld = "[statement withheld]"

var (
	// statementText is what comes before statement text in a Postgres message: log_statement and
	// log_min_duration_statement (also its parse and bind steps), auto_explain, pg_cron and pgaudit.
	statementText = regexp.MustCompile(`(?s)\bstatement:|(?:^|\bms\s+)(?:execute(?: fetch from)?|parse|bind) [^:]*:|\bplan:|\bcron job \d+ starting:|^AUDIT:`)
	// A DETAIL can hold the statement too: the PREPARE behind an EXECUTE and the values bound to
	// a logged statement, the queries of a deadlock, or what a backend that crashed was running.
	boundDetail = regexp.MustCompile(`(?i)^(?:prepare|parameters):`)
	queryDetail = regexp.MustCompile(`Process \d+: |Failed process was running: `)
)

// withholdStatements removes statement text from a record, in place. Error messages can still
// quote values.
func withholdStatements(r *logs.Record) {
	delete(r.Attrs, "parsed.query")
	delete(r.Attrs, "parsed.internal_query")
	delete(r.Attrs, "parsed.context")
	if r.Stream != logs.Postgres {
		return
	}
	if loc := statementText.FindStringIndex(r.Message); loc != nil {
		r.Message = r.Message[:loc[1]] + " " + withheld
	}
	if d, ok := r.Attrs["parsed.detail"]; ok {
		if boundDetail.MatchString(d) {
			r.Attrs["parsed.detail"] = withheld
		} else if loc := queryDetail.FindStringIndex(d); loc != nil {
			r.Attrs["parsed.detail"] = d[:loc[1]] + withheld
		}
	}
}
