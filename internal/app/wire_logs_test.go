package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/supavise/supavise/internal/api"
	"github.com/supavise/supavise/internal/cluster"
	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/lifecycle"
	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/query"
	"github.com/supavise/supavise/internal/mesh"
	"github.com/supavise/supavise/internal/mesh/peerapi"
	"github.com/supavise/supavise/internal/projectconfig"
	"github.com/supavise/supavise/internal/proxy"
	"github.com/supavise/supavise/internal/registry"
	"github.com/supavise/supavise/internal/secrets"
	"github.com/supavise/supavise/internal/units"
)

const (
	logsRefA = "aaaaaaaaaaaaaaaaaaaa"
	logsRefB = "bbbbbbbbbbbbbbbbbbbb"
)

// logsNodeWire is a wire of a server with an open node: a Memory registry with the system project
// and two user projects, a real Engine, and a state directory of its own.
func logsNodeWire(t *testing.T) (*Wire, *registry.Memory, *secrets.ProjectKeys) {
	t.Helper()
	ctx := context.Background()
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Supervisor = config.SupervisorSystemd
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	sec, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	reg := registry.NewMemory()
	for _, p := range []registry.Project{
		{Ref: config.SystemRef, Name: "system"},
		{Ref: logsRefB, Name: "b", NodeID: "n1", Status: registry.StatusActiveHealthy},
		{Ref: logsRefA, Name: "a", NodeID: "n1", Status: registry.StatusActiveHealthy},
	} {
		if err := reg.CreateProject(ctx, &p); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := secrets.NewProjectKeys(logsRefA, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for name, v := range keys.Map() {
		sealed, err := sec.Seal([]byte(v))
		if err != nil {
			t.Fatal(err)
		}
		if err := reg.PutSecret(ctx, logsRefA, name, sealed); err != nil {
			t.Fatal(err)
		}
	}
	plane := lifecycle.NewPostgresPlane(cfg, nopSup{}, nopArts{}, reg, lifecycle.PlaneOptions{})
	eng := lifecycle.NewEngine(cfg, reg, sec, nopArts{}, plane, lifecycle.Options{NodeID: "n1"})
	node := &lifecycle.Node{
		Cfg: cfg, Registry: reg, Secrets: sec, Supervisor: nopSup{}, Artifacts: nopArts{}, Plane: plane, Engine: eng,
		Settings: projectconfig.NewManager(projectconfig.NewMemory(), sec, projectconfig.Options{}),
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := newWire(cfg, log, node, Options{}, &api.Deps{Store: api.NewMemoryStore()}, &proxy.Options{})
	return w, reg, keys
}

// runLogs runs the hook alone and returns its peer mux. The writers stop when the test ends.
func runLogs(t *testing.T, w *Wire) *mesh.Mux {
	t.Helper()
	mux := mesh.NewMux()
	if err := logsWiring(context.Background(), w, mux.Handle); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.stop)
	return mux
}

// startLogs starts the hook's runners; the returned func ends the daemon's context and waits for
// them, failing the test if one of them returned an error.
func startLogs(t *testing.T, w *Wire) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	g, gctx := errgroup.WithContext(ctx)
	w.start(g, gctx)
	return func() {
		t.Helper()
		cancel()
		if err := g.Wait(); err != nil {
			t.Fatalf("a loop of the log feature reached the daemon with an error: %v", err)
		}
	}
}

func askPeer(t *testing.T, mux *mesh.Mux, from, ref string, body any) (int, peerapi.LogsResult) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, peerapi.LogsPath(ref), bytes.NewReader(b))
	r = r.WithContext(mesh.WithPeer(r.Context(), mesh.Peer{Node: from}))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	var res peerapi.LogsResult
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, res
}

func peerQuery(sql string) peerapi.LogsRequest {
	return peerapi.LogsRequest{V: peerapi.LogsVersion, SQL: sql, Now: time.Now()}
}

const edgeRows = `select timestamp, event_message from logs where source = 'edge_logs' order by timestamp desc limit 10`

func TestLogsHookRunsAfterTheMeshHook(t *testing.T) {
	pos := map[string]int{}
	for i, h := range wireHooks {
		pos[h.name] = i
	}
	if _, ok := pos["logs"]; !ok || pos["logs"] <= pos["mesh"] {
		t.Fatalf("hooks %v", pos)
	}
}

