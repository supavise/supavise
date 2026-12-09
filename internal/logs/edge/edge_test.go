package edge

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/logtest"
	"github.com/supavise/supavise/internal/secrets"
)

const (
	refA = "aaaaaaaaaaaaaaaaaaaa"
	refB = "bbbbbbbbbbbbbbbbbbbb"
	fnID = "11111111-2222-3333-4444-555555555555"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Now()} }

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// drain processes everything queued, in place of Run.
func drain(r *Recorder) {
	for {
		req, ok := r.pop()
		if !ok {
			return
		}
		r.process(context.Background(), req)
	}
}

func request(ref string) logs.Request {
	return logs.Request{
		Time: time.Now(), Duration: 12 * time.Millisecond, Ref: ref, Database: ref, RequestID: "rid-1", Method: "GET",
		Host: ref + ".api.example.test", Path: "/rest/v1/todos", Status: 200, ClientIP: "203.0.113.9",
		Service: "rest", KeyKind: "publishable", Role: "anon", KeyID: "key-1",
	}
}

func inStream(recs []logs.Record, s logs.Stream) []logs.Record {
	var out []logs.Record
	for _, r := range recs {
		if r.Stream == s {
			out = append(out, r)
		}
	}
	return out
}

func TestEdgeRecord(t *testing.T) {
	store := logtest.New()
	r := New(Options{Sink: store})
	req := request(refA)
	req.RawQuery, req.UserAgent, req.Referer, req.ErrorCode = "select=*", "curl/8", "https://app.example/p?q=private#frag", "PGRST1"
	r.RecordRequest(req)
	drain(r)
	recs := store.Records(refA)
	if len(recs) != 1 {
		t.Fatalf("%d records", len(recs))
	}
	rec := recs[0]
	if rec.Stream != logs.Edge || rec.Severity != logs.Info || rec.Message != "" || rec.Time != req.Time.UnixMicro() {
		t.Errorf("record %+v", rec)
	}
	if at, ok := logs.IDTime(rec.ID); !ok || at.UnixMicro() != rec.Time || strings.Contains(rec.ID, "rid") {
		t.Errorf("id %q", rec.ID)
	}
	want := map[string]string{
		"identifier": refA, "request_id": "rid-1", "request.method": "GET", "request.path": "/rest/v1/todos",
		"request.search": "?select=*", "request.host": req.Host, "request.headers.user_agent": "curl/8",
		"request.headers.x_real_ip": "203.0.113.9", "request.headers.referer": "https://app.example/p",
		"response.status_code": "200", "response.origin_time": "12", "response.headers.x_sb_error_code": "PGRST1",
		"request.sb.apikey.kind": "publishable", "request.sb.apikey.role": "anon", "request.sb.apikey.id": "key-1",
	}
	for k, v := range want {
		if rec.Attrs[k] != v {
			t.Errorf("%s = %q, want %q", k, rec.Attrs[k], v)
		}
	}
	if len(rec.Attrs) != len(want) {
		t.Errorf("attributes %v", rec.Attrs)
	}
	logs.Hydrate(&rec)
	if rec.Message != "GET 200 /rest/v1/todos?select=* 12ms" || rec.Attrs["request.url"] != "https://"+req.Host+"/rest/v1/todos?select=*" {
		t.Errorf("hydrated %q %q", rec.Message, rec.Attrs["request.url"])
	}
}

