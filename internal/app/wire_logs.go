package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/supavise/supavise/internal/api"
	"github.com/supavise/supavise/internal/cluster"
	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/lifecycle"
	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/edge"
	"github.com/supavise/supavise/internal/logs/query"
	"github.com/supavise/supavise/internal/logs/store"
	"github.com/supavise/supavise/internal/mesh"
	"github.com/supavise/supavise/internal/mesh/peerapi"
	"github.com/supavise/supavise/internal/projectconfig"
	"github.com/supavise/supavise/internal/registry"
	"github.com/supavise/supavise/internal/secrets"
	"github.com/supavise/supavise/internal/units"
)

// The log feature's part of the daemon (internal/logs): the proxy's requests are written to the
// gateway class of the log store, the log collector (a process of its own) is told what it needs in
// the control file, and the Management API and the leader's peers are answered from both classes.
// It runs on every node, with or without a cluster.
//
// Nothing here can stop the daemon: a store that cannot be opened leaves logs off with a warning,
// and the background loops log their own errors and recover their panics.
func init() {
	wireHooks = append(wireHooks, struct {
		name string
		fn   func(ctx context.Context, w *Wire) error
	}{"logs", wireLogs}) // after the mesh hook, whose sessions and peer API it uses
}

// logsControlEvery is how often the control file is written, and logsReadTimeout bounds one read of
// the registry and the pooler's state. Variables so that tests can shorten them.
var (
	logsControlEvery = 5 * time.Second
	logsReadTimeout  = 10 * time.Second
)

const (
	// A registry read older than this says nothing about which projects are gone.
	logsKeepFresh = 60 * time.Second

	// The pooler writes one JSON object a line when its unit is rendered with this (internal/fleet).
	poolerLogFormatEnv  = "SUPAVISOR_LOG_FORMAT"
	poolerLogFormatJSON = "json"

	whyNotSystemd = "this server does not run its services under systemd, so their logs are not collected"
)

func wireLogs(ctx context.Context, w *Wire) error { return logsWiring(ctx, w, mesh.Handle) }

// logsWiring is wireLogs with the registration of peer endpoints as a parameter.
func logsWiring(ctx context.Context, w *Wire, handle func(pattern string, fn mesh.HandlerFunc)) error {
	// The leader asks every node for its part, so a node answers also when its logs are off. The
	// engine is set below, before the peer server starts.
	var engine *query.Engine
	if members, ok := Get[cluster.Membership](w); ok {
		handle("POST "+peerapi.PathLogs, mesh.RequireLeader(members, logsPeerHandler(func() *query.Engine { return engine })))
	}
	if w.Node.Engine == nil || w.Node.Secrets == nil {
		return nil // no open node: there is nothing to record or to read
	}
	cfg, log := w.Cfg, w.Log.With("component", "logs")
	state := cfg.StateDir
	if !cfg.Logs.Enabled {
		// With logs off, what was kept while they were on still expires, and the collector is told.
		if _, err := os.Stat(logs.StoreDir(state)); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
	}

	self := selfOf(w)
	control := &logsControl{
		cfg: cfg, reg: w.Node.Registry, self: self, log: log, now: time.Now,
		pooler: func(ctx context.Context) (bool, time.Time) { return poolerJSON(ctx, cfg, w.Node.Supervisor) },
	}
	gateway, err := openGatewayStore(cfg, control.keep, log)
	if err != nil {
		log.Warn("the log store cannot be opened; logs stay off until the daemon restarts", "dir", logs.StoreDir(state), "error", err)
		return nil
	}
	// The file is there before the daemon serves: the collector reads it, and so does the check of
	// what this server collects.
	control.refresh(ctx)

	var recorder *edge.Recorder
	if cfg.Logs.Enabled {
		recorder = edge.New(edge.Options{
			Sink:      gateway,
			Functions: logsFunctions(w.API.Store),
			Keys:      w.Node.Engine.Keys,
			Log:       log,
		})
		o := query.Options{
			Source:    store.OpenReader(gateway.Flush, logs.GatewayDir(state), logs.JournalDir(state)),
			Avail:     diskAvailability{logsAvailability(cfg), gateway.Dropping},
			Self:      self,
			Secrets:   logsSecrets(w.Node),
			Retention: cfg.Logs.Retention(),
			Log:       log,
		}
		if m, ok := Get[mesh.Mesh](w); ok && m != nil {
			if members, ok := Get[cluster.Membership](w); ok {
				o.Peers = logsPeers{mesh: m, members: members}
			}
		}
		engine = query.New(o)
		w.Proxy.Recorder = recorder
		w.API.Logs = engine
	}

	// The writers outlive the daemon's context: the proxy keeps serving while lifecycle operations
	// drain, and those requests are recorded too. They end when Serve returns, after the proxy.
	writers := &logsWriters{log: log}
	writers.ctx, writers.cancel = context.WithCancel(context.WithoutCancel(ctx))
	w.Go("logs", func(ctx context.Context) error {
		writers.start("log store", gateway.Run)
		if recorder != nil {
			writers.start("request recorder", recorder.Run)
		}
		control.run(ctx)
		return nil
	})
	w.OnStop(func() {
		writers.stop()
		control.stop()
		if err := gateway.Close(); err != nil {
			log.Warn("closing the log store", "error", err)
		}
	})
	return nil
}

