package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/golang-jwt/jwt/v5"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/edge"
	"github.com/supavise/supavise/internal/logs/logtest"
	"github.com/supavise/supavise/internal/secrets"
)

// recorded keeps what the proxy told its recorder.
type recorded struct {
	mu   sync.Mutex
	reqs []logs.Request
}

func (r *recorded) RecordRequest(req logs.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, req)
}

func (r *recorded) all() []logs.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]logs.Request(nil), r.reqs...)
}

// next waits for the n-th request: the proxy records as the handler returns, which the client does
// not wait for.
func (r *recorded) next(t *testing.T, n int) logs.Request {
	t.Helper()
	eventually(t, "a recorded request", func() bool { return len(r.all()) >= n })
	return r.all()[n-1]
}

func recordingHarness(t *testing.T, mut ...func(*Options)) (*harness, *recorded) {
	t.Helper()
	rec := &recorded{}
	h := newHarness(t, append([]func(*Options){func(o *Options) { o.Recorder = rec }}, mut...)...)
	return h, rec
}

func TestRecordedRequests(t *testing.T) {
	h, rec := recordingHarness(t)
	n := 0
	next := func() logs.Request { n++; return rec.next(t, n) }

	before := time.Now()
	resp, _ := h.project("GET", "/rest/v1/todos?select=*", "apikey", h.k.PublishableKey,
		"User-Agent", "curl/8", "Referer", "https://app.example/page")
	got := next()
	want := logs.Request{
		Ref: h.ref, Database: h.ref, RequestID: resp.Header.Get(requestIDHeader), Method: "GET", Host: h.host(h.ref),
		Path: "/rest/v1/todos", RawQuery: "select=*", Status: 200, ClientIP: "127.0.0.1", UserAgent: "curl/8",
		Referer: "https://app.example/page", Service: "rest", KeyKind: "publishable", Role: "anon",
		KeyID: secrets.KeyID(h.ref, secrets.DefaultKeyName, secrets.KeyTypePublishable),
	}
	if got.Time.Before(before) || got.Time.After(time.Now()) || got.Duration <= 0 || got.Bytes <= 0 {
		t.Errorf("time %v, duration %v, bytes %d", got.Time, got.Duration, got.Bytes)
	}
	got.Time, got.Duration, got.Bytes = time.Time{}, 0, 0
	if got != want {
		t.Errorf("recorded\n%+v\nwant\n%+v", got, want)
	}

	cases := []struct {
		name, method, target string
		headers              []string
		status               int
		service, kind, path  string
	}{
		{"preflight", "OPTIONS", "/rest/v1/todos", []string{"Origin", "https://a.example", "Access-Control-Request-Method", "GET"}, 204, "rest", "", "/rest/v1/todos"},
		{"unmatched path", "GET", "/nothing/here", nil, 404, "", "", "/nothing/here"},
		{"no key", "GET", "/rest/v1/todos", nil, 401, "rest", "none", "/rest/v1/todos"},
		{"refused key", "GET", "/auth/v1/user", []string{"apikey", "sb_secret_nope"}, 401, "auth", "invalid", "/auth/v1/user"},
		{"blocked route", "GET", "/realtime/v1/api/tenants", nil, 403, "realtime", "", "/realtime/v1/api/tenants"},
		{"graphql", "POST", "/graphql/v1", []string{"apikey", h.k.AnonKey}, 200, "graphql", "legacy", "/graphql/v1"},
		{"cleaned path", "GET", "//storage//v1/object/public/b/o/", nil, 200, "storage", "none", "/storage/v1/object/public/b/o/"},
		{"jwks", "GET", "/auth/v1/.well-known/jwks.json", nil, 200, "auth", "", "/auth/v1/.well-known/jwks.json"},
	}
	for _, c := range cases {
		h.project(c.method, c.target, c.headers...)
		got := next()
		if got.Status != c.status || got.Service != c.service || got.KeyKind != c.kind || got.Path != c.path {
			t.Errorf("%s: got %d %q %q %q, want %d %q %q %q", c.name, got.Status, got.Service, got.KeyKind, got.Path,
				c.status, c.service, c.kind, c.path)
		}
	}

	// The error code is the upstream's.
	au := h.ups[svcAuth]
	au.mu.Lock()
	au.handler = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("x-sb-error-code", "otp_expired")
		w.WriteHeader(http.StatusForbidden)
	}
	au.mu.Unlock()
	h.project("GET", "/auth/v1/verify?token=x")
	if got := next(); got.ErrorCode != "otp_expired" || got.Status != 403 {
		t.Errorf("error code: %d %q", got.Status, got.ErrorCode)
	}

	// Only project, replica and balancer hosts are recorded.
	h.req("GET", "api."+testDomain, "/v1/projects")
	h.req("GET", "studio."+testDomain, "/")
	h.req("GET", "nobody.api."+testDomain, "/rest/v1/")
	h.project("GET", "/last")
	if got := next(); got.Path != "/last" || len(rec.all()) != n {
		t.Errorf("other hosts were recorded: %+v", rec.all()[n-1:])
	}
}

