package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/supavise/supavise/internal/api"
	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/lifecycle"
	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/collect"
	"github.com/supavise/supavise/internal/members"
	"github.com/supavise/supavise/internal/mesh"
	"github.com/supavise/supavise/internal/projectconfig"
	"github.com/supavise/supavise/internal/proxy"
	"github.com/supavise/supavise/internal/registry"
	"github.com/supavise/supavise/internal/secrets"
	"github.com/supavise/supavise/internal/units"
)

// The log feature end to end in one process: requests through the edge proxy to two projects and the
// journal lines of their services through the collector, then every query Studio and the MCP server
// send (internal/logs/logql/testdata/queries.jsonl) through the Management API's handler. The parts
// are wired by the daemon's own hook; only the services behind the proxy and journalctl are fakes.

const (
	// The corpus names this ref, so that its queries about "this project" are about the first one.
	e2eRefA = "abcdefghijklmnopqrst"
	e2eRefB = "qrstuvwxyzabcdefghij"
	// The values the corpus has where a page would put an id.
	e2eSomeID     = "0f8fad5b-d9cb-469f-a165-70867728950e"
	e2eFunctionA  = "11111111-2222-3333-4444-555555555555"
	e2eFunctionB  = "66666666-7777-8888-9999-aaaaaaaaaaaa"
	e2eEndUser    = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	e2eCursorTime = "2026-12-08 11:42:17.123456"
	e2eCursorUs   = "1796729000123456"
	// Everything that belongs to a project carries its marker, and no answer to the other may.
	e2eMarkA = "markeraa"
	e2eMarkB = "markerbb"
	// What the corpus searches for: a quote, a wildcard and a backslash.
	e2eSearch = `it's 50% \ done`
)

type e2eProject struct {
	ref, mark, function, owner string
	org                        *registry.Organization
	keys                       *secrets.ProjectKeys
	userToken                  string // of an end user, sent through the proxy
}

type e2e struct {
	t      *testing.T
	w      *Wire
	api    *api.Server
	edge   *httptest.Server
	system *secrets.ProjectKeys
	a, b   *e2eProject
	reader string // a Read-only member of a's organization
}

// e2eService stands for every service behind the proxy. The path says how it answers.
func e2eService(rw http.ResponseWriter, r *http.Request) {
	rw.Header().Set("Content-Type", "application/json")
	switch {
	case strings.Contains(r.URL.Path, "boom"):
		rw.WriteHeader(http.StatusInternalServerError)
	case strings.Contains(r.URL.Path, "denied"):
		rw.Header().Set("X-Sb-Error-Code", "denied_code")
		rw.WriteHeader(http.StatusForbidden)
	case strings.Contains(r.URL.Path, "moved"):
		rw.WriteHeader(http.StatusFound)
	}
	_, _ = io.WriteString(rw, `{}`)
}

// e2ePorts finds a ProjectBase at which the Auth and PostgREST ports of the two projects are free,
// and serves e2eService on them: the proxy has no other way to be told where a project's units are.
func e2ePorts(t *testing.T, cfg *config.Config, seqs ...int) {
	t.Helper()
	for base := 23000; base < 40000; base += 97 {
		cfg.Ports.ProjectBase = base
		var open []net.Listener
		ok := true
		for _, seq := range seqs {
			p := cfg.PortsFor(e2eRefA, seq)
			for _, port := range []int{p.GoTrue, p.PostgREST} {
				l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
				if err != nil {
					ok = false
					break
				}
				open = append(open, l)
			}
		}
		if !ok {
			for _, l := range open {
				_ = l.Close()
			}
			continue
		}
		for _, l := range open {
			srv := &http.Server{Handler: http.HandlerFunc(e2eService)}
			go func() { _ = srv.Serve(l) }()
			t.Cleanup(func() { _ = srv.Close() })
		}
		return
	}
	t.Fatal("no free ports for the fake services")
}

