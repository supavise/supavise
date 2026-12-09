package edge

import (
	"container/list"
	"context"
	"crypto/sha256"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/secrets"
)

// The caches here are used by the worker only, so they have no lock. Projects are registered refs
// (the proxy records nothing for another host), so a map by ref is bounded.

const (
	// functionsTTL is how long a project's function list is used before it is read again, and
	// functionsRetry how soon at the earliest it is read again for a slug it does not have: a first
	// deploy is seen within that, and made-up slugs cost at most one read in it.
	functionsTTL   = 30 * time.Second
	functionsRetry = 2 * time.Second

	// keysTTL and keysRetry spare the registry a read for every bearer token that does not verify.
	keysTTL   = 10 * time.Second
	keysRetry = 2 * time.Second

	// slowPause is how long nothing is read after a read ran into its timeout. There is one worker:
	// reads of a registry that hangs, each behind its own project's floor, would hold it all the time
	// and every project's rows would be dropped.
	slowPause = 10 * time.Second

	// functionsIdle is when the list of a project nobody calls is forgotten.
	functionsIdle = 10 * time.Minute

	claimsCacheSize = 4096
	maxClaim        = 256
)

// functionList is the deployed functions of one project.
type functionList struct {
	bySlug        map[string]Function
	loaded, tried time.Time
}

// read runs one lookup, bounded by lookupTimeout, and returns when it ended: the floor between two
// reads counts from there, or a slow read would use it up itself.
func (r *Recorder) read(ctx context.Context, lookup func(context.Context)) time.Time {
	start := r.o.Now()
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	lookup(ctx)
	end := r.o.Now()
	if end.Sub(start) >= lookupTimeout {
		r.pausedUntil = end.Add(slowPause)
	}
	return end
}

// prune forgets what no request has asked for in a while, so that a deleted project leaves nothing
// behind, its keys least of all.
func (r *Recorder) prune(now time.Time) {
	for ref, e := range r.keys {
		if !now.Before(e.expires) {
			delete(r.keys, ref)
		}
	}
	for ref, l := range r.functions {
		if now.Sub(l.tried) >= functionsIdle {
			delete(r.functions, ref)
		}
	}
}

// function returns the project's deployed function called slug.
func (r *Recorder) function(ctx context.Context, ref, slug string) (Function, bool) {
	if r.o.Functions == nil || slug == "" {
		return Function{}, false
	}
	l := r.functions[ref]
	if l == nil {
		l = &functionList{}
		r.functions[ref] = l
	}
	now := r.o.Now()
	f, ok := l.bySlug[slug]
	stale := !ok || now.Sub(l.loaded) >= functionsTTL
	if stale && now.Sub(l.tried) >= functionsRetry && !now.Before(r.pausedUntil) {
		l.tried = now // also when the read panics
		var fns []Function
		var err error
		l.tried = r.read(ctx, func(ctx context.Context) { fns, err = r.o.Functions(ctx, ref) })
		if err != nil {
			// The list read before stays: it is better than none.
			r.o.Log.Debug("edge logs: listing functions", "ref", ref, "err", err)
		} else {
			l.loaded = l.tried
			l.bySlug = make(map[string]Function, len(fns))
			for _, fn := range fns {
				l.bySlug[fn.Slug] = fn
			}
			f, ok = l.bySlug[slug]
		}
	}
	return f, ok
}

type keysEntry struct {
	keys    *secrets.ProjectKeys // nil when the read failed
	print   string               // keys.Fingerprint, which changes when what the project trusts does
	expires time.Time
}

// projectKeys returns the project's keys, with no keys when they cannot be read or used.
func (r *Recorder) projectKeys(ctx context.Context, ref string) keysEntry {
	now := r.o.Now()
	if e, ok := r.keys[ref]; ok && now.Before(e.expires) {
		return e
	}
	if now.Before(r.pausedUntil) {
		return keysEntry{}
	}
	var k *secrets.ProjectKeys
	var err error
	end := r.read(ctx, func(ctx context.Context) { k, err = r.o.Keys(ctx, ref) })
	var e keysEntry
	// A project whose signing keys cannot be read trusts no token, as at the gateway.
	if err != nil || k == nil || k.SigningErr != nil {
		r.o.Log.Debug("edge logs: project keys unavailable", "ref", ref, "err", err)
		e = keysEntry{expires: end.Add(keysRetry)}
	} else {
		e = keysEntry{keys: k, print: k.Fingerprint(), expires: end.Add(keysTTL)}
	}
	r.keys[ref] = e
	return e
}

// tokenClaims is what is recorded of a verified token.
type tokenClaims struct {
	subject, role, session string
	expires                time.Time // zero: the token has no exp
}

// verified returns the claims of token when it verifies against the project's keys. An unverified
// token says nothing: anyone can write any subject into one.
func (r *Recorder) verified(ctx context.Context, ref, token string) (tokenClaims, bool) {
	if token == "" || r.o.Keys == nil {
		return tokenClaims{}, false
	}
	e := r.projectKeys(ctx, ref)
	if e.keys == nil {
		return tokenClaims{}, false
	}
	// The keys' fingerprint is part of the id: a token verified before a rotation or a revocation is
	// verified again.
	id := sha256.Sum256([]byte(ref + "\x00" + e.print + "\x00" + token))
	if c, ok := r.claims.get(id, r.o.Now()); ok {
		return c, true
	}
	m, err := e.keys.VerifyJWT(token, jwt.WithTimeFunc(r.o.Now))
	if err != nil {
		return tokenClaims{}, false
	}
	claim := func(name string) string {
		s, _ := m[name].(string)
		return logs.Cut(s, maxClaim)
	}
	c := tokenClaims{subject: claim("sub"), role: claim("role"), session: claim("session_id")}
	if exp, err := m.GetExpirationTime(); err == nil && exp != nil {
		c.expires = exp.Time
	}
	r.claims.put(id, c)
	return c, true
}

// claimsCache is a least-recently-used cache of verified tokens, by the hash of ref, keys and token.
// Only successes are put in it, so it cannot be filled with invented tokens.
type claimsCache struct {
	max   int
	order *list.List // of *claimsItem, most recently used first
	items map[[sha256.Size]byte]*list.Element
}

type claimsItem struct {
	id     [sha256.Size]byte
	claims tokenClaims
}

func newClaimsCache(max int) *claimsCache {
	return &claimsCache{max: max, order: list.New(), items: map[[sha256.Size]byte]*list.Element{}}
}

func (c *claimsCache) get(id [sha256.Size]byte, now time.Time) (tokenClaims, bool) {
	e, ok := c.items[id]
	if !ok {
		return tokenClaims{}, false
	}
	it := e.Value.(*claimsItem)
	if !it.claims.expires.IsZero() && !now.Before(it.claims.expires) {
		c.order.Remove(e)
		delete(c.items, id)
		return tokenClaims{}, false
	}
	c.order.MoveToFront(e)
	return it.claims, true
}

func (c *claimsCache) put(id [sha256.Size]byte, claims tokenClaims) {
	if e, ok := c.items[id]; ok {
		e.Value.(*claimsItem).claims = claims
		c.order.MoveToFront(e)
		return
	}
	c.items[id] = c.order.PushFront(&claimsItem{id: id, claims: claims})
	for c.order.Len() > c.max {
		last := c.order.Back()
		c.order.Remove(last)
		delete(c.items, last.Value.(*claimsItem).id)
	}
}