func TestSecretsInTheQueryAreRedacted(t *testing.T) {
	store := logtest.New()
	r := New(Options{Sink: store})
	req := request(refA)
	req.Path, req.Service = "/auth/v1/verify", "auth"
	req.RawQuery = "token=FIRSTSECRET123&type=signup&redirect_to=PRIVATEVALUE"
	r.RecordRequest(req)
	req.Path, req.Service = "/rest/v1/users", "rest"
	req.RawQuery = "apikey=SECONDSECRET123&select=name&Access_Token=THIRDSECRET123"
	r.RecordRequest(req)
	drain(r)
	recs := store.Records(refA)
	auth, rest := recs[0].Attrs["request.search"], recs[1].Attrs["request.search"]
	if strings.Contains(auth+rest, "SECRET123") {
		t.Errorf("a secret query value is stored: %q %q", auth, rest)
	}
	// Auth keeps the names only, the Data API keeps the values of the other parameters.
	if strings.Contains(auth, "PRIVATEVALUE") || !strings.Contains(auth, "redirect_to=") {
		t.Errorf("auth search %q", auth)
	}
	if !strings.Contains(rest, "select=name") {
		t.Errorf("rest search %q", rest)
	}
}

func TestSeverityAndCaps(t *testing.T) {
	long := "/rest/v1/" + strings.Repeat("a!", 4000)
	for _, c := range []struct {
		status   int
		kind     string
		severity string
		path     int
	}{
		{200, "none", logs.Info, 1024},
		{404, "", logs.Warning, 256},
		{401, "invalid", logs.Warning, 256},
		{403, "none", logs.Warning, 256},
		{401, "legacy", logs.Warning, 1024},
		{503, "invalid", logs.Error, 1024},
	} {
		store := logtest.New()
		r := New(Options{Sink: store})
		req := request(refA)
		req.Status, req.KeyKind, req.Path = c.status, c.kind, long
		req.RawQuery, req.UserAgent, req.Referer = strings.Repeat("b!", 4000), strings.Repeat("c!", 500), "https://x/"+strings.Repeat("d!", 900)
		r.RecordRequest(req)
		drain(r)
		rec := store.Records(refA)[0]
		if rec.Severity != c.severity {
			t.Errorf("%d: severity %s", c.status, rec.Severity)
		}
		search, short := 2048, 512
		if c.path == 256 {
			search, short = 256, 128
		}
		for name, n := range map[string]int{"request.path": c.path, "request.search": search,
			"request.headers.user_agent": short, "request.headers.referer": short} {
			if got := len(rec.Attrs[name]); got > n || got < n-8 {
				t.Errorf("%d %q: %s is %d bytes, cap %d", c.status, c.kind, name, got, n)
			}
		}
	}
}

func TestRealtimeRecord(t *testing.T) {
	store := logtest.New()
	r := New(Options{Sink: store})
	req := request(refA)
	req.Service, req.Path, req.Status, req.Duration = "realtime", "/realtime/v1/websocket", 101, 90*time.Second+400*time.Microsecond
	r.RecordRequest(req)
	drain(r)
	recs := inStream(store.Records(refA), logs.Realtime)
	if len(recs) != 1 || len(store.Records(refA)) != 2 {
		t.Fatalf("records %+v", store.Records(refA))
	}
	if got, want := recs[0].Message, "gateway: GET /realtime/v1/websocket 101 after 1m30s"; got != want {
		t.Errorf("message %q, want %q", got, want)
	}
	for k, v := range map[string]string{"identifier": refA, "request.method": "GET", "request.path": "/realtime/v1/websocket",
		"response.status_code": "101", "request_id": "rid-1"} {
		if recs[0].Attrs[k] != v {
			t.Errorf("%s = %q", k, recs[0].Attrs[k])
		}
	}
}

