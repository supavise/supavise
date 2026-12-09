package query

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/logtest"
	"github.com/supavise/supavise/internal/mesh"
	"github.com/supavise/supavise/internal/mesh/peerapi"
)

const (
	ref   = "abcdefghijklmnopqrst"
	other = "tsrqponmlkjihgfedcba"
	hint  = "On the server, `supavise logs abcdefghijklmnopqrst` reads the service logs."
)

var now = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

// put appends a record ago before now.
func put(s *logtest.Store, stream logs.Stream, ago time.Duration, msg string, attrs ...string) string {
	at := now.Add(-ago)
	r := logs.Record{Time: at.UnixMicro(), ID: logs.NewID(at, uint64(len(s.Records(ref))+1)), Stream: stream, Severity: logs.Info, Message: msg, Attrs: map[string]string{}}
	for i := 0; i+1 < len(attrs); i += 2 {
		r.Attrs[attrs[i]] = attrs[i+1]
	}
	s.Append(ref, r)
	return r.ID
}

type avail map[logs.Stream]string

func (a avail) Unavailable(s logs.Stream) string { return a[s] }

func noSecrets(context.Context, string) ([]string, error) { return nil, nil }

func newEngine(source logs.Source, change ...func(*Options)) *Engine {
	o := Options{
		Source: source, Self: "n1", Secrets: noSecrets, Retention: 7 * 24 * time.Hour, Running: 4,
		Now: func() time.Time { return now }, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	for _, c := range change {
		c(&o)
	}
	return New(o)
}

// cluster is the other nodes, each answered by a function.
type cluster struct {
	nodes []Node
	err   error
	by    map[string]func(ctx context.Context, ref string, in peerapi.LogsRequest) (*peerapi.LogsResult, error)
}

func (c *cluster) Nodes(context.Context) ([]Node, error) { return c.nodes, c.err }

func (c *cluster) Query(ctx context.Context, node, ref string, in peerapi.LogsRequest) (*peerapi.LogsResult, error) {
	f := c.by[node]
	if f == nil {
		return nil, errors.New("no route")
	}
	return f(ctx, ref, in)
}

// add adds a connected node answered by f.
func (c *cluster) add(id string, f func(ctx context.Context, ref string, in peerapi.LogsRequest) (*peerapi.LogsResult, error)) *cluster {
	if c.by == nil {
		c.by = map[string]func(context.Context, string, peerapi.LogsRequest) (*peerapi.LogsResult, error){}
	}
	c.nodes = append(c.nodes, Node{ID: id, Name: "name-" + id, State: "active", Connected: true})
	c.by[id] = f
	return c
}

// served is a node answered by an engine of its own, over the wire form.
func served(e *Engine) func(context.Context, string, peerapi.LogsRequest) (*peerapi.LogsResult, error) {
	return func(ctx context.Context, ref string, in peerapi.LogsRequest) (*peerapi.LogsResult, error) {
		res, err := e.ServePeer(ctx, ref, in)
		if err != nil {
			return nil, &mesh.RemoteError{Node: "peer", Status: http.StatusInternalServerError, Message: err.Error()}
		}
		b, err := json.Marshal(res)
		if err != nil {
			return nil, err
		}
		out := &peerapi.LogsResult{}
		return out, json.Unmarshal(b, out)
	}
}

func fixed(res peerapi.LogsResult, err error) func(context.Context, string, peerapi.LogsRequest) (*peerapi.LogsResult, error) {
	return func(context.Context, string, peerapi.LogsRequest) (*peerapi.LogsResult, error) { return &res, err }
}

func ask(e *Engine, sql string, change ...func(*logs.QueryRequest)) logs.QueryResult {
	q := logs.QueryRequest{Ref: ref, Home: "n1", User: "u1", SQL: sql, Hint: hint}
	for _, c := range change {
		c(&q)
	}
	return e.Query(context.Background(), q)
}

func homedOn(node string) func(*logs.QueryRequest) {
	return func(q *logs.QueryRequest) { q.Home = node }
}

func rows(t *testing.T, res logs.QueryResult, n int) []map[string]any {
	t.Helper()
	if res.Error != "" || len(res.Rows) != n {
		t.Fatalf("want %d rows, got %d %v, error %q", n, len(res.Rows), res.Rows, res.Error)
	}
	return res.Rows
}

func refused(t *testing.T, res logs.QueryResult, parts ...string) {
	t.Helper()
	if res.Rows == nil || len(res.Rows) != 0 || res.Error == "" {
		t.Fatalf("not refused: %+v", res)
	}
	for _, p := range append(parts, hint) {
		if !strings.Contains(res.Error, p) {
			t.Fatalf("error %q lacks %q", res.Error, p)
		}
	}
}

const (
	pgList    = "select id, timestamp, event_message from logs where source = 'postgres_logs' order by timestamp desc"
	pgCount   = "select count() as n from logs where source = 'postgres_logs'"
	edgeList  = "select id, event_message from logs where source = 'edge_logs'"
	mixedList = "select id, source from logs where source in ('edge_logs', 'postgres_logs') order by timestamp desc"
)

func count(t *testing.T, res logs.QueryResult) int64 {
	t.Helper()
	n, ok := rows(t, res, 1)[0]["n"].(int64)
	if !ok {
		t.Fatal(res.Rows)
	}
	return n
}

func TestRefusals(t *testing.T) {
	s := logtest.New()
	put(s, logs.Edge, time.Minute, "GET /")
	e := newEngine(s)
	refused(t, ask(e, "select id from logs", func(q *logs.QueryRequest) { q.Ref = "system" }), "not a project ref")
	refused(t, ask(e, "delete from logs"), "position", "Supported:")
	for _, source := range []string{"function_logs", "auth_audit_logs", "pgbouncer_logs"} {
		refused(t, ask(e, "select id from logs where source = '"+source+"'"), "does not collect "+source)
	}
	refused(t, ask(e, "select id from logs where source in ('function_logs','etl_replication_logs')"), "function_logs, etl_replication_logs")
	// Beside a collected stream, or in a query that may match anything, an uncollected name is no error.
	rows(t, ask(e, "select id from logs where source in ('function_logs','edge_logs')"), 1)
	rows(t, ask(e, "select id from logs where source = 'function_logs' union all select id from logs where 1"), 1)
	// Sources that contradict each other match nothing, and read nothing.
	rows(t, ask(e, "select id from logs where source = 'edge_logs' and source = 'auth_logs'"), 0)
	// Another project sees none of it.
	rows(t, ask(e, edgeList, func(q *logs.QueryRequest) { q.Ref = other }), 0)
}

func TestOpenFromIsRetention(t *testing.T) {
	s := logtest.New()
	put(s, logs.Edge, time.Hour, "new")
	put(s, logs.Edge, 8*24*time.Hour, "old")
	e := newEngine(s)
	rows(t, ask(e, edgeList), 1)
	rows(t, ask(e, edgeList, func(q *logs.QueryRequest) { q.From = now.Add(-30 * 24 * time.Hour) }), 2)
}

func TestListStreams(t *testing.T) {
	s, far := logtest.New(), logtest.New()
	put(s, logs.Edge, time.Minute, "a")
	put(s, logs.Edge, time.Minute, "b")
	put(far, logs.Postgres, time.Minute, "c")
	c := (&cluster{}).add("n2", served(newEngine(far)))
	e := newEngine(s, func(o *Options) {
		o.Peers = c
		o.Secrets = func(context.Context, string) ([]string, error) {
			return nil, errors.New("names need no secrets")
		}
	})
	got := rows(t, ask(e, "select distinct source from logs"), 2)
	if got[0]["source"] != "edge_logs" || got[1]["source"] != "postgres_logs" {
		t.Fatal(got)
	}
}

// What a node collects decides whether an answer without rows is an answer.
func TestUnavailableHere(t *testing.T) {
	s := logtest.New()
	put(s, logs.Edge, time.Minute, "GET /")
	put(s, logs.Auth, time.Minute, "old line")
	e := newEngine(s, func(o *Options) {
		o.Avail = avail{logs.Auth: "the collector is not running", logs.Postgres: "the collector is not running"}
	})
	// Every asked stream is unavailable: an error, even though old rows exist.
	refused(t, ask(e, "select id from logs where source = 'auth_logs'"), "auth_logs cannot be shown: the collector is not running.")
	// One is available and has rows: no error.
	rows(t, ask(e, "select id from logs where source in ('auth_logs','edge_logs')"), 2)
	// Nothing matched and one asked stream is unavailable.
	refused(t, ask(e, "select id from logs where source in ('postgres_logs','edge_logs') and event_message = 'x'"), "postgres_logs cannot be shown")
	refused(t, ask(e, "select count() as n from logs where source in ('postgres_logs','edge_logs') and event_message = 'x'"), "postgres_logs cannot be shown")
	refused(t, ask(e, "select id from logs where event_message = 'x'"), "postgres_logs, auth_logs cannot be shown")
	rows(t, ask(e, "select id from logs where source = 'edge_logs' and event_message = 'x'"), 0)
}

func TestLookupByIDNeverErrors(t *testing.T) {
	s := logtest.New()
	id := put(s, logs.Postgres, time.Minute, "row")
	c := &cluster{nodes: []Node{{ID: "n2", State: "active"}}}
	e := newEngine(s, func(o *Options) {
		o.Peers = c
		o.Avail = avail{logs.Postgres: "no collector"}
	})
	sql := "select id, event_message from logs where id = '" + id + "' and source = 'postgres_logs'"
	rows(t, ask(e, sql), 1)
	rows(t, ask(e, sql, homedOn("n2")), 1)
}

func TestDeadThirdNodeAndQuietProject(t *testing.T) {
	c := (&cluster{}).add("n2", served(newEngine(logtest.New())))
	c.nodes = append(c.nodes, Node{ID: "n3", State: "active"}, Node{ID: "n4", State: "fenced"}, Node{ID: "n5", State: "joining", Connected: true}, Node{ID: "n6", State: "left", Connected: true})
	e := newEngine(logtest.New(), func(o *Options) { o.Peers = c })
	rows(t, ask(e, pgList), 0)
	rows(t, ask(e, edgeList), 0)
	if n := count(t, ask(e, pgCount)); n != 0 {
		t.Fatal(n)
	}
	// Homed on the other node, which answers.
	rows(t, ask(e, pgList, homedOn("n2")), 0)
}

func TestHomeDown(t *testing.T) {
	s := logtest.New()
	put(s, logs.Edge, time.Minute, "GET /")
	slow := func(ctx context.Context, _ string, _ peerapi.LogsRequest) (*peerapi.LogsResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	deaf := make(chan struct{})
	t.Cleanup(func() { close(deaf) })
	for name, tc := range map[string]struct {
		peer func(context.Context, string, peerapi.LogsRequest) (*peerapi.LogsResult, error)
		node Node
		want string
	}{
		"not connected": {node: Node{State: "active"}, want: "is not connected"},
		"fenced":        {node: Node{State: "fenced"}, want: "could not be asked"},
		"left":          {node: Node{State: "left"}, want: "could not be asked"},
		"old release":   {peer: fixed(peerapi.LogsResult{}, &mesh.RemoteError{Status: 404, Message: "404 page not found"}), want: "release without logs"},
		"refuses":       {peer: fixed(peerapi.LogsResult{}, &mesh.RemoteError{Status: 500, Message: "boom"}), want: "did not answer"},
		"empty answer":  {peer: fixed(peerapi.LogsResult{}, nil), want: "did not answer"},
		"busy":          {peer: fixed(refusal(peerBusy), nil), want: "is busy"},
		"slow":          {peer: slow, want: "did not answer in time"},
		"ignores the deadline": {peer: func(context.Context, string, peerapi.LogsRequest) (*peerapi.LogsResult, error) {
			<-deaf
			return nil, nil
		}, want: "did not answer in time"},
		"panics":      {peer: func(context.Context, string, peerapi.LogsRequest) (*peerapi.LogsResult, error) { panic("peer") }, want: "did not answer"},
		"bad partial": {peer: fixed(peerapi.LogsResult{Partial: json.RawMessage(`{"b":[],"m":9}`)}, nil), want: "result of this query"},
		"not JSON":    {peer: fixed(peerapi.LogsResult{Partial: json.RawMessage(`[`)}, nil), want: "result of this query"},
	} {
		t.Run(name, func(t *testing.T) {
			c := &cluster{}
			if tc.peer != nil {
				c.add("n2", tc.peer)
			} else {
				n := tc.node
				n.ID, n.Name = "n2", "name-n2"
				c.nodes = []Node{n}
			}
			e := newEngine(s, func(o *Options) { o.Peers = c })
			e.peerTimeout = 50 * time.Millisecond
			// Only the home's streams are asked: nothing to show without it.
			refused(t, ask(e, pgList, homedOn("n2")), "node name-n2", tc.want, "postgres_logs cannot be shown")
			refused(t, ask(e, pgCount, homedOn("n2")), "node name-n2")
			// A gateway stream beside it that matched: rows, no error.
			rows(t, ask(e, mixedList, homedOn("n2")), 1)
			// The same query without a match is an error.
			refused(t, ask(e, "select id from logs where source in ('edge_logs','postgres_logs') and event_message = 'x'", homedOn("n2")), "node name-n2")
			// What does not live on the home is not touched, nor is a project homed here.
			rows(t, ask(e, edgeList, homedOn("n2")), 1)
			rows(t, ask(e, pgList), 0)
		})
	}
	// The home's streams matched only here, but only they were asked: still an error.
	put(s, logs.Postgres, time.Minute, "a replica's line")
	e := newEngine(s, func(o *Options) { o.Peers = &cluster{nodes: []Node{{ID: "n2", State: "active"}}} })
	refused(t, ask(e, pgList, homedOn("n2")), "node n2")
	rows(t, ask(e, "select id from logs where source in ('edge_logs','postgres_logs')", homedOn("n2")), 2)
	// A list of nodes that cannot be read leaves the home unasked.
	e = newEngine(s, func(o *Options) { o.Peers = &cluster{err: errors.New("registry")} })
	refused(t, ask(e, pgList, homedOn("n2")), "node n2")
	rows(t, ask(e, edgeList, homedOn("n2")), 1)
}

func TestHomeUnavailableOrDisabled(t *testing.T) {
	s, far := logtest.New(), logtest.New()
	put(s, logs.Edge, time.Minute, "GET /")
	home := newEngine(far, func(o *Options) { o.Avail = avail{logs.Postgres: "the log collector on this server is not running"} })
	c := (&cluster{}).add("n2", served(home))
	// This node's own collector is not what counts for the home's streams.
	e := newEngine(s, func(o *Options) {
		o.Peers = c
		o.Avail = avail{logs.Auth: "broken here", logs.Storage: "no storage here"}
	})
	refused(t, ask(e, pgList, homedOn("n2")), "not running (node name-n2).")
	rows(t, ask(e, "select id from logs where source = 'auth_logs'", homedOn("n2")), 0)
	rows(t, ask(e, mixedList, homedOn("n2")), 1)
	// Storage is the leader's.
	refused(t, ask(e, "select id from logs where source = 'storage_logs'", homedOn("n2")), "no storage here.")

	c.by["n2"] = fixed(DisabledResult(), nil)
	refused(t, ask(e, pgList, homedOn("n2")), PeerDisabled)
	rows(t, ask(e, edgeList, homedOn("n2")), 1)
	rows(t, ask(e, pgList), 0)
}

func TestMergeAcrossNodes(t *testing.T) {
	s, a, b := logtest.New(), logtest.New(), logtest.New()
	for i := range 3 {
		put(s, logs.Edge, time.Duration(3*i+1)*time.Minute, "leader")
		put(a, logs.Edge, time.Duration(3*i+2)*time.Minute, "a", "response.status_code", "500")
		put(b, logs.Edge, time.Duration(3*i+3)*time.Minute, "b")
	}
	c := (&cluster{}).add("n2", served(newEngine(a))).add("n3", served(newEngine(b)))
	e := newEngine(s, func(o *Options) { o.Peers = c })
	got := rows(t, ask(e, "select event_message from logs where source = 'edge_logs' order by timestamp desc limit 4"), 4)
	var order []string
	for _, r := range got {
		order = append(order, r["event_message"].(string))
	}
	if !slices.Equal(order, []string{"leader", "a", "b", "leader"}) {
		t.Fatal(order)
	}
	if n := count(t, ask(e, "select count() as n from logs where source = 'edge_logs'")); n != 9 {
		t.Fatal(n)
	}
	got = rows(t, ask(e, "select event_message as m, count() as n from logs group by m order by m"), 3)
	if got[0]["n"] != int64(3) || got[0]["m"] != "a" {
		t.Fatal(got)
	}
	// A request whose bounds the leader sets reaches the peers.
	if n := count(t, ask(e, "select count() as n from logs", func(q *logs.QueryRequest) { q.From, q.To = now.Add(-3*time.Minute), now })); n != 3 {
		t.Fatal(n)
	}
}

func TestPeerRequest(t *testing.T) {
	var got peerapi.LogsRequest
	var limited bool
	c := (&cluster{}).add("n2", func(ctx context.Context, _ string, in peerapi.LogsRequest) (*peerapi.LogsResult, error) {
		got = in
		_, limited = ctx.Deadline()
		return nil, errors.New("seen enough")
	})
	e := newEngine(logtest.New(), func(o *Options) { o.Peers = c })
	rows(t, ask(e, edgeList, func(q *logs.QueryRequest) { q.Withhold = true }), 0)
	want := peerapi.LogsRequest{V: peerapi.LogsVersion, SQL: edgeList, Now: now, Withhold: true}
	if got != want || !limited {
		t.Fatalf("%+v %v", got, limited)
	}
}

func TestTruncation(t *testing.T) {
	s := logtest.New()
	for i := range 5 {
		put(s, logs.Edge, time.Duration(i)*time.Hour+time.Minute, "row")
	}
	e := newEngine(s)
	e.maxRecords = 3
	// Rows at or after the horizon only.
	rows(t, ask(e, edgeList), 3)
	refused(t, ask(e, "select count() as n from logs where source = 'edge_logs'"), "too much to scan")
	refused(t, ask(e, "select id from logs order by timestamp asc"), "too much to scan")
	refused(t, ask(e, "select id from logs where event_message = 'x'"), "too much to scan")
	// A full page is found before the bound.
	rows(t, ask(e, "select id from logs order by timestamp desc limit 2"), 2)

	// A peer cut short drops what this node has from before its horizon.
	far := logtest.New()
	for i := range 4 {
		put(far, logs.Edge, time.Duration(i)*time.Hour+2*time.Minute, "far")
	}
	remote := newEngine(far)
	remote.maxRecords = 2
	c := (&cluster{}).add("n2", served(remote))
	e = newEngine(s, func(o *Options) { o.Peers = c })
	got := rows(t, ask(e, "select event_message from logs order by timestamp desc"), 4)
	if got[3]["event_message"] != "far" {
		t.Fatal(got)
	}
	refused(t, ask(e, "select count() as n from logs"), "too much to scan")

	// A peer that cannot give its part whole fails a count, and rows with it.
	c.by["n2"] = fixed(peerapi.LogsResult{Truncated: true, Horizon: now}, nil)
	refused(t, ask(e, "select count() as n from logs"), "too much to scan")
	refused(t, ask(e, edgeList), "too much to scan")
}

func TestPeerPartTooLarge(t *testing.T) {
	far := logtest.New()
	// More groups than a partial may carry in its bytes.
	for i := range 700 {
		put(far, logs.Edge, time.Minute, strings.Repeat("x", 15<<10)+string(rune('a'+i%26))+strings.Repeat("y", i/26))
	}
	res, err := newEngine(far).ServePeer(context.Background(), ref, peerapi.LogsRequest{V: peerapi.LogsVersion, Now: now, SQL: "select event_message, count() from logs group by event_message"})
	if err != nil || !res.Truncated || !res.Horizon.Equal(now) || res.Partial != nil {
		t.Fatal(err, res.Truncated, len(res.Partial))
	}
	// A list in another order cannot be cut, so it is refused the same way.
	res, err = newEngine(far).ServePeer(context.Background(), ref, peerapi.LogsRequest{V: peerapi.LogsVersion, Now: now, SQL: "select event_message from logs order by event_message limit 1000"})
	if err != nil || !res.Truncated || res.Partial != nil {
		t.Fatal(err, res.Truncated, len(res.Partial))
	}
	// Newest first, the oldest milliseconds go instead.
	res, err = newEngine(far).ServePeer(context.Background(), ref, peerapi.LogsRequest{V: peerapi.LogsVersion, Now: now, SQL: "select event_message from logs limit 100"})
	if err != nil || res.Truncated || len(res.Partial) == 0 || len(res.Partial) > maxPartialBytes {
		t.Fatal(err, res.Truncated, len(res.Partial))
	}
}

func TestServePeerRefuses(t *testing.T) {
	e := newEngine(logtest.New())
	ok := peerapi.LogsRequest{V: peerapi.LogsVersion, SQL: edgeList, Now: now}
	for name, tc := range map[string]struct {
		ref string
		in  peerapi.LogsRequest
	}{
		"version": {ref, peerapi.LogsRequest{V: 2, SQL: edgeList}},
		"ref":     {"../x", ok},
		"sql":     {ref, peerapi.LogsRequest{V: peerapi.LogsVersion, SQL: "select * from logs"}},
	} {
		if _, err := e.ServePeer(context.Background(), tc.ref, tc.in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	e = newEngine(logtest.New(), func(o *Options) {
		o.Secrets = func(context.Context, string) ([]string, error) { return nil, errors.New("no key") }
	})
	if res, err := e.ServePeer(context.Background(), ref, ok); err == nil || res.Partial != nil {
		t.Fatal("secrets unknown, and still answered", res, err)
	}
}

const jwtSecret = "super-secret-jwt-signing-value-0123456789"

func TestSecretsAreNotSearchable(t *testing.T) {
	s := logtest.New()
	put(s, logs.Postgres, time.Minute, "bad value "+jwtSecret, "parsed.detail", "got "+jwtSecret)
	put(s, logs.Edge, time.Minute, "", "request.method", "GET", "request.path", "/rest/v1/t", "request.search", "?q="+jwtSecret, "request.host", "h")
	loader := func(_ context.Context, r string) ([]string, error) {
		if r != ref {
			return nil, errors.New("wrong project")
		}
		return []string{jwtSecret}, nil
	}
	e := newEngine(s, func(o *Options) { o.Secrets = loader })
	for _, sql := range []string{
		"select count() as n from logs where event_message like '%" + jwtSecret + "%'",
		"select count() as n from logs where match(event_message, 'signing-value')",
		"select count() as n from logs where log_attributes['parsed.detail'] like '%signing%'",
		"select count() as n from logs where log_attributes['request.url'] like '%signing%'",
	} {
		if n := count(t, ask(e, sql)); n != 0 {
			t.Errorf("%s: %d", sql, n)
		}
	}
	got := rows(t, ask(e, "select event_message, log_attributes from logs"), 2)
	if b, _ := json.Marshal(got); strings.Contains(string(b), "signing") || !strings.Contains(string(b), "REDACTED") {
		t.Fatal(string(b))
	}
	// The same on a peer.
	c := (&cluster{}).add("n2", served(e))
	lead := newEngine(logtest.New(), func(o *Options) { o.Peers = c })
	got = rows(t, ask(lead, "select event_message, log_attributes from logs"), 2)
	if b, _ := json.Marshal(got); strings.Contains(string(b), "signing") {
		t.Fatal(string(b))
	}
}

func TestSecretsFailClosed(t *testing.T) {
	s := logtest.New()
	put(s, logs.Edge, time.Minute, "GET /")
	for name, loader := range map[string]func(context.Context, string) ([]string, error){
		"error": func(context.Context, string) ([]string, error) { return []string{"partly"}, errors.New("no key") },
		"none":  nil,
	} {
		e := newEngine(s, func(o *Options) { o.Secrets = loader })
		t.Run(name, func(t *testing.T) { refused(t, ask(e, edgeList), "secrets could not be loaded") })
	}
}

func TestStatementsAreWithheld(t *testing.T) {
	s := logtest.New()
	secretive := []string{
		"statement: select 'hunter2'",
		"duration: 3.2 ms  statement: select 'hunter2'",
		"duration: 3.2 ms  execute <unnamed>: select 'hunter2'",
		"duration: 3.2 ms  parse s:1: select 'hunter2'",
		"duration: 3.2 ms  bind S_1/C_2: select 'hunter2'",
		"execute fetch from s1/p1: select 'hunter2'",
		"duration: 3.2 ms  plan:\n\tQuery Text: select 'hunter2'",
		"cron job 12 starting: select 'hunter2'",
		"AUDIT: SESSION,1,1,READ,SELECT,,,select 'hunter2',<not logged>",
	}
	for _, m := range secretive {
		put(s, logs.Postgres, time.Minute, m)
	}
	put(s, logs.Postgres, time.Minute, "syntax error", "parsed.query", "select hunter2", "parsed.internal_query", "hunter2", "parsed.context", "SQL statement hunter2")
	put(s, logs.Postgres, time.Minute, "deadlock detected", "parsed.detail", "Process 1 waits for ShareLock; blocked by process 2.\nProcess 1: update hunter2\nProcess 2: update hunter2")
	put(s, logs.Postgres, time.Minute, "x", "parsed.detail", "prepare: prepare p as select 'hunter2'")
	put(s, logs.Postgres, time.Minute, "y", "parsed.detail", "parameters: $1 = 'hunter2'")
	put(s, logs.Auth, time.Minute, "statement: kept outside postgres")
	e := newEngine(s)
	hidden := func(q *logs.QueryRequest) { q.Withhold = true }
	probe := "select count() as n from logs where event_message ilike '%hunter2%' or log_attributes['parsed.query'] like '%hunter2%'" +
		" or log_attributes['parsed.internal_query'] like '%hunter2%' or log_attributes['parsed.context'] like '%hunter2%'" +
		" or log_attributes['parsed.detail'] like '%hunter2%'"
	if n := count(t, ask(e, probe, hidden)); n != 0 {
		t.Fatal("searchable", n, ask(e, "select event_message, log_attributes from logs", hidden).Rows)
	}
	if n := count(t, ask(e, probe)); n != int64(len(secretive))+4 {
		t.Fatal(n)
	}
	got := rows(t, ask(e, "select event_message, log_attributes from logs order by event_message", hidden), len(secretive)+5)
	b, _ := json.Marshal(got)
	for _, keep := range []string{"syntax error", "deadlock detected", "blocked by process 2", "kept outside postgres", "duration: 3.2 ms  statement: [statement withheld]", "cron job 12 starting: [statement withheld]"} {
		if !strings.Contains(string(b), keep) {
			t.Errorf("lost %q in %s", keep, b)
		}
	}
	// The same on a peer.
	c := (&cluster{}).add("n2", served(e))
	lead := newEngine(logtest.New(), func(o *Options) { o.Peers = c })
	if n := count(t, ask(lead, probe, hidden)); n != 0 {
		t.Fatal("searchable on a peer", n)
	}
}

func TestFunctionStats(t *testing.T) {
	const id = "11111111-2222-3333-4444-555555555555"
	s, far := logtest.New(), logtest.New()
	row := func(s *logtest.Store, ago time.Duration, status, ms, fn string) {
		put(s, logs.FunctionEdge, ago, "x", "function_id", fn, "response.status_code", status, "execution_time_ms", ms)
	}
	row(s, 5*time.Minute+time.Second, "200", "10", id)
	row(s, 5*time.Minute+time.Second, "302", "20", id)
	row(s, 5*time.Minute+time.Second, "404", "30", id)
	row(far, 5*time.Minute+time.Second, "503", "100", id)
	row(s, time.Minute+time.Second, "201", "1", id)
	row(s, time.Minute+time.Second, "500", "1", "99999999-2222-3333-4444-555555555555")
	row(s, 2*time.Hour, "200", "1", id)
	c := (&cluster{}).add("n2", served(newEngine(far)))
	e := newEngine(s, func(o *Options) { o.Peers = c })
	q := logs.QueryRequest{Ref: ref, Home: "n1", Hint: hint, SQL: "ignored"}
	got := rows(t, e.FunctionStats(context.Background(), q, id, "1hr"), 2)
	want := map[string]any{
		"timestamp": "2026-12-08T11:54:00.000000Z", "requests_count": int64(4), "success_count": int64(1),
		"redirect_count": int64(1), "client_err_count": int64(1), "server_err_count": int64(1),
		"avg_execution_time": float64(40), "max_execution_time": int64(100),
	}
	for k, v := range want {
		if got[0][k] != v {
			t.Errorf("%s: %#v, want %#v", k, got[0][k], v)
		}
	}
	if len(got[0]) != len(want) || got[1]["timestamp"] != "2026-12-08T11:58:00.000000Z" {
		t.Error(got)
	}
	// By hour over a day.
	got = rows(t, e.FunctionStats(context.Background(), q, id, "1day"), 2)
	if got[0]["timestamp"] != "2026-12-08T10:00:00.000000Z" || got[1]["requests_count"] != int64(5) {
		t.Error(got)
	}
	for _, interval := range []string{"15min", "3hr"} {
		if res := e.FunctionStats(context.Background(), q, id, interval); res.Error != "" {
			t.Error(interval, res.Error)
		}
	}
	refused(t, e.FunctionStats(context.Background(), q, id+"' or 1 or '", "1hr"), "UUID")
	refused(t, e.FunctionStats(context.Background(), q, id, "1week"), "interval")
}

func TestScanAndDeadlineErrors(t *testing.T) {
	e := newEngine(failing{errors.New("disk: /var/lib/supavise/x")})
	res := ask(e, edgeList)
	refused(t, res, "could not be read")
	if strings.Contains(res.Error, "/var/lib") {
		t.Fatal(res.Error)
	}
	refused(t, ask(e, "select distinct source from logs"), "could not be read")
	refused(t, ask(newEngine(failing{context.DeadlineExceeded}), edgeList), "took too long")
	s := logtest.New()
	put(s, logs.Edge, time.Minute, "x")
	e = newEngine(s)
	// A deadline that has passed when the context is made: a short one is a race with its timer.
	e.timeout = -time.Second
	refused(t, ask(e, edgeList), "took too long")
	refused(t, ask(newEngine(panicking{}), edgeList), "query failed")
	many := logtest.New()
	for i := range 20001 {
		// Not put: it copies every record to number the next, which is quadratic over this many.
		at := now.Add(-time.Minute)
		many.Append(ref, logs.Record{Time: at.UnixMicro(), ID: logs.NewID(at, uint64(i+1)), Stream: logs.Edge,
			Severity: logs.Info, Message: strings.Repeat("a", i%200) + "-" + strings.Repeat("b", i/200)})
	}
	refused(t, ask(newEngine(many), "select event_message, count() from logs group by event_message"), "too much to group")
}

type failing struct{ err error }

func (f failing) Scan(context.Context, logs.Scan, logs.Visitor) (logs.ScanStats, error) {
	return logs.ScanStats{}, f.err
}
func (f failing) Present(context.Context, string, time.Time, time.Time) ([]logs.Stream, error) {
	return nil, f.err
}

type panicking struct{ failing }

func (panicking) Scan(context.Context, logs.Scan, logs.Visitor) (logs.ScanStats, error) {
	panic("store")
}