func TestRecordedBearer(t *testing.T) {
	h, rec := recordingHarness(t)
	session := signJWT(t, h.k.JWTSecret, jwt.MapClaims{"role": "authenticated", "sub": "u1"})
	long := "a." + strings.Repeat("b", maxRecordBearer) + ".c"
	for i, c := range []struct{ authz, want string }{
		{"Bearer " + session, session},
		{"Bearer " + h.k.SecretKey, ""},
		{"Bearer opaque-token", ""},
		{"Basic dXNlcjpwYXNz", ""},
		{"Bearer " + long, ""}, // over the bound: left out, not cut
	} {
		h.project("GET", "/storage/v1/object/x", "Authorization", c.authz)
		if got := rec.next(t, i+1); got.Bearer != c.want {
			t.Errorf("case %d: bearer of %d bytes, want %d", i, len(got.Bearer), len(c.want))
		}
	}
}

// TestRecordedFieldsAreBounded: a request head can be about 1 MiB.
func TestRecordedFieldsAreBounded(t *testing.T) {
	h, rec := recordingHarness(t)
	big := strings.Repeat("x!", 60<<10)
	r := httptest.NewRequest("GET", "http://"+h.host(h.ref)+"/rest/v1/p?q="+big, nil)
	r.Method = "M" + strings.Repeat("!", 100)
	r.URL.Path = "/rest/v1/" + big
	r.Header.Set("User-Agent", big)
	r.Header.Set("Referer", big)
	r.Header.Set("Authorization", "Bearer "+big+".a.b")
	h.srv.ServeHTTP(httptest.NewRecorder(), r)
	got := rec.next(t, 1)
	for name, f := range map[string]struct {
		v   string
		max int
	}{
		"path": {got.Path, maxRecordPath}, "query": {got.RawQuery, maxRecordQuery},
		"user agent": {got.UserAgent, maxRecordUserAgent}, "referer": {got.Referer, maxRecordReferer},
		"method": {got.Method, maxRecordMethod}, "host": {got.Host, maxRecordHost},
		"request id": {got.RequestID, maxRecordRequestID}, "bearer": {got.Bearer, maxRecordBearer},
	} {
		if len(f.v) > f.max {
			t.Errorf("%s: %d bytes, bound %d", name, len(f.v), f.max)
		}
	}
	if got.UserAgent == "" || got.Path == "" {
		t.Error("long fields were dropped rather than cut")
	}
}

type panicWaker struct{}

func (panicWaker) Start(context.Context, string) error { panic("boom") }

func TestPanicIsRecordedAs500(t *testing.T) {
	h, rec := recordingHarness(t, func(o *Options) { o.Waker = panicWaker{} })
	r := httptest.NewRequest("GET", "http://"+h.host(h.ref)+"/rest/v1/todos", nil)
	r.Header.Set("apikey", h.k.AnonKey)
	var p any
	func() {
		defer func() { p = recover() }()
		h.srv.ServeHTTP(httptest.NewRecorder(), r)
	}()
	if p != "boom" {
		t.Fatalf("the panic must go on, got %v", p)
	}
	if got := rec.next(t, 1); got.Status != http.StatusInternalServerError || got.KeyKind != "legacy" {
		t.Errorf("recorded %d %q", got.Status, got.KeyKind)
	}
}