// openGatewayStore opens the writer of the gateway class, creating the store's directories on a
// host that `supavise system converge` has not prepared. The journal directory is not created: it
// belongs to the collector's user, which only converge can make.
func openGatewayStore(cfg *config.Config, keep func(ref string) (bool, bool), log *slog.Logger) (*store.Store, error) {
	state := cfg.StateDir
	for _, dir := range []string{logs.StoreDir(state), logs.GatewayDir(state), logs.ControlDir(state)} {
		err := os.Mkdir(dir, 0o750)
		switch {
		case err == nil:
			// The umask must not take the group's read away: the collector reads the control file.
			if err := os.Chmod(dir, 0o750); err != nil {
				return nil, err
			}
		case errors.Is(err, fs.ErrExist):
			fi, err := os.Stat(dir)
			if err != nil {
				return nil, err
			}
			if !fi.IsDir() {
				return nil, fmt.Errorf("%s is not a directory", dir)
			}
		default:
			return nil, err
		}
	}
	var streams []logs.Stream
	for _, s := range logs.Streams() {
		if !logs.FromJournal(s) {
			streams = append(streams, s)
		}
	}
	return store.Open(store.Options{
		Root: logs.GatewayDir(state), Streams: streams,
		Retention:       cfg.Logs.Retention(),
		MaxProjectBytes: cfg.Logs.ProjectClassBytes(),
		MaxTotalBytes:   cfg.Logs.TotalClassBytes(),
		Keep:            keep,
		Log:             log,
	})
}

// logsWriters runs the loops that write the gateway class, on a context of their own.
type logsWriters struct {
	log    *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	stopped bool
	wg      sync.WaitGroup
}

// start runs fn until stop. A fn that fails or panics ends alone.
func (l *logsWriters) start(name string, fn func(context.Context) error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped {
		return
	}
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		defer func() {
			if p := recover(); p != nil {
				l.log.Error("logs: panic", "in", name, "panic", p)
			}
		}()
		if err := fn(l.ctx); err != nil && !errors.Is(err, context.Canceled) {
			l.log.Warn("logs: stopped", "what", name, "error", err)
		}
	}()
}

// stop ends the loops and waits for them: the recorder writes what is still queued.
func (l *logsWriters) stop() {
	l.mu.Lock()
	l.stopped = true
	l.mu.Unlock()
	l.cancel()
	l.wg.Wait()
}