func newE2E(t *testing.T) *e2e {
	t.Helper()
	ctx := context.Background()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.Default()
	cfg.Domain = "example.com"
	cfg.TLS.Mode = "off"
	cfg.StateDir = t.TempDir()
	cfg.Supervisor = config.SupervisorSystemd
	cfg.Functions.Enabled = true

	shared := httptest.NewServer(http.HandlerFunc(e2eService))
	t.Cleanup(shared.Close)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(shared.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Ports.Storage, cfg.Ports.Realtime, cfg.Ports.EdgeRuntime = n, n, n

	master := make([]byte, 32)
	if _, err := rand.Read(master); err != nil {
		t.Fatal(err)
	}
	sec, err := secrets.New(master)
	if err != nil {
		t.Fatal(err)
	}
	reg := registry.NewMemory()
	e := &e2e{t: t, reader: "33333333-2222-4333-8444-555555555555",
		a: &e2eProject{ref: e2eRefA, mark: e2eMarkA, function: e2eFunctionA, owner: "11111111-2222-4333-8444-555555555555"},
		b: &e2eProject{ref: e2eRefB, mark: e2eMarkB, function: e2eFunctionB, owner: "22222222-2222-4333-8444-555555555555"},
	}
	project := func(p registry.Project) *secrets.ProjectKeys {
		t.Helper()
		if err := reg.CreateProject(ctx, &p); err != nil {
			t.Fatal(err)
		}
		keys, err := secrets.NewProjectKeys(p.Ref, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		for name, v := range keys.Map() {
			sealed, err := sec.Seal([]byte(v))
			if err != nil {
				t.Fatal(err)
			}
			if err := reg.PutSecret(ctx, p.Ref, name, sealed); err != nil {
				t.Fatal(err)
			}
		}
		return keys
	}
	e.system = project(registry.Project{Ref: config.SystemRef, Name: "system", Status: registry.StatusActiveHealthy})
	store := api.NewMemoryStore()
	var seqs []int
	for _, p := range []*e2eProject{e.a, e.b} {
		if p.org, err = reg.CreateOrganization(ctx, p.mark, p.mark); err != nil {
			t.Fatal(err)
		}
		p.keys = project(registry.Project{Ref: p.ref, Name: p.mark, OrgID: p.org.ID, NodeID: registry.FounderNodeID, Status: registry.StatusActiveHealthy})
		row, err := reg.GetProject(ctx, p.ref)
		if err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, row.Seq)
		if err := store.RestoreFunction(ctx, api.Function{Ref: p.ref, Slug: "hello-world", ID: p.function, Name: "hello-world", Version: 3, Status: "ACTIVE"}, nil); err != nil {
			t.Fatal(err)
		}
		p.userToken, err = jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": e2eEndUser, "role": "authenticated", "session_id": "session-" + p.mark, "exp": time.Now().Add(time.Hour).Unix(),
		}).SignedString([]byte(p.keys.JWTSecret))
		if err != nil {
			t.Fatal(err)
		}
	}
	e2ePorts(t, cfg, seqs...)

	// A pooler that was started with the environment that asks for JSON.
	env, err := units.FormatEnv(map[string]string{"SUPAVISOR_LOG_FORMAT": "json"})
	if err != nil {
		t.Fatal(err)
	}
	envFile := units.FilesFor(cfg, units.Spec{Service: config.SvcSupavisor}).Env
	if err := os.MkdirAll(filepath.Dir(envFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envFile, env, 0o600); err != nil {
		t.Fatal(err)
	}
	written := time.Now().Add(-time.Hour)
	if err := os.Chtimes(envFile, written, written); err != nil {
		t.Fatal(err)
	}
	sup := poolerSup{st: units.Status{State: units.StateActive, Since: written.Add(time.Minute)}}

	plane := lifecycle.NewPostgresPlane(cfg, sup, nopArts{}, reg, lifecycle.PlaneOptions{})
	eng := lifecycle.NewEngine(cfg, reg, sec, nopArts{}, plane, lifecycle.Options{NodeID: registry.FounderNodeID})
	settings := projectconfig.NewManager(projectconfig.NewMemory(), sec, projectconfig.Options{})
	node := &lifecycle.Node{Cfg: cfg, Registry: reg, Secrets: sec, Supervisor: sup, Artifacts: nopArts{}, Plane: plane, Engine: eng, Settings: settings}

	team := &members.Service{Store: members.NewMemory(), Log: quiet}
	for _, p := range []*e2eProject{e.a, e.b} {
		if err := team.EnsureOwner(ctx, members.OrgRef{ID: p.org.ID, Slug: p.org.Slug}, p.owner); err != nil {
			t.Fatal(err)
		}
	}
	if err := team.Store.Update(ctx, e.a.org.ID, func(ops members.Ops) error {
		return ops.PutMember(ctx, members.Member{OrgID: e.a.org.ID, UserID: e.reader, RoleID: members.RoleReadOnly})
	}); err != nil {
		t.Fatal(err)
	}

	// What Serve builds before the hooks run, and the two servers it builds from it afterwards.
	deps := api.Deps{Registry: reg, Secrets: sec, Manager: eng, Config: cfg, Store: store, Settings: settings, Members: team, Logger: quiet}
	popts := proxy.Options{Config: cfg, Registry: reg, Keys: eng, FunctionsEnabled: true, FunctionsProxyToken: "proxy-token", Logger: quiet}
	e.w = newWire(cfg, quiet, node, Options{}, &deps, &popts)
	if err := logsWiring(ctx, e.w, mesh.NewMux().Handle); err != nil {
		t.Fatal(err)
	}
	if deps.Logs == nil || popts.Recorder == nil {
		t.Fatal("the hook did not wire logs")
	}
	t.Cleanup(e.w.stop)
	t.Cleanup(startLogs(t, e.w))
	if e.api, err = api.NewServer(deps); err != nil {
		t.Fatal(err)
	}
	popts.APIHandler = e.api
	front, err := proxy.New(popts)
	if err != nil {
		t.Fatal(err)
	}
	syncCtx, stopSync := context.WithCancel(ctx)
	synced := make(chan struct{})
	go func() { front.Sync(syncCtx); close(synced) }()
	t.Cleanup(func() { stopSync(); <-synced })
	e.edge = httptest.NewServer(front.Handler())
	t.Cleanup(e.edge.Close)
	return e
}