func TestWebSocketIsRecordedWhenItCloses(t *testing.T) {
	h, rec := recordingHarness(t)
	up := h.ups[svcRealtime]
	up.mu.Lock()
	up.handler = func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		_, _, _ = c.Read(r.Context())
	}
	up.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(h.ts.URL, "http")+"/realtime/v1/websocket?apikey="+h.k.PublishableKey,
		&websocket.DialOptions{Host: h.host(h.ref)})
	if err != nil {
		t.Fatalf("dial: %v (%v)", err, resp)
	}
	if n := len(rec.all()); n != 0 {
		t.Fatalf("%d records while the socket is open", n)
	}
	opened := time.Now()
	c.Close(websocket.StatusNormalClosure, "")
	got := rec.next(t, 1)
	if got.Status != http.StatusSwitchingProtocols || got.Service != "realtime" || got.Time.Before(opened) {
		t.Errorf("recorded status %d, service %q, time %v (closed after %v)", got.Status, got.Service, got.Time, opened)
	}
}

func TestStorageGetsTheRequestID(t *testing.T) {
	h := newHarness(t) // with or without a recorder
	for _, target := range []string{"/storage/v1/object/public/b/o", "/storage/v1/s3/b"} {
		resp, _ := h.project("GET", target, "sb-request-id", "client-chosen", "Connection", "Sb-Request-Id")
		got := h.ups[svcStorage].last(t).Header.Values("Sb-Request-Id")
		if rid := resp.Header.Get(requestIDHeader); len(got) != 1 || got[0] != rid || rid == "" {
			t.Errorf("%s: Storage saw sb-request-id %q, want %q", target, got, rid)
		}
	}
}

func TestRecordedDatabase(t *testing.T) {
	rec := &recorded{}
	h := newRepHarness(t, func(o *Options) { o.Recorder = rec })
	h.get(h.host(repEU), "/rest/v1/todos")
	if got := rec.next(t, 1); got.Database != repEU || got.Ref != h.ref {
		t.Errorf("replica host: database %q of %q", got.Database, got.Ref)
	}
	resp, _ := h.get(h.lbHost(), "/rest/v1/todos")
	if got := rec.next(t, 2); got.Database != resp.Header.Get(routeHeader) || got.Database == "" || got.Ref != h.ref {
		t.Errorf("balancer host: database %q, the answer says %q", got.Database, resp.Header.Get(routeHeader))
	}
}