// logsControl writes the control file of the collector from the registry (on a follower, its
// replica of it) and tells the gateway store which projects are still registered.
type logsControl struct {
	cfg    *config.Config
	reg    registry.Registry
	self   string
	pooler func(ctx context.Context) (bool, time.Time)
	now    func() time.Time
	log    *slog.Logger

	mu      sync.Mutex
	refs    map[string]bool
	read    time.Time // of the last registry read that succeeded
	warned  time.Time
	stopped bool
}

// run writes the file every logsControlEvery until ctx ends. It does not Subscribe to the registry:
// on the leader a subscription keeps one of the few connections of the registry's pool
// (lifecycle.RegistryDSN) for as long as the daemon runs, and the proxy, the replica controller, the
// forwarders and the idle branches each keep one already. Nothing needs a change sooner than the
// next write: the collector waits for it before it drops the line of a project it does not know.
func (c *logsControl) run(ctx context.Context) {
	tick := time.NewTicker(logsControlEvery)
	defer tick.Stop()
	for {
		c.refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// refresh reads the registry and writes the control file. A read that fails writes nothing, so that
// the file's Generated says how old its list of projects is.
func (c *logsControl) refresh(ctx context.Context) {
	defer func() {
		if p := recover(); p != nil {
			c.log.Error("logs: panic writing the control file", "panic", p)
		}
	}()
	read, cancel := context.WithTimeout(ctx, logsReadTimeout)
	defer cancel()
	ctl, err := c.control(read)
	if err != nil {
		if ctx.Err() == nil { // a read that timed out is reported, a daemon that stops is not
			c.warn("logs: the registry could not be read for the log collector", err)
		}
		return
	}
	refs := make(map[string]bool, len(ctl.Refs))
	for _, ref := range ctl.Refs {
		refs[ref] = true
	}
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	c.refs, c.read = refs, ctl.Generated
	err = logs.WriteControl(logs.ControlPath(c.cfg.StateDir), ctl)
	c.mu.Unlock()
	if err != nil {
		c.warn("logs: the control file of the log collector could not be written", err)
	}
}

// control builds the control file. Generated is taken before the read: a project registered while
// it runs is then newer than the file, and the collector waits for the next one.
func (c *logsControl) control(ctx context.Context) (logs.Control, error) {
	at := c.now().UTC()
	projects, err := c.reg.ListProjects(ctx)
	if err != nil {
		return logs.Control{}, err
	}
	replicas, err := c.reg.ListReplicasOn(ctx, c.self)
	if err != nil {
		return logs.Control{}, err
	}
	ctl := logs.Control{
		Generated: at, Enabled: c.cfg.Logs.Enabled, NodeID: c.self,
		Refs:             []string{},
		RetentionSeconds: int64(c.cfg.Logs.Retention() / time.Second),
		MaxProjectBytes:  c.cfg.Logs.ProjectClassBytes(),
		MaxTotalBytes:    c.cfg.Logs.TotalClassBytes(),
	}
	home := map[string]string{}
	for _, p := range projects {
		if secrets.ValidRef(p.Ref) { // not the system project
			ctl.Refs = append(ctl.Refs, p.Ref)
			home[p.Ref] = p.NodeID
		}
	}
	slices.Sort(ctl.Refs)
	for _, r := range replicas {
		// A replica that was promoted is its project's database now.
		if r.IsSystemStandby() || home[r.Ref] == "" || home[r.Ref] == c.self {
			continue
		}
		if ctl.Identifiers == nil {
			ctl.Identifiers = map[string]string{}
		}
		ctl.Identifiers[r.Ref] = r.Identifier
	}
	if c.pooler != nil {
		ctl.PoolerJSON, ctl.PoolerJSONSince = c.pooler(ctx)
	}
	return ctl, nil
}

// keep is store.Options.Keep: only a recent registry read says that a project is gone.
func (c *logsControl) keep(ref string) (keep, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.read.IsZero() || c.now().Sub(c.read) >= logsKeepFresh {
		return false, false
	}
	return c.refs[ref], true
}

// stop ends the writing of the file.
func (c *logsControl) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = true
}

// warn logs at most once a minute.
func (c *logsControl) warn(what string, err error) {
	c.mu.Lock()
	now := c.now()
	quiet := !c.warned.IsZero() && now.Sub(c.warned) < time.Minute
	if !quiet {
		c.warned = now
	}
	c.mu.Unlock()
	if !quiet {
		c.log.Warn(what, "error", err)
	}
}

// poolerJSON reports whether the running connection pooler writes JSON, and since when. It does
// when the environment its unit was last rendered with asks for it and the pooler started after
// that file was written: until the restart that follows a change, the running one still has the old
// environment, and may be writing text, which must not be parsed (logs.Control.PoolerJSONSince).
func poolerJSON(ctx context.Context, cfg *config.Config, sup units.Supervisor) (bool, time.Time) {
	if cfg.Supervisor != config.SupervisorSystemd || sup == nil {
		return false, time.Time{}
	}
	spec := units.Spec{Service: config.SvcSupavisor}
	path := units.FilesFor(cfg, spec).Env
	before, err := os.Stat(path)
	if err != nil {
		return false, time.Time{}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return false, time.Time{}
	}
	env, err := units.ParseEnv(b)
	if err != nil || env[poolerLogFormatEnv] != poolerLogFormatJSON {
		return false, time.Time{}
	}
	st, err := sup.Status(ctx, spec.Unit())
	if err != nil || st.State != units.StateActive || st.Since.IsZero() {
		return false, time.Time{}
	}
	// A file that was replaced meanwhile says nothing about the environment read above.
	after, err := os.Stat(path)
	if err != nil || !after.ModTime().Equal(before.ModTime()) || st.Since.Before(after.ModTime()) {
		return false, time.Time{}
	}
	return true, st.Since.UTC()
}

// logsAvailability is what this server collects: the journal streams need systemd, and the
// collector's own files say the rest.
func logsAvailability(cfg *config.Config) logs.Availability {
	a := query.CollectorAvailability(logs.StatusPath(cfg.StateDir), logs.ControlPath(cfg.StateDir), nil)
	if cfg.Supervisor == config.SupervisorSystemd {
		return a
	}
	return noJournal{a}
}

// diskAvailability says that the requests are not being kept, while the gateway writer loses
// records for want of disk space. The collector says the same of the journal's streams itself: it
// stops following.
type diskAvailability struct {
	logs.Availability
	dropping func() bool
}

const whyDiskLow = "free disk space on this server is too low to store request logs, so new ones are dropped"

func (d diskAvailability) Unavailable(s logs.Stream) string {
	if why := d.Availability.Unavailable(s); why != "" || logs.FromJournal(s) {
		return why
	}
	if d.dropping() {
		return whyDiskLow
	}
	return ""
}

type noJournal struct{ logs.Availability }

func (n noJournal) Unavailable(s logs.Stream) string {
	if logs.FromJournal(s) {
		return whyNotSystemd
	}
	return n.Availability.Unavailable(s)
}

// logsFunctions lists a project's deployed Edge Functions for the request recorder.
func logsFunctions(s api.Store) func(ctx context.Context, ref string) ([]edge.Function, error) {
	if s == nil {
		return nil
	}
	return func(ctx context.Context, ref string) ([]edge.Function, error) {
		fns, err := s.ListFunctions(ctx, ref)
		if err != nil {
			return nil, err
		}
		out := make([]edge.Function, len(fns))
		for i, f := range fns {
			out[i] = edge.Function{ID: f.ID, Slug: f.Slug, Version: f.Version}
		}
		return out, nil
	}
}

// logsSecrets returns the secret values of a project that a log query must not show: its keys,
// its signing keys, its database passwords and the secrets saved in its settings (SMTP, OAuth
// providers). The engine fails a query when they cannot be read. Storage keeps the S3 access keys
// of a project itself and never gives a secret out again, so they are not among them.
func logsSecrets(node *lifecycle.Node) func(ctx context.Context, ref string) ([]string, error) {
	return func(ctx context.Context, ref string) ([]string, error) {
		k, err := node.Engine.Keys(ctx, ref)
		if err != nil {
			return nil, err
		}
		if k.SigningErr != nil {
			return nil, k.SigningErr
		}
		var out []string
		add := func(v ...string) {
			for _, s := range v {
				if s != "" {
					out = append(out, s)
				}
			}
		}
		for _, v := range k.Map() {
			add(v)
		}
		add(k.InertSecret)
		if k.Records != nil {
			for _, r := range k.Records.ByID {
				add(r.Key)
			}
		}
		if k.Signing != nil {
			for _, r := range k.Signing.Records() {
				// d or k, and for RSA the factors and what follows from them (names match in any case).
				var jwk struct{ D, K, P, Q, DP, DQ, QI string }
				if len(r.PrivateJWK) == 0 {
					continue
				}
				if err := json.Unmarshal(r.PrivateJWK, &jwk); err != nil {
					return nil, fmt.Errorf("signing key of %s: %w", ref, err)
				}
				add(jwk.D, jwk.K, jwk.P, jwk.Q, jwk.DP, jwk.DQ, jwk.QI)
			}
		}
		if node.Settings == nil {
			return out, nil
		}
		for _, schema := range []*projectconfig.Schema{
			projectconfig.AuthSchema, projectconfig.PostgRESTSchema, projectconfig.RealtimeSchema,
			projectconfig.StorageSchema, projectconfig.PostgresSchema, projectconfig.PoolerSchema,
		} {
			if !slices.ContainsFunc(schema.Fields, func(f projectconfig.Field) bool { return f.Secret }) {
				continue
			}
			st, err := node.Settings.Get(ctx, ref, schema.Service)
			if err != nil {
				return nil, err
			}
			for _, f := range schema.Fields {
				if v, ok := st.Set[f.Name].(string); ok && f.Secret {
					add(v)
				}
			}
		}
		return out, nil
	}
}

// logsPeers is how the query engine reaches the other nodes: the membership says which there are,
// the mesh which are connected, and a call carries the query.
type logsPeers struct {
	mesh    mesh.Mesh
	members cluster.Membership
}

var _ query.Peers = logsPeers{}

func (p logsPeers) Nodes(context.Context) ([]query.Node, error) {
	self := p.members.Self().ID
	leader, hasLeader := p.members.Leader()
	var out []query.Node
	for _, n := range p.members.Nodes() {
		if n.ID == self {
			continue
		}
		out = append(out, query.Node{
			ID: n.ID, Name: n.Name, State: string(n.State),
			Connected: p.mesh.Connected(n.ID), Leader: hasLeader && n.ID == leader.ID,
		})
	}
	return out, nil
}

func (p logsPeers) Query(ctx context.Context, node, ref string, in peerapi.LogsRequest) (*peerapi.LogsResult, error) {
	out := &peerapi.LogsResult{}
	if err := p.mesh.Call(ctx, node, http.MethodPost, peerapi.LogsPath(ref), in, out); err != nil {
		return nil, err
	}
	return out, nil
}

// logsPeerHandler answers the leader's request for this node's part of a log query. It never
// answers 404, which the leader reads as a release without logs.
func logsPeerHandler(engine func() *query.Engine) mesh.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		var in peerapi.LogsRequest
		if !mesh.DecodeBodyMax(rw, r, peerapi.LogsRequestMax, &in) {
			return
		}
		e := engine()
		if e == nil {
			mesh.RespondJSON(rw, http.StatusOK, query.DisabledResult())
			return
		}
		res, err := e.ServePeer(r.Context(), r.PathValue("ref"), in)
		if err != nil {
			mesh.RespondError(rw, http.StatusInternalServerError, "", err.Error())
			return
		}
		mesh.RespondJSON(rw, http.StatusOK, res)
	}
}
