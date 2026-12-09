package query

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/logql"
	"github.com/supavise/supavise/internal/mesh"
	"github.com/supavise/supavise/internal/mesh/peerapi"
	"github.com/supavise/supavise/internal/secrets"
)

// What a node says in LogsResult.Unavailable, for every stream, when it gives no part of a result.
const (
	// PeerDisabled is the reason of a node whose logs are turned off.
	PeerDisabled = "logs are disabled on this server"
	peerBusy     = "busy"
)

const (
	// maxPeerResponse is what the leader reads of a node's answer.
	maxPeerResponse = 8 << 20
	// maxPartialBytes leaves room in it for the rest of the answer.
	maxPartialBytes = maxPeerResponse - 64<<10
	// peerResultBytes bounds the rows a node keeps, under what it may send: a Partial spells out
	// more per value than the result does.
	peerResultBytes = 6 << 20
)

// refusal is the answer of a node that gives no part, with the reason under every stream.
func refusal(why string) peerapi.LogsResult {
	r := peerapi.LogsResult{Unavailable: map[string]string{}}
	for _, s := range logs.Streams() {
		r.Unavailable[string(s)] = why
	}
	return r
}

// DisabledResult is how a node that collects no logs answers the leader.
func DisabledResult() peerapi.LogsResult { return refusal(PeerDisabled) }

// refusedAs reports whether r is a refusal with this reason.
func refusedAs(r *peerapi.LogsResult, why string) bool {
	if len(r.Partial) != 0 {
		return false
	}
	for _, v := range r.Unavailable {
		if v == why {
			return true
		}
	}
	return false
}

// ServePeer answers the leader from this node's records: the same parser, the same view of a
// record, only this node's store. It does not need the project to be homed here.
func (e *Engine) ServePeer(ctx context.Context, ref string, in peerapi.LogsRequest) (res peerapi.LogsResult, err error) {
	defer func() {
		if p := recover(); p != nil {
			e.o.Log.Error("logs: a peer query panicked", "ref", ref, "panic", p, "stack", stack())
			res, err = peerapi.LogsResult{}, errors.New("logs: the query failed")
		}
	}()
	if in.V != peerapi.LogsVersion {
		return res, fmt.Errorf("logs: request version %d is not %d", in.V, peerapi.LogsVersion)
	}
	if !secrets.ValidRef(ref) {
		return res, errors.New("logs: not a project ref")
	}
	parsed, err := logql.Parse(in.SQL)
	if err != nil {
		return res, err
	}
	now := in.Now
	if now.IsZero() {
		now = e.o.Now()
	}
	plan := parsed.Plan(now, e.openFrom(in.From, now), in.To)
	ctx, cancel := context.WithTimeout(ctx, e.peerTimeout)
	defer cancel()
	release, err := e.remote.acquire(ctx, ref, "")
	if err != nil {
		return refusal(peerBusy), nil
	}
	defer release()

	limits := logql.DefaultLimits()
	limits.MaxResultBytes = peerResultBytes
	exec := parsed.NewExec(ctx, now, limits)
	// What a node cannot give whole, it reports as cut at the leader's now: a count then fails
	// there instead of leaving this node's records out of it.
	tooMuch := peerapi.LogsResult{Truncated: true, Horizon: now}
	local, msg := e.scan(ctx, exec, plan, ref, in.Withhold)
	if msg == logql.ErrTooMuch.Error()+"." {
		return tooMuch, nil
	}
	if msg != "" {
		return res, errors.New("logs: " + msg)
	}
	partial, err := json.Marshal(exec.Partial())
	if err != nil {
		return res, err
	}
	// Partial applies the byte bounds, which can end the run. Merge says whether it did: of a run
	// that has not ended it refuses a Partial of no SELECT and changes nothing.
	if err := exec.Merge(logql.Partial{}); errors.Is(err, logql.ErrTooMuch) || len(partial) > maxPartialBytes {
		return tooMuch, nil
	}
	res = peerapi.LogsResult{Partial: partial, Truncated: local.stats.Truncated, Horizon: local.stats.Horizon}
	for _, s := range local.present {
		res.Present = append(res.Present, string(s))
	}
	for _, s := range requested(plan) {
		if why := e.unavailable(s); why != "" {
			if res.Unavailable == nil {
				res.Unavailable = map[string]string{}
			}
			res.Unavailable[string(s)] = why
		}
	}
	return res, nil
}

// answer is what one other node gave.
type answer struct {
	node Node
	res  *peerapi.LogsResult
	// missing says why the node gave no part ("did not answer"); "" means that it did, or that it
	// said it collects nothing.
	missing     string
	unavailable map[string]string
}

func (a *answer) name() string {
	if a.node.Name != "" {
		return a.node.Name
	}
	return a.node.ID
}

type answers struct {
	all []*answer
	// home is the project's home when it is another node, also when it was not asked.
	home *answer
}

type fan struct {
	done chan struct{}
	out  answers
}