// A Wire with no open node (the tests of other hooks) serves the peer route and starts nothing.
func TestLogsWiringWithoutAnOpenNodeStartsNothing(t *testing.T) {
	w := testWire(t)
	mux := runLogs(t, w)
	if len(w.runners) != 0 || len(w.stops) != 0 || w.API.Logs != nil || w.Proxy.Recorder != nil {
		t.Fatalf("started something: %d runners, %d stops", len(w.runners), len(w.stops))
	}
	if code, res := askPeer(t, mux, "n1", logsRefA, peerQuery(edgeRows)); code != 200 || res.Unavailable["edge_logs"] != query.PeerDisabled {
		t.Fatalf("%d %+v", code, res)
	}
}

func TestLogsDisabledLeavesTheAPIWithoutLogs(t *testing.T) {
	w, _, _ := logsNodeWire(t)
	w.Cfg.Logs.Enabled = false
	mux := runLogs(t, w)
	if w.API.Logs != nil || w.Proxy.Recorder != nil {
		t.Fatal("disabled logs were wired into the API or the proxy")
	}
	// A server that never collected anything has nothing to expire and no collector to tell.
	if len(w.runners) != 0 || len(w.stops) != 0 {
		t.Fatalf("%d runners, %d stops", len(w.runners), len(w.stops))
	}
	if _, err := os.Stat(logs.StoreDir(w.Cfg.StateDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a log store was created: %v", err)
	}
	if code, res := askPeer(t, mux, "n1", logsRefA, peerQuery(edgeRows)); code != 200 || res.Unavailable["postgres_logs"] != query.PeerDisabled {
		t.Fatalf("%d %+v", code, res)
	}
	if code, _ := askPeer(t, mux, "n2", logsRefA, peerQuery(edgeRows)); code != http.StatusForbidden {
		t.Fatalf("a node that does not lead was answered: %d", code)
	}
}

func TestLogsDisabledStillExpiresWhatWasKept(t *testing.T) {
	w, _, _ := logsNodeWire(t)
	w.Cfg.Logs.Enabled = false
	old := filepath.Join(logs.GatewayDir(w.Cfg.StateDir), logsRefA, "edge_logs")
	if err := os.MkdirAll(old, 0o750); err != nil {
		t.Fatal(err)
	}
	segment := filepath.Join(old, time.Now().Add(-30*24*time.Hour).UTC().Format("2006010215")+"-0.jsonl")
	if err := os.WriteFile(segment, []byte("{}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	runLogs(t, w)
	stop := startLogs(t, w)
	eventually(t, "the old segment to be deleted", func() bool {
		_, err := os.Stat(segment)
		return errors.Is(err, os.ErrNotExist)
	})
	stop()
	ctl, err := logs.ReadControl(logs.ControlPath(w.Cfg.StateDir))
	if err != nil || ctl.Enabled {
		t.Fatalf("control %+v, %v: the collector must be told that logs are off", ctl, err)
	}
	if w.API.Logs != nil || w.Proxy.Recorder != nil {
		t.Fatal("disabled logs were wired into the API or the proxy")
	}
}

func TestLogsControlOnTheLeaderAndOnAFollower(t *testing.T) {
	w, reg, _ := logsNodeWire(t)
	ctx := context.Background()
	if err := reg.CreateNode(ctx, &registry.Node{Name: "second", State: registry.NodeActive}); err != nil {
		t.Fatal(err)
	}
	identifier := registry.ReplicaIdentifier(logsRefA, "local", "abcdef")
	if err := reg.CreateReplica(ctx, &registry.Replica{Identifier: identifier, Ref: logsRefA, NodeID: "n2"}); err != nil {
		t.Fatal(err)
	}
	w.Cfg.Logs.RetentionDays, w.Cfg.Logs.MaxProjectMB, w.Cfg.Logs.MaxTotalMB = 3, 100, 1000
	runLogs(t, w)

	ctl, err := logs.ReadControl(logs.ControlPath(w.Cfg.StateDir))
	if err != nil {
		t.Fatal(err)
	}
	if !ctl.Enabled || ctl.NodeID != "n1" || !slices.Equal(ctl.Refs, []string{logsRefA, logsRefB}) || len(ctl.Identifiers) != 0 ||
		ctl.RetentionSeconds != 3*24*3600 || ctl.MaxProjectBytes != 50<<20 || ctl.MaxTotalBytes != 500<<20 ||
		time.Since(ctl.Generated) > time.Minute || ctl.PoolerStructured() {
		t.Fatalf("control of the leader: %+v", ctl)
	}
	fi, err := os.Stat(logs.ControlDir(w.Cfg.StateDir))
	if err != nil || fi.Mode().Perm() != 0o750 {
		t.Fatalf("control directory: %v, %v", fi.Mode(), err)
	}
	if _, err := os.Stat(logs.JournalDir(w.Cfg.StateDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the daemon made the collector's directory: %v", err)
	}

	// A follower reads its replica of the registry and names its replica's database.
	f, freg, _ := logsNodeWire(t)
	if err := freg.CreateNode(ctx, &registry.Node{Name: "second", State: registry.NodeActive}); err != nil {
		t.Fatal(err)
	}
	if err := freg.CreateReplica(ctx, &registry.Replica{Identifier: identifier, Ref: logsRefA, NodeID: "n2"}); err != nil {
		t.Fatal(err)
	}
	Provide[cluster.Membership](f, cluster.NewStatic(cluster.Snapshot{
		Self: registry.Node{ID: "n2"}, Leader: "n1", Role: cluster.RoleFollower,
		Nodes: []registry.Node{{ID: "n1"}, {ID: "n2"}},
	}))
	runLogs(t, f)
	ctl, err = logs.ReadControl(logs.ControlPath(f.Cfg.StateDir))
	if err != nil {
		t.Fatal(err)
	}
	if ctl.NodeID != "n2" || !slices.Equal(ctl.Refs, []string{logsRefA, logsRefB}) ||
		len(ctl.Identifiers) != 1 || ctl.Identifiers[logsRefA] != identifier {
		t.Fatalf("control of the follower: %+v", ctl)
	}
}

// brokenLogsRegistry fails or panics when the projects are listed.
type brokenLogsRegistry struct {
	registry.Registry
	err   error
	panic bool
}

func (r *brokenLogsRegistry) ListProjects(ctx context.Context) ([]registry.Project, error) {
	if r.panic {
		panic("registry")
	}
	if r.err != nil {
		return nil, r.err
	}
	return r.Registry.ListProjects(ctx)
}

func TestLogsControlKeepsTheLastFileWhenTheRegistryFails(t *testing.T) {
	w, reg, _ := logsNodeWire(t)
	broken := &brokenLogsRegistry{Registry: reg}
	now := time.Now()
	c := &logsControl{cfg: w.Cfg, reg: broken, self: "n1", log: w.Log, now: func() time.Time { return now }}
	if err := os.MkdirAll(logs.ControlDir(w.Cfg.StateDir), 0o750); err != nil {
		t.Fatal(err)
	}
	if keep, ok := c.keep(logsRefA); keep || ok {
		t.Fatalf("before any read: keep %v ok %v", keep, ok)
	}
	c.refresh(context.Background())
	first, err := os.ReadFile(logs.ControlPath(w.Cfg.StateDir))
	if err != nil {
		t.Fatal(err)
	}
	if keep, ok := c.keep(logsRefA); !keep || !ok {
		t.Fatalf("a registered project: keep %v ok %v", keep, ok)
	}
	if keep, ok := c.keep("cccccccccccccccccccc"); keep || !ok {
		t.Fatalf("an unregistered project: keep %v ok %v", keep, ok)
	}

	now = now.Add(2 * time.Minute)
	broken.err = errors.New("down")
	c.refresh(context.Background())
	broken.err, broken.panic = nil, true
	c.refresh(context.Background())
	second, err := os.ReadFile(logs.ControlPath(w.Cfg.StateDir))
	if err != nil || !bytes.Equal(first, second) {
		t.Fatalf("a failed read rewrote the control file: %v\n%s", err, second)
	}
	if keep, ok := c.keep("cccccccccccccccccccc"); keep || ok {
		t.Fatalf("a stale read must delete nothing: keep %v ok %v", keep, ok)
	}

	c.stop()
	broken.panic = false
	c.refresh(context.Background())
	if third, _ := os.ReadFile(logs.ControlPath(w.Cfg.StateDir)); !bytes.Equal(first, third) {
		t.Fatal("the control file was written after stop")
	}
}

// countedSubscriptions counts the calls of Subscribe: on a writable Postgres registry each one keeps
// a connection of the daemon's small pool for as long as it lasts.
type countedSubscriptions struct {
	registry.Registry
	n atomic.Int32
}

func (r *countedSubscriptions) Subscribe(ctx context.Context) (<-chan registry.Change, error) {
	r.n.Add(1)
	return r.Registry.Subscribe(ctx)
}

func TestLogsControlFollowsTheRegistryWithoutHoldingAConnection(t *testing.T) {
	every := logsControlEvery
	logsControlEvery = 10 * time.Millisecond
	t.Cleanup(func() { logsControlEvery = every })
	w, reg, _ := logsNodeWire(t)
	counted := &countedSubscriptions{Registry: reg}
	w.Node.Registry = counted
	runLogs(t, w)
	stop := startLogs(t, w)
	added := "dddddddddddddddddddd"
	if err := reg.CreateProject(context.Background(), &registry.Project{Ref: added, Name: "d", NodeID: "n1"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the new project in the control file", func() bool {
		ctl, err := logs.ReadControl(logs.ControlPath(w.Cfg.StateDir))
		return err == nil && slices.Contains(ctl.Refs, added)
	})
	stop()
	if n := counted.n.Load(); n != 0 {
		t.Fatalf("the log hook subscribed to the registry %d times", n)
	}
}

// hungLogsRegistry never answers the list of projects.
type hungLogsRegistry struct{ registry.Registry }

func (hungLogsRegistry) ListProjects(ctx context.Context) ([]registry.Project, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A registry that does not answer is reported; a daemon that stops meanwhile is not.
func TestLogsControlReportsARegistryThatHangs(t *testing.T) {
	timeout := logsReadTimeout
	logsReadTimeout = 20 * time.Millisecond
	t.Cleanup(func() { logsReadTimeout = timeout })
	w, reg, _ := logsNodeWire(t)
	var out bytes.Buffer
	c := &logsControl{cfg: w.Cfg, reg: hungLogsRegistry{reg}, self: "n1", log: slog.New(slog.NewTextHandler(&out, nil)), now: time.Now}

	stopping, cancel := context.WithCancel(context.Background())
	cancel()
	c.refresh(stopping)
	if out.Len() != 0 {
		t.Fatalf("a stopping daemon warned: %s", out.String())
	}
	c.refresh(context.Background())
	if !strings.Contains(out.String(), "the registry could not be read") {
		t.Fatalf("a read that timed out was not reported: %q", out.String())
	}
}

func TestLogsStayOffWhenTheStoreCannotBeOpened(t *testing.T) {
	w, _, _ := logsNodeWire(t)
	if err := os.WriteFile(logs.StoreDir(w.Cfg.StateDir), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	mux := runLogs(t, w)
	if w.API.Logs != nil || w.Proxy.Recorder != nil || len(w.runners) != 0 || len(w.stops) != 0 {
		t.Fatalf("logs were wired over a store that does not open: %d runners", len(w.runners))
	}
	if len(w.off) != 0 {
		t.Fatalf("off lists the parts of a cluster, not this: %v", w.off)
	}
	if code, res := askPeer(t, mux, "n1", logsRefA, peerQuery(edgeRows)); code != 200 || res.Unavailable["edge_logs"] != query.PeerDisabled {
		t.Fatalf("%d %+v", code, res)
	}
}

func TestLogsLoopsGiveTheDaemonNoError(t *testing.T) {
	w, reg, _ := logsNodeWire(t)
	w.Node.Registry = &brokenLogsRegistry{Registry: reg, err: errors.New("down")}
	runLogs(t, w)
	if len(w.runners) != 1 || w.runners[0].name != "logs" {
		t.Fatalf("runners %+v", w.runners)
	}
	stop := startLogs(t, w)
	stop()

	writers := &logsWriters{log: w.Log}
	writers.ctx, writers.cancel = context.WithCancel(context.Background())
	writers.start("failing", func(context.Context) error { return errors.New("boom") })
	writers.start("panicking", func(context.Context) error { panic("boom") })
	writers.stop()
	writers.start("late", func(context.Context) error { t.Error("started after stop"); return nil })
	writers.wg.Wait()
}

// A request of the proxy is answered by the API's querier and by the peer route, with the project's
// secrets replaced; one that arrives while the daemon drains is kept too.
func TestLogsRecordsWhatTheProxyServes(t *testing.T) {
	w, _, keys := logsNodeWire(t)
	mux := runLogs(t, w)
	if w.API.Logs == nil || w.Proxy.Recorder == nil {
		t.Fatal("logs are enabled and were not wired")
	}
	stop := startLogs(t, w)
	record := func(path string) {
		w.Proxy.Recorder.RecordRequest(logs.Request{
			Time: time.Now(), Ref: logsRefA, Database: logsRefA, RequestID: "r1", Method: "GET",
			Host: logsRefA + ".api.example.com", Path: path, Status: 200, Service: "rest", ClientIP: "192.0.2.1",
		})
	}
	record("/rest/v1/" + keys.DBPassword)
	ask := func() logs.QueryResult {
		return w.API.Logs.Query(context.Background(), logs.QueryRequest{Ref: logsRefA, Home: "n1", User: "u", SQL: edgeRows})
	}
	var res logs.QueryResult
	eventually(t, "the request in the answer", func() bool { res = ask(); return len(res.Rows) == 1 })
	if res.Error != "" {
		t.Fatal(res.Error)
	}
	msg, _ := res.Rows[0]["event_message"].(string)
	if !strings.Contains(msg, "/rest/v1/") || strings.Contains(msg, keys.DBPassword) {
		t.Fatalf("message %q", msg)
	}
	code, part := askPeer(t, mux, "n1", logsRefA, peerQuery(edgeRows))
	if code != 200 || len(part.Partial) == 0 || len(part.Unavailable) != 0 || bytes.Contains(part.Partial, []byte(keys.DBPassword)) {
		t.Fatalf("%d %+v %s", code, part, part.Partial)
	}
	if code, _ := askPeer(t, mux, "n1", logsRefA, peerapi.LogsRequest{V: 99, SQL: edgeRows}); code == 200 || code == http.StatusNotFound {
		t.Fatalf("another version answered %d", code)
	}
	if code, _ := askPeer(t, mux, "n1", logsRefA, peerQuery(strings.Repeat(" ", peerapi.LogsRequestMax))); code != http.StatusBadRequest {
		t.Fatalf("an oversized request answered %d", code)
	}
	// The journal streams have no collector here.
	got := w.API.Logs.Query(context.Background(), logs.QueryRequest{
		Ref: logsRefA, Home: "n1", User: "u", SQL: `select event_message from logs where source = 'postgres_logs' limit 5`,
	})
	if !strings.Contains(got.Error, "system converge") {
		t.Fatalf("postgres_logs without a collector: %+v", got)
	}

	stop() // the daemon's context ends; the proxy still serves until Serve returns
	record("/rest/v1/during-drain")
	w.stop()
	w.stops = nil
	dir := filepath.Join(logs.GatewayDir(w.Cfg.StateDir), logsRefA, "edge_logs")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var all []byte
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, b...)
	}
	if !bytes.Contains(all, []byte("during-drain")) {
		t.Fatalf("a request served during the drain was lost:\n%s", all)
	}
}

func TestLogsSecretsAreTheProjectsKeysAndSavedSecrets(t *testing.T) {
	w, _, keys := logsNodeWire(t)
	ctx := context.Background()
	const smtp = "smtp-password-of-this-project-123"
	if _, err := w.Node.Settings.Patch(ctx, logsRefA, projectconfig.Auth, map[string]any{
		"smtp_host": "smtp.example.com", "smtp_port": "587", "smtp_user": "mailer", "smtp_pass": smtp,
		"smtp_admin_email": "admin@example.com", "smtp_sender_name": "Admin",
	}, projectconfig.CrossContext{}); err != nil {
		t.Fatal(err)
	}
	values, err := logsSecrets(w.Node)(ctx, logsRefA)
	if err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]string{
		"jwt secret": keys.JWTSecret, "anon key": keys.AnonKey, "service key": keys.ServiceRoleKey, "secret key": keys.SecretKey,
		"database password": keys.DBPassword, "admin password": keys.AdminPassword, "smtp password": smtp,
	} {
		if !slices.Contains(values, v) {
			t.Errorf("the %s is not among them", name)
		}
	}
	if slices.Contains(values, "mailer") || slices.Contains(values, "") {
		t.Error("a setting that is no secret, or an empty value, is among them")
	}
	// A project whose secrets cannot be read gets no answer.
	if _, err := logsSecrets(w.Node)(ctx, "cccccccccccccccccccc"); err == nil {
		t.Error("an unknown project had secrets")
	}
	if _, err := logsSecrets(w.Node)(ctx, logsRefB); err == nil {
		t.Error("a project with no stored credentials had secrets")
	}
}

// The private parts of the signing keys are secrets of the project, and a project whose signing keys
// cannot be read gets no answer.
func TestLogsSecretsCoverTheSigningKeys(t *testing.T) {
	w, reg, _ := logsNodeWire(t)
	ctx := context.Background()
	key, err := secrets.GenerateSigningKey(logsRefA, secrets.AlgRS256, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	set, err := secrets.NewSigningSetFor(logsRefA, key, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	put := func(name string, plain []byte) {
		t.Helper()
		sealed, err := w.Node.Secrets.Seal(plain)
		if err != nil {
			t.Fatal(err)
		}
		if err := reg.PutSecret(ctx, logsRefA, name, sealed); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range set.Records() {
		b, err := secrets.MarshalSigningKey(r)
		if err != nil {
			t.Fatal(err)
		}
		put(secrets.SigningSecretName(r.ID), b)
	}
	var jwk map[string]any
	if err := json.Unmarshal(key.PrivateJWK, &jwk); err != nil {
		t.Fatal(err)
	}
	values, err := logsSecrets(w.Node)(ctx, logsRefA)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"d", "p", "q", "dp", "dq", "qi"} {
		v, _ := jwk[part].(string)
		if v == "" || !slices.Contains(values, v) {
			t.Errorf("the private part %q is not among them", part)
		}
	}
	if public, _ := jwk["n"].(string); public == "" || slices.Contains(values, public) {
		t.Error("the public modulus is among them")
	}

	put(secrets.SigningSecretName("broken"), []byte("not a key"))
	if values, err := logsSecrets(w.Node)(ctx, logsRefA); err == nil {
		t.Errorf("a project with unreadable signing keys had %d secrets", len(values))
	}
}

type poolerSup struct {
	nopSup
	st  units.Status
	err error
}

func (s poolerSup) Status(_ context.Context, unit string) (units.Status, error) {
	if unit != config.UnitName(config.SvcSupavisor, "") {
		return units.Status{}, errors.New("asked about " + unit)
	}
	return s.st, s.err
}

// The pooler is collected only once the running one started with the environment that asks for JSON.
func TestPoolerJSONNeedsARestartAfterTheEnvironmentAsksForIt(t *testing.T) {
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Supervisor = config.SupervisorSystemd
	path := units.FilesFor(cfg, units.Spec{Service: config.SvcSupavisor}).Env
	written := time.Now().Add(-time.Hour).Truncate(time.Second)
	render := func(env map[string]string) {
		t.Helper()
		b, err := units.FormatEnv(env)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, written, written); err != nil {
			t.Fatal(err)
		}
	}
	ask := func(sup units.Supervisor) (bool, time.Time) { return poolerJSON(context.Background(), cfg, sup) }
	started := written.Add(time.Minute)
	running := poolerSup{st: units.Status{State: units.StateActive, Since: started}}

	if ok, _ := ask(running); ok {
		t.Fatal("no environment file yet")
	}
	render(map[string]string{"PORT": "4000"})
	if ok, _ := ask(running); ok {
		t.Fatal("a pooler that writes text")
	}
	render(map[string]string{"PORT": "4000", poolerLogFormatEnv: poolerLogFormatJSON})
	if ok, since := ask(running); !ok || !since.Equal(started) {
		t.Fatalf("a restarted pooler: %v %v", ok, since)
	}
	for name, sup := range map[string]units.Supervisor{
		"started before the file":   poolerSup{st: units.Status{State: units.StateActive, Since: written.Add(-time.Minute)}},
		"not running":               poolerSup{st: units.Status{State: units.StateInactive, Since: started}},
		"no start time":             poolerSup{st: units.Status{State: units.StateActive}},
		"the supervisor is unknown": poolerSup{st: running.st, err: errors.New("bus")},
		"no supervisor":             nil,
	} {
		if ok, since := ask(sup); ok || !since.IsZero() {
			t.Errorf("%s: %v %v", name, ok, since)
		}
	}
	cfg.Supervisor = config.SupervisorExec
	if ok, _ := ask(running); ok {
		t.Error("without systemd")
	}
}

func TestLogsAvailabilityWithoutSystemd(t *testing.T) {
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Supervisor = config.SupervisorExec
	a := logsAvailability(cfg)
	if got := a.Unavailable(logs.Postgres); got != whyNotSystemd {
		t.Fatalf("postgres: %q", got)
	}
	if got := a.Unavailable(logs.Edge); got != "" {
		t.Fatalf("edge: %q", got)
	}
	cfg.Supervisor = config.SupervisorSystemd
	if got := logsAvailability(cfg).Unavailable(logs.Postgres); !strings.Contains(got, "not installed") {
		t.Fatalf("no status file: %q", got)
	}
}

func TestLogsAvailabilityWhenTheDiskIsFull(t *testing.T) {
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Supervisor = config.SupervisorSystemd
	dropping := false
	a := diskAvailability{logsAvailability(cfg), func() bool { return dropping }}
	if got := a.Unavailable(logs.Edge); got != "" {
		t.Fatalf("with room: %q", got)
	}
	dropping = true
	for _, s := range []logs.Stream{logs.Edge, logs.FunctionEdge, logs.Realtime} {
		if got := a.Unavailable(s); got != whyDiskLow {
			t.Errorf("%s: %q", s, got)
		}
	}
	// The journal's streams are the collector's to say.
	if got := a.Unavailable(logs.Postgres); !strings.Contains(got, "not installed") {
		t.Errorf("postgres: %q", got)
	}
}

func TestLogsPeersListsTheOtherNodesAndCallsThem(t *testing.T) {
	members := cluster.NewStatic(cluster.Snapshot{
		Self: registry.Node{ID: "n1"}, Leader: "n1", Role: cluster.RoleLeader,
		Nodes: []registry.Node{{ID: "n1", Name: "one", State: registry.NodeActive}, {ID: "n2", Name: "two", State: registry.NodeFenced}},
	})
	m := &logsMesh{connected: "n2"}
	p := logsPeers{mesh: m, members: members}
	nodes, err := p.Nodes(context.Background())
	if err != nil || len(nodes) != 1 || nodes[0] != (query.Node{ID: "n2", Name: "two", State: "fenced", Connected: true}) {
		t.Fatalf("%+v %v", nodes, err)
	}
	res, err := p.Query(context.Background(), "n2", logsRefA, peerQuery(edgeRows))
	if err != nil || !res.Truncated || m.call != "n2 POST "+peerapi.LogsPath(logsRefA) {
		t.Fatalf("%+v %v %q", res, err, m.call)
	}
	m.err = &mesh.RemoteError{Node: "n2", Status: http.StatusNotFound}
	var remote *mesh.RemoteError
	if res, err := p.Query(context.Background(), "n2", logsRefA, peerQuery(edgeRows)); res != nil || !errors.As(err, &remote) {
		t.Fatalf("%+v %v", res, err)
	}
}

type logsMesh struct {
	mesh.Mesh
	connected, call string
	err             error
}

func (m *logsMesh) Connected(node string) bool { return node == m.connected }

func (m *logsMesh) Call(_ context.Context, node, method, path string, _, out any) error {
	m.call = node + " " + method + " " + path
	if m.err != nil {
		return m.err
	}
	out.(*peerapi.LogsResult).Truncated = true
	return nil
}
