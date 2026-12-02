package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/supavise/supavise/internal/secrets"
)

// Minting. A project that signs with an asymmetric key (or whose legacy secret was revoked) cannot
// forward the stored anon and service_role JWTs: they are HS256 tokens of the legacy secret, which the
// services stop trusting once it is revoked, and which no key in use signed. The gateway of hosted
// Supabase "mints a temporary, short-lived JWT" for an opaque API key (docs, "API keys"); so does the
// proxy: for sb_publishable_ and sb_secret_ keys it signs {iss, ref, role, iat, exp} with the key in
// use. The claims are those of the legacy keys, so a service sees the same token shape it always did,
// signed by the project's current key and carrying its kid. Hosted does not document the algorithm, the
// lifetime or the claims of its token; the ones here are this proxy's choice.
//
// Two lifetimes. Most routes get a short one (the token lives one request, and a cached copy is reused
// for half of it). Realtime reads the token once, from the socket's query string, and shuts a channel
// down when it expires (RealtimeChannel confirms the token at its exp), and a client that connects
// with an API key never sends another (an "access_token" message carrying an sb_ key is ignored). A
// short token would end every server-side socket after minutes, which a legacy key (ten years) never
// did, so the socket path mints a long one. The token never reaches the client, and revoking the key
// that signed it closes the sockets within Realtime's hourly re-confirmation.

const (
	// DefaultMintedJWTTTL is the lifetime of the JWT minted for an opaque key on every route except
	// Realtime.
	DefaultMintedJWTTTL = 10 * time.Minute
	// DefaultMintedJWTWebSocketTTL is the lifetime of the JWT minted on the Realtime route.
	DefaultMintedJWTWebSocketTTL = 24 * time.Hour

	mintCacheMax = 1024
)

// reservedClaims are the claims a key's template cannot set: the proxy decides them.
var reservedClaims = map[string]bool{"iss": true, "ref": true, "role": true, "iat": true, "exp": true, "nbf": true}

type mintKey struct {
	ref, role, kid, tmpl string
	ws                   bool
}

type mintEntry struct {
	token     string
	refreshAt time.Time
}

// minter signs the JWTs the proxy forwards for opaque keys and keeps the recent ones, so the
// proxy does not sign on every request. The zero value (and a nil pointer) signs with the default
// lifetimes and keeps nothing; the proxy server makes one with its options.
type minter struct {
	ttl, wsTTL time.Duration
	now        func() time.Time

	mu    sync.Mutex
	cache map[mintKey]mintEntry
}

func newMinter(ttl, wsTTL time.Duration, now func() time.Time) *minter {
	if ttl <= 0 {
		ttl = DefaultMintedJWTTTL
	}
	if wsTTL <= 0 {
		wsTTL = DefaultMintedJWTWebSocketTTL
	}
	if now == nil {
		now = time.Now
	}
	return &minter{ttl: ttl, wsTTL: wsTTL, now: now, cache: map[mintKey]mintEntry{}}
}

func (m *minter) lifetime(ws bool) time.Duration {
	switch {
	case m != nil && ws && m.wsTTL > 0:
		return m.wsTTL
	case m != nil && !ws && m.ttl > 0:
		return m.ttl
	case ws:
		return DefaultMintedJWTWebSocketTTL
	}
	return DefaultMintedJWTTTL
}

func (m *minter) clock() time.Time {
	if m != nil && m.now != nil {
		return m.now()
	}
	return time.Now()
}

// mints reports whether the project's opaque keys are translated by signing a JWT with the key in
// use instead of forwarding the stored legacy JWT: the project is in signing-keys mode and the key
// that signs is not the legacy secret. A project whose key in use is the legacy secret keeps the
// stored JWTs, so its services see byte-identical credentials to earlier releases.
func mints(k *secrets.ProjectKeys) bool {
	if k == nil || k.SigningErr != nil || !k.Signing.Migrated() {
		return false
	}
	in := k.Signing.InUse()
	return in != nil && !in.Legacy
}

var errMintRole = errors.New("proxy: the key's JWT template names another role")

// mint returns a JWT for role signed with the project's key in use. tmpl is the key's
// secret_jwt_template: its claims are added to the token, except the reserved ones, and a "role" that
// differs from the key's role makes the key unusable (the role comes from the key's type, as on hosted).
func (m *minter) mint(k *secrets.ProjectKeys, ref, role string, tmpl map[string]any, ws bool) (string, error) {
	if !mints(k) {
		return "", errors.New("proxy: no key in use to mint with")
	}
	if r, ok := tmpl["role"]; ok && r != role {
		return "", errMintRole
	}
	ttl := m.lifetime(ws)
	now := m.clock()
	var key mintKey
	if m != nil && m.cache != nil {
		b, _ := json.Marshal(tmpl) // map keys are sorted, so equal templates give equal bytes
		sum := sha256.Sum256(b)
		key = mintKey{ref: ref, role: role, kid: k.Signing.InUse().ID, tmpl: hex.EncodeToString(sum[:8]), ws: ws}
		m.mu.Lock()
		e, ok := m.cache[key]
		m.mu.Unlock()
		if ok && now.Before(e.refreshAt) {
			return e.token, nil
		}
	}
	claims := jwt.MapClaims{}
	for n, v := range tmpl {
		if !reservedClaims[n] {
			claims[n] = v
		}
	}
	claims["iss"] = "supabase"
	claims["ref"] = ref
	claims["role"] = role
	claims["iat"] = now.Unix()
	claims["exp"] = now.Add(ttl).Unix()
	tok, err := k.SignJWT(claims)
	if err != nil {
		return "", fmt.Errorf("proxy: minting a JWT: %w", err)
	}
	if m != nil && m.cache != nil {
		m.mu.Lock()
		if len(m.cache) >= mintCacheMax {
			for c, e := range m.cache {
				if !now.Before(e.refreshAt) {
					delete(m.cache, c)
				}
			}
			if len(m.cache) >= mintCacheMax {
				m.cache = map[mintKey]mintEntry{}
			}
		}
		// Reused for half its life, so what an upstream gets always has half its lifetime left.
		m.cache[key] = mintEntry{token: tok, refreshAt: now.Add(ttl / 2)}
		m.mu.Unlock()
	}
	return tok, nil
}