// TestNoCredentialReachesARecord runs the proxy into the real recorder and reads what was stored.
func TestNoCredentialReachesARecord(t *testing.T) {
	store := logtest.New()
	var h *harness
	r := edge.New(edge.Options{
		Sink: store,
		Keys: func(ctx context.Context, ref string) (*secrets.ProjectKeys, error) { return h.keys.Keys(ctx, ref) },
		Functions: func(context.Context, string) ([]edge.Function, error) {
			return []edge.Function{{ID: "11111111-2222-3333-4444-555555555555", Slug: "hello", Version: 1}}, nil
		},
	})
	h = newHarness(t, func(o *Options) { o.Recorder = r; o.FunctionsEnabled = true; o.FunctionsProxyToken = "proxy-token" })
	session := signJWT(t, h.k.JWTSecret, jwt.MapClaims{"role": "authenticated", "sub": "user-1", "session_id": "sess-1"})
	const cookie = "sb-session=COOKIEVALUE0123456789"
	const basic = "QkFTSUNDUkVERU5USUFM"
	sent := 0
	for _, target := range []string{
		"/rest/v1/todos?apikey=" + h.k.SecretKey, "/auth/v1/user", "/storage/v1/object/x?token=" + session,
		"/functions/v1/hello", "/realtime/v1/websocket?apikey=" + h.k.AnonKey, "/nothing",
	} {
		for _, authz := range []string{"Bearer " + session, "Basic " + basic, "Bearer " + h.k.ServiceRoleKey} {
			req, _ := http.NewRequest("GET", h.ts.URL+target, nil)
			req.Host = h.host(h.ref)
			req.Header.Set("Authorization", authz)
			req.Header.Set("apikey", h.k.PublishableKey)
			req.Header.Set("Cookie", cookie)
			req.Header.Set("Referer", "https://app.example/x?access_token="+session)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			sent++
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	eventually(t, "every request is stored", func() bool {
		n := 0
		for _, rec := range store.Records(h.ref) {
			if rec.Stream == logs.Edge {
				n++
			}
		}
		return n == sent
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	rows := map[logs.Stream]int{}
	for _, rec := range store.Records(h.ref) {
		rows[rec.Stream]++
	}
	if rows[logs.FunctionEdge] != 3 || rows[logs.Realtime] != 3 {
		t.Errorf("rows by stream %v: the function and Realtime rows are part of what is searched", rows)
	}
	all, err := json.Marshal(store.Records(h.ref))
	if err != nil {
		t.Fatal(err)
	}
	for name, secret := range map[string]string{
		"session token": session, "session signature": session[strings.LastIndexByte(session, '.')+1:],
		"secret key": h.k.SecretKey, "publishable key": h.k.PublishableKey, "anon key": h.k.AnonKey,
		"service key": h.k.ServiceRoleKey, "cookie": "COOKIEVALUE0123456789", "basic credential": basic,
	} {
		if strings.Contains(string(all), secret) {
			t.Errorf("the %s is in a stored record", name)
		}
	}
	if !strings.Contains(string(all), `"request.sb.jwt.authorization.payload.subject":"user-1"`) {
		t.Error("the verified subject is missing")
	}
}

// TestAbandonedRequestIsNotRecordedAs200: a client that leaves before the upstream answers got nothing.
func TestAbandonedRequestIsNotRecordedAs200(t *testing.T) {
	h, rec := recordingHarness(t)
	arrived := make(chan struct{})
	up := h.ups[svcRest]
	up.mu.Lock()
	up.handler = func(_ http.ResponseWriter, r *http.Request) {
		close(arrived)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}
	up.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", h.ts.URL+"/rest/v1/slow", nil)
	req.Host = h.host(h.ref)
	req.Header.Set("apikey", h.k.AnonKey)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	<-arrived
	cancel()
	<-done
	if got := rec.next(t, 1); got.Status != statusClientClosed {
		t.Errorf("recorded status %d, want %d", got.Status, statusClientClosed)
	}
}

// TestLongRecordedPathKeepsItsRoute: a path over the bound keeps its leading segments.
func TestLongRecordedPathKeepsItsRoute(t *testing.T) {
	h, rec := recordingHarness(t)
	pad := strings.Repeat("a", 2*maxRecordPath)
	h.project("GET", "/rest/v1/secrets/"+pad, "Referer", "https://app.example/p/"+pad+"?access_token=x")
	got := rec.next(t, 1)
	if got.Path != "/rest/v1/secrets/…" || got.Referer != "https://app.example/p/…" {
		t.Errorf("path %q, referer %q", got.Path, got.Referer)
	}
}

// TestReplicaHostMakesNoInvocation: a replica's endpoint does not serve functions or Realtime, so a
// request for one there is neither an invocation nor a socket.
func TestReplicaHostMakesNoInvocation(t *testing.T) {
	rec := &recorded{}
	h := newRepHarness(t, func(o *Options) { o.Recorder = rec })
	for i, p := range []string{"/functions/v1/hello", "/realtime/v1/websocket"} {
		h.get(h.host(repEU), p)
		if got := rec.next(t, i+1); got.Service != "" || got.Path != p || got.Status != http.StatusNotFound {
			t.Errorf("%s: service %q, path %q, status %d", p, got.Service, got.Path, got.Status)
		}
	}
}