// through sends one request to a project's host and returns its status.
func (e *e2e) through(p *e2eProject, method, target string, headers ...string) int {
	e.t.Helper()
	r, err := http.NewRequest(method, e.edge.URL+target, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	r.Host = p.ref + ".api.example.com"
	r.Header.Set("User-Agent", "e2e/"+p.mark)
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(r)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// The number of requests traffic sends to each project, and of those to Functions and to Realtime.
const (
	e2eRequests  = 14
	e2eFunctions = 2
	e2eRealtime  = 1
)

func (e *e2e) traffic(p *e2eProject) {
	e.t.Helper()
	m, pub, secret := p.mark, p.keys.PublishableKey, p.keys.SecretKey
	sent := 0
	send := func(want int, method, target string, headers ...string) {
		e.t.Helper()
		sent++
		if got := e.through(p, method, target, headers...); got != want {
			e.t.Fatalf("%s %s %s: %d, want %d", p.mark, method, target, got, want)
		}
	}
	send(200, "GET", "/rest/v1/"+m+"_items?select=*&note="+m, "apikey", pub, "X-Request-Id", e2eSomeID)
	send(401, "GET", "/rest/v1/"+m+"_items")
	send(500, "POST", "/rest/v1/"+m+"_boom", "apikey", secret)
	send(200, "GET", "/rest/v1/"+m+"_items", "apikey", pub, "Authorization", "Bearer "+p.userToken)
	send(200, "POST", "/auth/v1/token?grant_type=password&x="+m, "apikey", pub)
	send(403, "POST", "/auth/v1/signup_denied_"+m, "apikey", pub)
	send(200, "GET", "/storage/v1/object/public/"+m+"/photo.png", "X-Request-Id", e2eSomeID)
	send(200, "GET", "/functions/v1/hello-world?q="+m)
	send(500, "POST", "/functions/v1/hello-world/boom_"+m)
	send(200, "GET", "/realtime/v1/api/"+m, "apikey", pub)
	// Secrets where no secret belongs: a key in the query, the database password in the path.
	send(200, "DELETE", "/rest/v1/"+m+"_items?apikey="+secret+"&id=eq.1", "apikey", secret)
	send(302, "PUT", "/rest/v1/"+m+"_moved/"+p.keys.DBPassword, "apikey", pub)
	send(404, "PATCH", "/nothing/"+m)
	send(200, "GET", "/rest/v1/todos", "apikey", pub)
	if sent != e2eRequests {
		e.t.Fatalf("e2eRequests is %d, %d requests were sent", e2eRequests, sent)
	}
}

// e2eJournal is journalctl: it prints its lines and follows until it is stopped.
type e2eJournal struct{ lines []byte }

func (j e2eJournal) Start(ctx context.Context, _ []string) (io.ReadCloser, error) {
	r, w := io.Pipe()
	go func() {
		_, _ = w.Write(j.lines)
		<-ctx.Done()
		_ = w.Close()
	}()
	return r, nil
}

// journalLines are the journal entries of both projects' services.
func (e *e2e) journalLines() []byte {
	e.t.Helper()
	var out bytes.Buffer
	n := 0
	entry := func(unit, message string) {
		n++
		b, err := json.Marshal(map[string]any{
			"__CURSOR": "c" + strconv.Itoa(n), "__REALTIME_TIMESTAMP": strconv.FormatInt(time.Now().UnixMicro(), 10),
			"_SYSTEMD_UNIT": unit, "MESSAGE": message,
		})
		if err != nil {
			e.t.Fatal(err)
		}
		out.Write(append(b, '\n'))
	}
	object := func(v map[string]any) string {
		b, err := json.Marshal(v)
		if err != nil {
			e.t.Fatal(err)
		}
		return string(b)
	}
	at := time.Now().UTC()
	for _, p := range []*e2eProject{e.a, e.b} {
		m := p.mark
		pg := config.UnitName(config.SvcPostgres, p.ref)
		prefix := func(pid int, user string) string {
			return "127.0.0.1 " + at.Format("2006-01-02 15:04:05.000") + " UTC [" + strconv.Itoa(pid) + "] " + user + "@postgres "
		}
		entry(pg, prefix(901, "postgres")+"LOG:  statement: select statement_"+m+" from t")
		entry(pg, prefix(902, "authenticator")+`ERROR:  duplicate key value violates unique constraint "`+m+`_users_email_key"`)
		entry(pg, prefix(902, "authenticator")+"DETAIL:  Key (email)=("+m+"@example.com) already exists.")
		entry(pg, prefix(902, "authenticator")+"HINT:  hint of "+m)
		entry(pg, prefix(902, "authenticator")+"STATEMENT:  insert into "+m+"_users values ('statement_"+m+"')")
		entry(pg, prefix(903, "postgres")+"LOG:  cron job 7 starting: COMMIT /* "+m+" "+e2eSearch+" */")
		entry(pg, prefix(904, "supabase_admin")+"FATAL:  password authentication failed for user "+m+" with "+p.keys.DBPassword)
		entry(pg, prefix(905, "postgres")+"LOG:  connection received: host="+m)
		entry(pg, prefix(906, "anon")+"ERROR:  permission denied for table "+m+" "+e2eSearch)

		auth := config.UnitName(config.SvcGoTrue, p.ref)
		entry(auth, object(map[string]any{"level": "warning", "msg": "request completed", "component": "api", "method": "POST",
			"path": "/token", "status": 400, "grant_type": "password", "error": "400: " + m, "error_code": "invalid_credentials",
			"request_id": e2eSomeID, "duration": 81234567}))
		entry(auth, object(map[string]any{"level": "error", "msg": "index worker failed " + m, "worker_type": "apiworker_index_worker", "error": m}))
		entry(auth, object(map[string]any{"level": "info", "msg": m + " " + e2eEndUser, "status": 200, "path": "/user",
			"auth_event": map[string]any{"action": "login", "actor_id": e2eEndUser, "actor_username": m + "@example.com"}}))

		rest := config.UnitName(config.SvcPostgREST, p.ref)
		stamp := at.Format("02/Jan/2006:15:04:05 -0700")
		entry(rest, "127.0.0.1 - anon ["+stamp+`] "GET /`+m+`_todos?id=eq.1 HTTP/1.1" 401 - "" "supabase-js"`)
		entry(rest, "127.0.0.1 - service_role ["+stamp+`] "POST /rpc/`+m+` HTTP/1.1" 500 - "" "curl"`)
		entry(rest, stamp+`: {"code":"53300","details":null,"hint":null,"message":"too many clients `+m+`"}`)
		entry(rest, stamp+": failed to load "+m+" "+e2eSearch)

		storage := config.UnitName(config.SvcStorage, "")
		for i, status := range []int{200, 400, 500} {
			entry(storage, object(map[string]any{"level": []int{30, 40, 50}[i], "time": at.UnixMilli(), "tenantId": p.ref, "project": p.ref,
				"reqId": "req-" + m, "sbReqId": e2eSomeID, "operation": "storage.object.get", "role": "anon", "responseTime": 4.2,
				"req":   map[string]any{"method": "GET", "url": "/object/" + m + "/photo.png?n=" + strconv.Itoa(i)},
				"res":   map[string]any{"statusCode": status},
				"error": map[string]any{"message": "failed " + m, "errorCode": "NoSuchKey"},
				"msg":   p.ref + " | GET | " + strconv.Itoa(status) + " | " + m + " " + e2eSearch}))
		}

		pooler := config.UnitName(config.SvcSupavisor, "")
		for _, level := range []string{"info", "error"} {
			entry(pooler, object(map[string]any{"event_message": "ClientHandler: " + level + " " + m + " " + e2eSearch, "project": p.ref,
				"metadata": map[string]any{"project": p.ref, "user": "postgres", "mode": "transaction", "level": level}}))
		}
	}
	return out.Bytes()
}

// collect runs the collector over the journal, as supavise-logs.service does.
func (e *e2e) collect() {
	e.t.Helper()
	state := e.w.Cfg.StateDir
	// `supavise system converge` makes this directory.
	if err := os.MkdirAll(logs.JournalDir(state), 0o750); err != nil {
		e.t.Fatal(err)
	}
	quiet := e.w.Log
	st := &collect.JournalStore{Root: logs.JournalDir(state), Log: quiet}
	c := collect.New(collect.Options{
		Sink: st.Sink, Journal: e2eJournal{e.journalLines()}, Log: quiet,
		ControlPath: logs.ControlPath(state), StatusPath: logs.StatusPath(state), CursorPath: logs.CursorPath(state),
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	e.t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			e.t.Error(err)
		}
		if err := st.Close(); err != nil {
			e.t.Error(err)
		}
	})
}

// e2eAnswer is the body of a log endpoint's answer, with the body itself for what must not be in it.
type e2eAnswer struct {
	code   int
	Result []map[string]any `json:"result"`
	Error  string           `json:"error"`
	body   string
}

// call asks a log endpoint as the dashboard user does.
func (e *e2e) call(user, method, path string, params map[string]string) e2eAnswer {
	e.t.Helper()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": user, "email": user + "@example.test", "role": "authenticated", "aud": "authenticated",
		"app_metadata": map[string]any{api.AdminClaim: true}, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte(e.system.JWTSecret))
	if err != nil {
		e.t.Fatal(err)
	}
	var body io.Reader
	if method == http.MethodPost {
		b, err := json.Marshal(params)
		if err != nil {
			e.t.Fatal(err)
		}
		body = bytes.NewReader(b)
	} else {
		q := url.Values{}
		for k, v := range params {
			q.Set(k, v)
		}
		path += "?" + q.Encode()
	}
	r := httptest.NewRequest(method, path, body)
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.api.ServeHTTP(rec, r)
	out := e2eAnswer{code: rec.Code, body: rec.Body.String()}
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			e.t.Fatalf("%s %s: %v: %s", method, path, err, out.body)
		}
		if out.Result == nil {
			e.t.Fatalf("%s %s: no result array: %s", method, path, out.body)
		}
	}
	return out
}