func (f *fan) wait() *answers { <-f.done; return &f.out }

// fanOut asks the other nodes for their parts.
func (e *Engine) fanOut(ctx context.Context, ref, home string, in peerapi.LogsRequest) *fan {
	f := &fan{done: make(chan struct{})}
	remoteHome := e.o.Peers != nil && home != "" && home != e.o.Self
	go func() {
		defer close(f.done)
		defer func() {
			if p := recover(); p != nil {
				e.o.Log.Error("logs: asking the other servers panicked", "ref", ref, "panic", p, "stack", stack())
				f.out = answers{}
				if remoteHome {
					f.out.home = &answer{node: Node{ID: home}, missing: "could not be asked"}
				}
			}
		}()
		if e.o.Peers == nil {
			return
		}
		nodes, err := e.o.Peers.Nodes(ctx)
		if err != nil {
			e.o.Log.Warn("logs: the list of the other servers could not be read; the answer is this server's only", "err", err)
		}
		var asked []chan *answer
		for _, n := range nodes {
			if n.ID == e.o.Self || n.ID == "" {
				continue
			}
			// A joining node has nothing yet and a removed one is gone.
			if n.State != "active" && n.State != "fenced" {
				continue
			}
			ch := make(chan *answer, 1)
			switch {
			case n.Connected:
				go e.ask(ctx, n, ref, in, ch)
			case n.State == "active":
				e.o.Log.Warn("logs: a server gave no part of a query", "node", n.ID, "ref", ref, "why", "is not connected")
				ch <- &answer{node: n, missing: "is not connected"}
			default:
				continue // a fenced node that is not reached: a gap
			}
			asked = append(asked, ch)
		}
		for _, ch := range asked {
			a := <-ch
			f.out.all = append(f.out.all, a)
			if remoteHome && a.node.ID == home {
				f.out.home = a
			}
		}
		if remoteHome && f.out.home == nil {
			a := &answer{node: Node{ID: home}, missing: "could not be asked"}
			for _, n := range nodes {
				if n.ID == home {
					a.node = n
				}
			}
			f.out.home = a
		}
	}()
	return f
}

// ask asks one node and sends what came of it. It does not rely on Peers.Query honoring the
// deadline.
func (e *Engine) ask(ctx context.Context, n Node, ref string, in peerapi.LogsRequest, out chan<- *answer) {
	ctx, cancel := context.WithTimeout(ctx, e.peerTimeout)
	defer cancel()
	type reply struct {
		res *peerapi.LogsResult
		err error
	}
	got := make(chan reply, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				got <- reply{err: fmt.Errorf("panic: %v", p)}
			}
		}()
		res, err := e.o.Peers.Query(mesh.WithResponseLimit(ctx, maxPeerResponse), n.ID, ref, in)
		got <- reply{res, err}
	}()
	var r reply
	select {
	case r = <-got:
	case <-ctx.Done():
		r.err = ctx.Err()
	}
	a := &answer{node: n}
	var remote *mesh.RemoteError
	switch {
	case errors.As(r.err, &remote) && remote.Status == http.StatusNotFound:
		a.missing = "did not answer: it runs a release without logs"
	case errors.Is(r.err, context.DeadlineExceeded):
		a.missing = "did not answer in time"
	case r.err != nil || r.res == nil:
		a.missing = "did not answer"
	case refusedAs(r.res, peerBusy):
		a.missing = "is busy with other log queries"
	case len(r.res.Partial) == 0 && !r.res.Truncated && !refusedAs(r.res, PeerDisabled):
		a.missing = "did not answer"
	default:
		a.res, a.unavailable = r.res, r.res.Unavailable
	}
	if a.missing != "" {
		e.o.Log.Warn("logs: a server gave no part of a query", "node", n.ID, "ref", ref, "why", a.missing, "err", r.err)
	}
	out <- a
}

// merge adds the parts of the other nodes to exec. A node whose part does not fit the query
// counts as one that did not answer. A message ends the query.
func (e *Engine) merge(exec *logql.Exec, peers *answers, cut *truncation, now time.Time) string {
	for _, a := range peers.all {
		if a.res == nil {
			continue
		}
		if a.res.Truncated {
			cut.add(a.res.Horizon, now)
		}
		if len(a.res.Partial) == 0 {
			continue
		}
		err := mergeOne(exec, a.res.Partial)
		switch {
		case err == nil:
		case errors.Is(err, logql.ErrTooMuch):
			return err.Error() + "."
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
			return msgTooLong
		default:
			a.missing = "did not answer with a result of this query"
			e.o.Log.Warn("logs: the part of a server was refused", "node", a.node.ID, "err", err)
		}
	}
	return ""
}

func mergeOne(exec *logql.Exec, raw json.RawMessage) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	var part logql.Partial
	if err := json.Unmarshal(raw, &part); err != nil {
		return err
	}
	return exec.Merge(part)
}