func TestFunctionRecordAndFirstDeploy(t *testing.T) {
	store, c := logtest.New(), newClock()
	var mu sync.Mutex
	var deployed []Function
	calls := 0
	var fail error
	r := New(Options{Sink: store, Now: c.now, Functions: func(context.Context, string) ([]Function, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return deployed, fail
	}})
	call := func(path string) int {
		req := request(refA)
		req.Service, req.Path, req.Method = "functions", path, "POST"
		r.RecordRequest(req)
		drain(r)
		c.add(time.Millisecond) // the bucket has plenty
		return len(inStream(store.Records(refA), logs.FunctionEdge))
	}

	if n := call("/functions/v1/hello"); n != 0 || calls != 1 {
		t.Fatalf("before the deploy: %d rows, %d reads", n, calls)
	}
	deployed = []Function{{ID: fnID, Slug: "hello", Version: 3}}
	// Made-up slugs cost no more than one read in two seconds.
	for i := range 50 {
		call("/functions/v1/nope" + strconv.Itoa(i))
	}
	if calls != 1 {
		t.Fatalf("%d reads within the refresh floor", calls)
	}
	c.add(2 * time.Second)
	if n := call("/functions/v1/hello/sub/path"); n != 1 || calls != 2 {
		t.Fatalf("after 2 s: %d rows, %d reads", n, calls)
	}
	rec := inStream(store.Records(refA), logs.FunctionEdge)[0]
	for k, v := range map[string]string{
		"identifier": refA, "function_id": fnID, "deployment_id": refA + "_" + fnID + "_3", "version": "3",
		"execution_time_ms": "12", "request.method": "POST", "request.pathname": "/functions/v1/hello",
		"request.host": refA + ".api.example.test", "response.status_code": "200", "request_id": "rid-1",
	} {
		if rec.Attrs[k] != v {
			t.Errorf("%s = %q, want %q", k, rec.Attrs[k], v)
		}
	}
	if len(rec.Attrs["execution_id"]) != 36 {
		t.Errorf("execution_id %q", rec.Attrs["execution_id"])
	}
	if want := "POST | 200 | https://" + refA + ".api.example.test/functions/v1/hello/sub/path"; rec.Message != want {
		t.Errorf("message %q", rec.Message)
	}

	// A known function is answered from the list for 30 s; a failed read keeps the old list.
	call("/functions/v1/hello")
	if calls != 2 {
		t.Errorf("%d reads for a known slug", calls)
	}
	mu.Lock()
	fail = errors.New("registry down")
	mu.Unlock()
	c.add(31 * time.Second)
	if n := call("/functions/v1/hello"); n != 3 || calls != 3 {
		t.Errorf("registry down: %d rows, %d reads", n, calls)
	}
	// Neither another path nor an empty slug is a call.
	if n := call("/functions/v1/"); n != 3 {
		t.Errorf("empty slug made a row")
	}
}