func (e *e2e) sql(p *e2eProject, sql string) e2eAnswer {
	e.t.Helper()
	return e.call(p.owner, http.MethodGet, "/v1/projects/"+p.ref+"/analytics/endpoints/logs", map[string]string{"sql": sql})
}

// counts are the records of each stream a project has.
func (e *e2e) counts(p *e2eProject) map[string]int {
	e.t.Helper()
	res := e.sql(p, "select source, count() as n from logs group by source")
	if res.code != http.StatusOK {
		e.t.Fatalf("counting the records of %s: %d %s", p.ref, res.code, res.body)
	}
	out := map[string]int{}
	for _, row := range res.Result {
		source, _ := row["source"].(string)
		n, _ := row["n"].(float64)
		out[source] = int(n)
	}
	return out
}

var e2eRecords = map[string]int{
	"edge_logs": e2eRequests, "function_edge_logs": e2eFunctions, "realtime_logs": e2eRealtime,
	"postgres_logs": 6, "auth_logs": 3, "postgrest_logs": 4, "storage_logs": 3, "supavisor_logs": 2,
}

type e2eQuery struct {
	ID      string   `json:"id"`
	SQL     string   `json:"sql"`
	From    string   `json:"from"`
	To      string   `json:"to"`
	Columns []string `json:"columns"`
}

func e2eCorpus(t *testing.T) []e2eQuery {
	t.Helper()
	f, err := os.Open("../logs/logql/testdata/queries.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []e2eQuery
	s := bufio.NewScanner(f)
	s.Buffer(nil, 1<<20)
	for s.Scan() {
		var q e2eQuery
		if err := json.Unmarshal(s.Bytes(), &q); err != nil {
			t.Fatal(err)
		}
		out = append(out, q)
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	if len(out) != 220 {
		t.Fatalf("the corpus has %d queries", len(out))
	}
	return out
}

// e2eNotCollected are the queries over sources nothing here collects, beside function_logs.*.
var e2eNotCollected = []string{
	"mcp.get_logs.edge-function-runtime", "unified.inspect.function-console", "unified.rows.log_type.function_logs",
	"unified.chart.log_type.function_logs", "auth.audit-logs", "template.auth-audit-logs", "mcp.get_logs.branch-action",
}

// e2eFindsNothing are the queries that answer without a row over the traffic above, each for a
// reason that holds on a real server too.
var e2eFindsNothing = map[string]string{
	"edge_logs.rows.database":           "no replica",
	"postgres_logs.rows.database":       "no replica",
	"postgrest_logs.rows.database":      "no replica",
	"supavisor_logs.rows.database":      "no replica",
	"template.storage-top-cache-misses": "nothing here caches, so there is no cache status",
	"template.slow-response-time":       "the fake services answer within a second",
	"edge_logs.rows.search":             "the message is the request line, which holds a URL and not the text searched",
	"function_edge_logs.rows.search":    "the same",
	"realtime_logs.rows.search":         "the same",
	"auth_logs.rows.search":             "the message is Auth's JSON line, where a backslash is written twice",
}

func TestLogsEndToEnd(t *testing.T) {
	e := newE2E(t)
	e.traffic(e.a)
	e.traffic(e.b)
	e.collect()
	for _, p := range []*e2eProject{e.a, e.b} {
		var got map[string]int
		deadline := time.Now().Add(20 * time.Second)
		for got = e.counts(p); !maps.Equal(got, e2eRecords) && time.Now().Before(deadline); got = e.counts(p) {
			time.Sleep(100 * time.Millisecond)
		}
		if !maps.Equal(got, e2eRecords) {
			t.Fatalf("records of %s: %v, want %v", p.mark, got, e2eRecords)
		}
	}

	for _, p := range []*e2eProject{e.a, e.b} {
		other := e.b
		if p == e.b {
			other = e.a
		}
		// What no answer to this project may hold: the other's marker and ref, and any secret of
		// either, also those the traffic put in a path, a query, a header or a log line.
		forbidden := []string{other.mark, other.ref, p.userToken, other.userToken}
		for _, k := range []*secrets.ProjectKeys{p.keys, other.keys} {
			for _, v := range k.Map() {
				forbidden = append(forbidden, v)
			}
		}
		own := 0 // answers that show this project's records: without them the check says nothing
		check := func(id string, res e2eAnswer) {
			t.Helper()
			if strings.Contains(res.body, p.mark) {
				own++
			}
			for _, s := range forbidden {
				if s != "" && strings.Contains(res.body, s) {
					t.Errorf("%s as %s: the answer holds %.12q of another project or a secret", id, p.mark, s)
				}
			}
		}

		// A real row of each stream, for the queries that look one up by its id.
		ids := map[string]string{}
		for source := range e2eRecords {
			res := e.sql(p, "select id from logs where source = '"+source+"' order by timestamp desc limit 1")
			// At least one: a page keeps every row of its last millisecond.
			if res.Error != "" || len(res.Result) == 0 {
				t.Fatalf("a row of %s: %s", source, res.body)
			}
			ids[source], _ = res.Result[0]["id"].(string)
		}

		empty := map[string]bool{}
		for _, c := range e2eCorpus(t) {
			sql := e2eRewrite(c, ids)
			params := map[string]string{"sql": sql}
			now := time.Now().UTC()
			if c.From != "" {
				from, err := time.Parse(time.RFC3339, c.From)
				if err != nil {
					t.Fatal(err)
				}
				back := max(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).Sub(from), 10*time.Minute)
				params["iso_timestamp_start"] = now.Add(-back).Format(time.RFC3339Nano)
			}
			if c.To != "" {
				params["iso_timestamp_end"] = now.Add(time.Hour).Format(time.RFC3339Nano)
			}
			method, path := http.MethodGet, "/platform/projects/"+p.ref+"/analytics/endpoints/logs.all.otel"
			switch {
			case strings.HasPrefix(c.ID, "mcp."):
				path = "/v1/projects/" + p.ref + "/analytics/endpoints/logs"
			case strings.HasPrefix(c.ID, "unified.") || c.ID == "functions.last-hour-stats":
				method = http.MethodPost
			}
			res := e.call(p.owner, method, path, params)
			if res.code != http.StatusOK {
				t.Errorf("%s as %s: %d %s", c.ID, p.mark, res.code, res.body)
				continue
			}
			check(c.ID, res)
			if strings.HasPrefix(c.ID, "function_logs.") || slices.Contains(e2eNotCollected, c.ID) {
				if len(res.Result) != 0 || !strings.Contains(res.Error, "does not collect") || !strings.Contains(res.Error, "supavise logs "+p.ref) {
					t.Errorf("%s: want the refusal of a source nothing collects, got %.300s", c.ID, res.body)
				}
				continue
			}
			if res.Error != "" {
				t.Errorf("%s as %s: %s\n%s", c.ID, p.mark, res.Error, sql)
				continue
			}
			if len(res.Result) == 0 {
				empty[c.ID] = true
			}
			for _, row := range res.Result {
				if len(row) != len(c.Columns) {
					t.Errorf("%s: row %v, want the columns %v", c.ID, row, c.Columns)
					break
				}
				for _, col := range c.Columns {
					if _, ok := row[col]; !ok {
						t.Errorf("%s: no column %q in %v", c.ID, col, row)
					}
				}
			}
		}
		if own < 80 {
			t.Errorf("only %d answers to %s show its records", own, p.mark)
		}
		if p == e.a {
			for id := range empty {
				if e2eFindsNothing[id] == "" {
					t.Errorf("%s: no row", id)
				}
			}
			for id, why := range e2eFindsNothing {
				if !empty[id] {
					t.Errorf("%s: found rows, though listed as finding none (%s)", id, why)
				}
			}
		}

		// The invocation chart of the project's function, and of the other project's.
		chart := func(function string) e2eAnswer {
			res := e.call(p.owner, http.MethodGet, "/platform/projects/"+p.ref+"/analytics/endpoints/functions.combined-stats",
				map[string]string{"function_id": function, "interval": "1hr"})
			check("functions.combined-stats", res)
			return res
		}
		requests, failed := 0.0, 0.0
		for _, row := range chart(p.function).Result {
			r, _ := row["requests_count"].(float64)
			f, _ := row["server_err_count"].(float64)
			requests, failed = requests+r, failed+f
		}
		if requests != e2eFunctions || failed != 1 {
			t.Errorf("the chart of %s's function counts %v requests and %v failures", p.mark, requests, failed)
		}
		if res := chart(other.function); res.Error != "" || len(res.Result) != 0 {
			t.Errorf("the other project's function: %s", res.body)
		}

		// A caller reaches the projects of their organization only.
		for _, path := range []string{"/v1/projects/" + other.ref + "/analytics/endpoints/logs", "/platform/projects/" + other.ref + "/analytics/endpoints/logs.all.otel"} {
			if res := e.call(p.owner, http.MethodGet, path, map[string]string{"sql": "select event_message from logs"}); res.code != http.StatusForbidden || strings.Contains(res.body, other.mark) {
				t.Errorf("%s asked %s: %d %s", p.mark, path, res.code, res.body)
			}
		}
	}
	e.checkRows()
}

// checkRows looks at values the pages show: that the writers fill what the queries read.
func (e *e2e) checkRows() {
	t := e.t
	t.Helper()
	count := func(sql string, want int) {
		t.Helper()
		res := e.sql(e.a, sql)
		if res.Error != "" || len(res.Result) != 1 || res.Result[0]["n"] != float64(want) {
			t.Errorf("%s: %s, want %d", sql, res.body, want)
		}
	}
	edge := "select count() as n from logs where source = 'edge_logs' and "
	count(edge+"log_attributes['request.sb.jwt.authorization.payload.subject'] = '"+e2eEndUser+"'", 1)
	count(edge+"log_attributes['request.headers.user_agent'] = 'e2e/"+e2eMarkA+"'", e2eRequests)
	count(edge+"log_attributes['identifier'] = '"+e2eRefA+"'", e2eRequests)
	count(edge+"toInt32OrZero(log_attributes['response.status_code']) >= 500", 2)
	count(edge+"log_attributes['response.headers.x_sb_error_code'] = 'denied_code'", 1)
	count("select count() as n from logs where source = 'function_edge_logs' and log_attributes['deployment_id'] = '"+e2eRefA+"_"+e2eFunctionA+"_3'", e2eFunctions)
	count("select count() as n from logs where source = 'storage_logs' and log_attributes['request_id'] = '"+e2eSomeID+"'", 3)
	count("select count() as n from logs where source = 'postgres_logs' and log_attributes['parsed.error_severity'] = 'ERROR' and log_attributes['parsed.detail'] != '' and log_attributes['parsed.query'] != ''", 1)
	count("select count() as n from logs where source = 'auth_logs' and log_attributes['auth_event.actor_id'] = '"+e2eEndUser+"'", 1)
	count("select count() as n from logs where source = 'supavisor_logs' and severity_text = 'ERROR'", 1)

	// Statement text is the owner's to read and not the Read-only role's, who cannot search it either.
	const rows = "select event_message, log_attributes from logs where source = 'postgres_logs' order by timestamp desc"
	path := "/v1/projects/" + e.a.ref + "/analytics/endpoints/logs"
	owner := e.sql(e.a, rows)
	reader := e.call(e.reader, http.MethodGet, path, map[string]string{"sql": rows})
	if !strings.Contains(owner.body, "statement_"+e2eMarkA) {
		t.Errorf("the owner does not see the statements: %s", owner.body)
	}
	if reader.code != http.StatusOK || len(reader.Result) != len(owner.Result) || strings.Contains(reader.body, "statement_"+e2eMarkA) {
		t.Errorf("the Read-only role: %d %s", reader.code, reader.body)
	}
	// match, not LIKE: there _ is a wildcard, and the placeholder says "statement" too.
	search := map[string]string{"sql": "select count() as n from logs where source = 'postgres_logs' and " +
		"(match(event_message, 'statement_" + e2eMarkA + "') or match(log_attributes['parsed.query'], 'statement_" + e2eMarkA + "'))"}
	for user, want := range map[string]float64{e.a.owner: 2, e.reader: 0} {
		if res := e.call(user, http.MethodGet, path, search); len(res.Result) != 1 || res.Result[0]["n"] != want {
			t.Errorf("searching statement text as %s: %s, want %v", user, res.body, want)
		}
	}
}

// e2eRewrite moves a corpus query to now and puts real ids where the corpus has its placeholder.
func e2eRewrite(c e2eQuery, ids map[string]string) string {
	// A page's cursor is where the page before it ended; a refresh asks for what is newer.
	cursor := time.Now().UTC().Add(time.Hour)
	if c.ID == "unified.rows.refresh-boundary" {
		cursor = time.Now().UTC().Add(-30 * time.Minute)
	}
	sql := strings.ReplaceAll(c.SQL, e2eCursorTime, cursor.Format("2006-01-02 15:04:05.000000"))
	sql = strings.ReplaceAll(sql, e2eCursorUs, strconv.FormatInt(cursor.UnixMicro(), 10))
	sql = strings.ReplaceAll(sql, "toString(id) = '"+e2eSomeID+"'", "toString(id) = '"+ids["function_edge_logs"]+"'")
	for source, id := range ids {
		if strings.Contains(sql, "source = '"+source+"'") {
			sql = strings.ReplaceAll(sql, "WHERE id = '"+e2eSomeID+"' AND", "WHERE id = '"+id+"' AND")
		}
	}
	return strings.ReplaceAll(sql, "WHERE id = '"+e2eSomeID+"'", "WHERE id = '"+ids["edge_logs"]+"'")
}