func TestSubjectOnlyForAVerifiedToken(t *testing.T) {
	k, err := secrets.NewProjectKeys(refA, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	other, err := secrets.NewProjectKeys(refB, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	store, c := logtest.New(), newClock()
	reads := 0
	r := New(Options{Sink: store, Now: c.now, Keys: func(_ context.Context, ref string) (*secrets.ProjectKeys, error) {
		reads++
		if ref == refA {
			return k, nil
		}
		return other, nil
	}})
	sign := func(secret string, exp time.Time) string {
		s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": "user-1", "role": "authenticated", "session_id": "sess-1", "exp": exp.Unix()}).SignedString([]byte(secret))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	subject := func(ref, token string) string {
		req := request(ref)
		req.Bearer = token
		r.RecordRequest(req)
		drain(r)
		recs := store.Records(ref)
		a := recs[len(recs)-1].Attrs
		sub := a["request.sb.jwt.authorization.payload.subject"]
		if sub != "" && (a["request.sb.jwt.authorization.payload.role"] != "authenticated" ||
			a["request.sb.jwt.authorization.payload.session_id"] != "sess-1") {
			t.Errorf("claims %v", a)
		}
		return sub
	}
	good := sign(k.JWTSecret, c.now().Add(time.Hour))
	if got := subject(refA, good); got != "user-1" {
		t.Fatalf("verified token: subject %q", got)
	}
	for name, token := range map[string]string{
		"another secret": sign(other.JWTSecret, c.now().Add(time.Hour)),
		"expired":        sign(k.JWTSecret, c.now().Add(-time.Hour)),
		"not a token":    "a.b.c",
	} {
		if got := subject(refA, token); got != "" {
			t.Errorf("%s: subject %q", name, got)
		}
	}
	// The cache is by project and token, and holds successes only.
	if got := subject(refB, good); got != "" {
		t.Errorf("another project's cache answered: %q", got)
	}
	if r.claims.order.Len() != 1 {
		t.Errorf("%d cached claims", r.claims.order.Len())
	}
	if reads != 2 {
		t.Errorf("%d key reads for two projects", reads)
	}
	c.add(2 * time.Hour)
	if got := subject(refA, good); got != "" {
		t.Errorf("a cached token past its exp: subject %q", got)
	}
}

func TestClaimsCacheIsBounded(t *testing.T) {
	c := newClaimsCache(2)
	for i := range 3 {
		c.put([32]byte{byte(i)}, tokenClaims{subject: strconv.Itoa(i)})
	}
	if _, ok := c.get([32]byte{0}, time.Now()); ok || len(c.items) != 2 {
		t.Errorf("the oldest stayed; %d items", len(c.items))
	}
}

// TestFullQueueStaysUnderItsBytes uses requests as large as the proxy hands over.
func TestFullQueueStaysUnderItsBytes(t *testing.T) {
	store := logtest.New()
	r := New(Options{Sink: store})
	big := func(ref string) logs.Request {
		req := request(ref)
		req.Path, req.RawQuery = strings.Repeat("p", 4<<10), strings.Repeat("q", 8<<10)
		req.UserAgent, req.Referer = strings.Repeat("u", 1<<10), strings.Repeat("r", 2<<10)
		req.Bearer = strings.Repeat("b", 8<<10)
		return req
	}
	for i := range 20 {
		ref := strings.Repeat(string(rune('a'+i)), 20)
		for range 1000 {
			r.RecordRequest(big(ref))
		}
		if st := r.refs[ref]; st.bytes > defaultQueueBytes/4 {
			t.Fatalf("one project holds %d bytes", st.bytes)
		}
	}
	total := 0
	for i := range r.queue {
		total += size(&r.queue[i])
	}
	if total != r.bytes || total > defaultQueueBytes || total < defaultQueueBytes/2 {
		t.Errorf("queue holds %d bytes (counted %d)", total, r.bytes)
	}
	drain(r)
	if r.bytes != 0 {
		t.Errorf("%d bytes counted after the drain", r.bytes)
	}
}

func TestAFloodKeepsAnotherProjectsRows(t *testing.T) {
	store, c := logtest.New(), newClock()
	r := New(Options{Sink: store, Now: c.now})
	for range 100_000 {
		r.RecordRequest(request(refA))
	}
	for range 100 {
		r.RecordRequest(request(refB))
	}
	if n := r.refs[refA].queued; n != burst {
		t.Errorf("A queued %d, its burst is %d", n, burst)
	}
	drain(r)
	if n := len(store.Records(refB)); n != 100 {
		t.Fatalf("B has %d rows of 100", n)
	}
	// One notice a minute says how many of A's were dropped; B had none.
	r.notices(false)
	r.RecordRequest(request(refA)) // dropped: no time has passed
	r.notices(false)
	var notices []logs.Record
	for _, rec := range store.Records(refA) {
		if strings.HasPrefix(rec.Message, "supavise: ") {
			notices = append(notices, rec)
		}
	}
	if len(notices) != 1 {
		t.Fatalf("%d notices", len(notices))
	}
	if got, want := notices[0].Message, "supavise: dropped 99000 log records (rate limit)"; got != want ||
		notices[0].Severity != logs.Warning || notices[0].Stream != logs.Edge {
		t.Errorf("notice %+v", notices[0])
	}
	hydrated := notices[0]
	logs.Hydrate(&hydrated)
	if hydrated.Message != notices[0].Message {
		t.Errorf("hydration changed the notice: %q", hydrated.Message)
	}
	if len(store.Records(refB)) != 100 {
		t.Error("B was told of drops")
	}
	c.add(time.Minute)
	r.notices(false)
	if got := store.Records(refA); got[len(got)-1].Message != "supavise: dropped 1 log records (rate limit)" {
		t.Errorf("second notice %q", got[len(got)-1].Message)
	}
	// The rate comes back, and an idle project is forgotten.
	r.RecordRequest(request(refA))
	if r.refs[refA].queued != 1 {
		t.Error("the bucket did not refill")
	}
	drain(r)
	c.add(2 * time.Minute)
	r.notices(false)
	if len(r.refs) != 0 {
		t.Errorf("%d projects still held", len(r.refs))
	}
}

func TestQueueCountShare(t *testing.T) {
	r := New(Options{Sink: logtest.New(), Queue: 8})
	for range 10 {
		r.RecordRequest(request(refA))
	}
	if st := r.refs[refA]; st.queued != 2 || st.dropped != 8 {
		t.Errorf("queued %d, dropped %d", st.queued, st.dropped)
	}
}

func TestWorkerSurvivesAPanicAndDrains(t *testing.T) {
	store := logtest.New()
	r := New(Options{Sink: store, Functions: func(_ context.Context, ref string) ([]Function, error) {
		if ref == refA {
			panic("poisoned")
		}
		return []Function{{ID: fnID, Slug: "hello", Version: 1}}, nil
	}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	for _, ref := range []string{refA, refB} {
		req := request(ref)
		req.Service, req.Path = "functions", "/functions/v1/hello"
		r.RecordRequest(req)
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(store.Records(refB)) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the worker did not go on after a panic")
		}
		time.Sleep(time.Millisecond)
	}
	for range 100 {
		r.RecordRequest(request(refB))
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	if n := len(store.Records(refB)); n != 102 {
		t.Errorf("%d records of B after the drain", n)
	}
}

func TestRecordRequestWithoutAWorkerReturns(t *testing.T) {
	r := New(Options{Sink: logtest.New(), Queue: 4})
	done := make(chan struct{})
	go func() {
		for range 10_000 {
			r.RecordRequest(request(refA))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RecordRequest blocked")
	}
}

// TestASlowRegistryDoesNotHoldTheWorker: after a read that ran into its timeout nothing is read for a
// while, whatever the project or the kind, and the rows are written without it.
func TestASlowRegistryDoesNotHoldTheWorker(t *testing.T) {
	store, c := logtest.New(), newClock()
	reads := 0
	slow := func() error {
		reads++
		c.add(lookupTimeout)
		return context.DeadlineExceeded
	}
	r := New(Options{Sink: store, Now: c.now,
		Functions: func(context.Context, string) ([]Function, error) { return nil, slow() },
		Keys:      func(context.Context, string) (*secrets.ProjectKeys, error) { return nil, slow() },
	})
	send := func(n int) {
		for i := range n {
			req := request([]string{refA, refB}[i%2])
			req.Service, req.Path, req.Bearer = "functions", "/functions/v1/hello", "a.b.c"
			r.RecordRequest(req)
		}
		drain(r)
	}
	send(20)
	if reads != 1 {
		t.Errorf("%d reads for 20 requests behind a slow registry", reads)
	}
	if n := len(store.Records(refA)) + len(store.Records(refB)); n != 20 {
		t.Errorf("%d rows of 20", n)
	}
	c.add(slowPause)
	send(2)
	if reads != 2 {
		t.Errorf("%d reads after the pause", reads)
	}
}

// TestTheFloorCountsFromTheEndOfARead: a read just short of its timeout does not use up the floor.
func TestTheFloorCountsFromTheEndOfARead(t *testing.T) {
	c := newClock()
	reads := 0
	r := New(Options{Sink: logtest.New(), Now: c.now, Functions: func(context.Context, string) ([]Function, error) {
		reads++
		c.add(lookupTimeout - time.Millisecond)
		return nil, errors.New("refused")
	}})
	r.function(context.Background(), refA, "hello")
	c.add(time.Millisecond)
	r.function(context.Background(), refA, "hello")
	if reads != 1 {
		t.Errorf("%d reads", reads)
	}
}

func TestIdleCachesAreForgotten(t *testing.T) {
	k, err := secrets.NewProjectKeys(refA, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	c := newClock()
	r := New(Options{Sink: logtest.New(), Now: c.now,
		Functions: func(context.Context, string) ([]Function, error) { return nil, nil },
		Keys:      func(context.Context, string) (*secrets.ProjectKeys, error) { return k, nil },
	})
	r.function(context.Background(), refA, "hello")
	r.projectKeys(context.Background(), refA)
	r.notices(false)
	if len(r.functions) != 1 || len(r.keys) != 1 {
		t.Fatalf("%d lists, %d keys in use", len(r.functions), len(r.keys))
	}
	c.add(functionsIdle)
	r.notices(false)
	if len(r.functions) != 0 || len(r.keys) != 0 {
		t.Errorf("%d lists and %d keys still held", len(r.functions), len(r.keys))
	}
}

// TestALongPathKeepsItsRoute: padding a path must not blank it in the logs, nor lose the invocation.
func TestALongPathKeepsItsRoute(t *testing.T) {
	store := logtest.New()
	r := New(Options{Sink: store, Functions: func(context.Context, string) ([]Function, error) {
		return []Function{{ID: fnID, Slug: "hello", Version: 1}}, nil
	}})
	pad := strings.Repeat("a", 3000)
	req := request(refA)
	req.Status, req.KeyKind, req.Path = 401, "invalid", "/rest/v1/secrets/"+pad
	req.Referer = "https://app.example/" + pad
	r.RecordRequest(req)
	req = request(refA)
	req.Service, req.Path = "functions", "/functions/v1/hello/"+pad
	r.RecordRequest(req)
	drain(r)
	recs := store.Records(refA)
	if got := recs[0].Attrs["request.path"]; got != "/rest/v1/secrets/…" {
		t.Errorf("refused path %q", got)
	}
	if got := recs[0].Attrs["request.headers.referer"]; got != "https://app.example/…" {
		t.Errorf("referer %q", got)
	}
	calls := inStream(recs, logs.FunctionEdge)
	if len(calls) != 1 {
		t.Fatalf("%d invocation rows for a call with a long subpath", len(calls))
	}
	if want := "GET | 200 | https://" + req.Host + "/functions/v1/hello/…"; calls[0].Message != want {
		t.Errorf("message %q, want %q", calls[0].Message, want)
	}
}

func TestCutPath(t *testing.T) {
	jot := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.sig"
	for _, c := range []struct {
		in   string
		n    int
		want string
	}{
		{"/short", 64, "/short"},
		{"/a/b/" + jot, 24, "/a/b/…"},                   // a segment the cut splits goes whole
		{"/a/!" + strings.Repeat("z", 40), 24, "/a/!…"}, // as logs.Cut when that keeps more
		{strings.Repeat("z", 40), 24, "…"},
		{"/a/b", 2, ""},
	} {
		if got := CutPath(c.in, c.n); got != c.want || len(got) > c.n {
			t.Errorf("CutPath(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}

// TestRotatedTokenIsNoLongerVerified: the cache of verified tokens does not outlive the keys.
func TestRotatedTokenIsNoLongerVerified(t *testing.T) {
	k, err := secrets.NewProjectKeys(refA, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := secrets.NewProjectKeys(refA, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	store, c := logtest.New(), newClock()
	current := k
	r := New(Options{Sink: store, Now: c.now, Keys: func(context.Context, string) (*secrets.ProjectKeys, error) { return current, nil }})
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "user-1"}).SignedString([]byte(k.JWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	subject := func() string {
		req := request(refA)
		req.Bearer = token
		r.RecordRequest(req)
		drain(r)
		recs := store.Records(refA)
		return recs[len(recs)-1].Attrs["request.sb.jwt.authorization.payload.subject"]
	}
	if got := subject(); got != "user-1" {
		t.Fatalf("subject %q", got)
	}
	current = rotated
	c.add(keysTTL)
	if got := subject(); got != "" {
		t.Errorf("a token of the rotated-out secret still counts as verified: %q", got)
	}
}
