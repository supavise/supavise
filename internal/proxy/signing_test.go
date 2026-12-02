package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/supavise/supavise/internal/registry"
	"github.com/supavise/supavise/internal/secrets"
)

// signingKeys returns keys of a project that signs with a new key of algorithm alg and trusts the legacy
// secret as previously used, as a project created by this release does.
func signingKeys(t *testing.T, alg string) *secrets.ProjectKeys {
	t.Helper()
	k := testKeys(t, testRef)
	if err := k.UseNewSigningKey(testRef, alg, time.Now()); err != nil {
		t.Fatal(err)
	}
	return k
}

// revokeLegacy moves the keys of a project that signs with a new key to the state where its legacy
// secret is revoked (which needs the legacy API keys off).
func revokeLegacy(t *testing.T, k *secrets.ProjectKeys) {
	t.Helper()
	o := secrets.TransitionOpts{Now: time.Now(), LegacyDisabled: true}
	p, err := k.Signing.Transition(k.Signing.Legacy().ID, secrets.SigningRevoked, o)
	if err != nil {
		t.Fatal(err)
	}
	k.Signing = p.Set
	k.LegacyDisabled = true
}

func parseUnverified(t *testing.T, tok string) (jwt.MapClaims, map[string]any) {
	t.Helper()
	c := jwt.MapClaims{}
	parsed, _, err := jwt.NewParser().ParseUnverified(tok, c)
	if err != nil {
		t.Fatalf("not a JWT: %v", err)
	}
	return c, parsed.Header
}

func TestMintedKeysAreSignedByTheKeyInUse(t *testing.T) {
	for _, alg := range []string{secrets.AlgES256, secrets.AlgRS256} {
		t.Run(alg, func(t *testing.T) {
			k := signingKeys(t, alg)
			now := time.Now()
			for _, c := range []struct{ name, key, role string }{
				{"publishable", k.PublishableKey, secrets.RoleAnon},
				{"secret", k.SecretKey, secrets.RoleServiceRole},
			} {
				role, tok, ok := classify(k, testRef, c.key)
				if !ok || role != c.role {
					t.Fatalf("%s: (%q, %v)", c.name, role, ok)
				}
				if tok == k.AnonKey || tok == k.ServiceRoleKey {
					t.Fatalf("%s: forwarded the stored legacy JWT", c.name)
				}
				claims, hdr := parseUnverified(t, tok)
				if hdr["alg"] != alg || hdr["kid"] != k.Signing.InUse().ID {
					t.Errorf("%s: header %v", c.name, hdr)
				}
				if claims["iss"] != "supabase" || claims["ref"] != testRef || claims["role"] != c.role {
					t.Errorf("%s: claims %v", c.name, claims)
				}
				iat, _ := claims["iat"].(float64)
				exp, _ := claims["exp"].(float64)
				if exp-iat != DefaultMintedJWTTTL.Seconds() || time.Unix(int64(iat), 0).Sub(now) > 2*time.Second {
					t.Errorf("%s: iat %v exp %v", c.name, iat, exp)
				}
				// What every service does: verify against the project's trusted keys.
				if _, err := k.VerifyJWT(tok); err != nil {
					t.Errorf("%s: the minted JWT does not verify: %v", c.name, err)
				}
			}
		})
	}
}

func TestMintedKeyTemplate(t *testing.T) {
	k := signingKeys(t, secrets.AlgES256)
	k.SetRecord(secrets.APIKeyRecord{
		ID: "tmpl", Name: "ci", Type: secrets.KeyTypeSecret, Key: secrets.NewSecretKey(), CreatedAt: time.Now(),
		Template: map[string]any{"role": secrets.RoleServiceRole, "team": "billing", "iss": "evil", "exp": 1, "ref": "other"},
	})
	var key string
	for _, ok := range k.OpaqueKeys(testRef) {
		if ok.ID == "tmpl" {
			key = ok.Key
		}
	}
	_, tok, ok := classify(k, testRef, key)
	if !ok {
		t.Fatal("the key was refused")
	}
	claims, _ := parseUnverified(t, tok)
	if claims["team"] != "billing" || claims["iss"] != "supabase" || claims["ref"] != testRef || claims["exp"] == float64(1) {
		t.Errorf("template claims: %v", claims)
	}

	// A template that names another role makes the key unusable: the role is the key type's.
	k.SetRecord(secrets.APIKeyRecord{
		ID: "bad", Name: "bad", Type: secrets.KeyTypePublishable, Key: secrets.NewPublishableKey(), CreatedAt: time.Now(),
		Template: map[string]any{"role": secrets.RoleServiceRole},
	})
	for _, ok := range k.OpaqueKeys(testRef) {
		if ok.ID == "bad" {
			if _, _, accepted := classify(k, testRef, ok.Key); accepted {
				t.Error("a publishable key whose template says service_role was accepted")
			}
		}
	}
}

func TestMintCache(t *testing.T) {
	k := signingKeys(t, secrets.AlgES256)
	clock := time.Unix(1_800_000_000, 0)
	m := newMinter(10*time.Minute, 2*time.Hour, func() time.Time { return clock })
	mint := func(key string, ws bool) string {
		_, tok, ok := classifyWith(m, k, testRef, key, ws)
		if !ok {
			t.Fatal("refused")
		}
		return tok
	}
	a := mint(k.PublishableKey, false)
	if mint(k.PublishableKey, false) != a {
		t.Error("a second request signed again")
	}
	if mint(k.SecretKey, false) == a {
		t.Error("two roles share a token")
	}
	clock = clock.Add(4 * time.Minute)
	if mint(k.PublishableKey, false) != a {
		t.Error("the token was not reused for half of its life")
	}
	clock = clock.Add(2 * time.Minute) // 6 minutes: past half of 10
	b := mint(k.PublishableKey, false)
	if b == a {
		t.Error("a token past half of its life was reused")
	}
	if _, err := k.VerifyJWT(b, jwt.WithTimeFunc(func() time.Time { return clock })); err != nil {
		t.Errorf("the refreshed token does not verify: %v", err)
	}

	// The socket path has its own, long lifetime, and a cache entry of its own.
	ws := mint(k.PublishableKey, true)
	c, _ := parseUnverified(t, ws)
	if got := time.Duration(c["exp"].(float64)-c["iat"].(float64)) * time.Second; got != 2*time.Hour {
		t.Errorf("socket token lifetime %v", got)
	}
	if ws == b {
		t.Error("the socket path got the short token")
	}
}

func mustKey(t *testing.T, alg string) secrets.SigningKeyRecord {
	t.Helper()
	r, err := secrets.GenerateSigningKey(testRef, alg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestMintFollowsRotation(t *testing.T) {
	k := signingKeys(t, secrets.AlgES256)
	m := newMinter(0, 0, nil)
	_, before, _ := classifyWith(m, k, testRef, k.PublishableKey, false)

	p, err := k.Signing.Create(mustKey(t, secrets.AlgRS256), secrets.SigningStandby, secrets.TransitionOpts{Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	k.Signing = p.Set
	p, err = k.Signing.Transition(k.Signing.Standby().ID, secrets.SigningInUse, secrets.TransitionOpts{Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	k.Signing = p.Set
	_, after, ok := classifyWith(m, k, testRef, k.PublishableKey, false)
	if !ok {
		t.Fatal("refused after rotation")
	}
	_, h1 := parseUnverified(t, before)
	_, h2 := parseUnverified(t, after)
	if h1["kid"] == h2["kid"] || h2["alg"] != "RS256" || h2["kid"] != k.Signing.InUse().ID {
		t.Errorf("headers before %v after %v", h1, h2)
	}
	// Tokens minted before the rotation still verify: the old key is previously used.
	if _, err := k.VerifyJWT(before); err != nil {
		t.Errorf("the token of the key that was in use stopped verifying: %v", err)
	}
}

func TestMigratedProjectOnTheLegacySecretForwardsStoredKeys(t *testing.T) {
	k := testKeys(t, testRef)
	plan, err := secrets.MigrateLegacy(testRef, secrets.AlgES256, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	k.Signing = plan.Set
	if mints(k) {
		t.Fatal("a project whose key in use is the legacy secret mints")
	}
	if _, tok, ok := classify(k, testRef, k.PublishableKey); !ok || tok != k.AnonKey {
		t.Error("the publishable key did not map to the stored anon JWT")
	}
	if _, tok, ok := classify(k, testRef, k.SecretKey); !ok || tok != k.ServiceRoleKey {
		t.Error("the secret key did not map to the stored service_role JWT")
	}
	if _, _, ok := classify(k, testRef, k.AnonKey); !ok {
		t.Error("the legacy anon key was refused")
	}
}

func TestLegacyKeysWhileTheLegacySecretIsTrusted(t *testing.T) {
	k := signingKeys(t, secrets.AlgES256) // legacy is previously used: still trusted
	exp := time.Now().Add(time.Hour).Unix()
	for name, key := range map[string]string{
		"stored anon":       k.AnonKey,
		"stored service":    k.ServiceRoleKey,
		"re-signed anon":    signJWT(t, k.JWTSecret, jwt.MapClaims{"role": "anon", "ref": testRef, "exp": exp}),
		"re-signed service": signJWT(t, k.JWTSecret, jwt.MapClaims{"role": "service_role", "exp": exp}),
	} {
		if _, tok, ok := classify(k, testRef, key); !ok || tok != key {
			t.Errorf("%s: forwarded %v ok=%v, want the key itself", name, tok == key, ok)
		}
	}
}

func TestRevokedLegacySecret(t *testing.T) {
	k := signingKeys(t, secrets.AlgES256)
	revokeLegacy(t, k)
	if k.Signing.LegacyTrusted() {
		t.Fatal("setup: legacy is trusted")
	}
	exp := time.Now().Add(time.Hour).Unix()
	for name, key := range map[string]string{
		"stored anon":    k.AnonKey,
		"stored service": k.ServiceRoleKey,
		"re-signed anon": signJWT(t, k.JWTSecret, jwt.MapClaims{"role": "anon", "ref": testRef, "exp": exp}),
		"temporary key signed with the legacy secret": signJWT(t, k.JWTSecret, jwt.MapClaims{"role": "service_role", "ref": testRef, "exp": exp, secrets.TemporaryClaim: true}),
	} {
		if _, _, ok := classify(k, testRef, key); ok {
			t.Errorf("%s accepted after the legacy secret was revoked", name)
		}
	}
	// The same checks with the legacy keys left enabled (the revocation needs them off, but a
	// state read back from the registry must still not accept them).
	k.LegacyDisabled = false
	if _, _, ok := classify(k, testRef, k.AnonKey); ok {
		t.Error("the stored anon key is accepted with the legacy keys enabled and the secret revoked")
	}
	k.LegacyDisabled = true
	if role, tok, ok := classify(k, testRef, k.PublishableKey); !ok || role != secrets.RoleAnon {
		t.Error("the publishable key stopped working")
	} else if _, err := k.VerifyJWT(tok); err != nil {
		t.Errorf("minted token: %v", err)
	}
	if _, _, ok := classify(k, testRef, k.SecretKey); !ok {
		t.Error("the secret key stopped working")
	}

	// The dashboard's temporary key is signed by the key in use now.
	now := time.Now()
	tmp, err := k.SignJWT(jwt.MapClaims{"role": "service_role", "ref": testRef, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), secrets.TemporaryClaim: true})
	if err != nil {
		t.Fatal(err)
	}
	if role, tok, ok := classify(k, testRef, tmp); !ok || role != secrets.RoleServiceRole || tok != tmp {
		t.Errorf("temporary key signed by the key in use: role %q ok=%v", role, ok)
	}
	other := testKeys(t, "zyxwvutsrqponmlkjihg")
	if err := other.UseNewSigningKey("zyxwvutsrqponmlkjihg", secrets.AlgES256, now); err != nil {
		t.Fatal(err)
	}
	foreign, _ := other.SignJWT(jwt.MapClaims{"role": "service_role", "ref": testRef, "exp": now.Add(time.Hour).Unix(), secrets.TemporaryClaim: true})
	if _, _, ok := classify(k, testRef, foreign); ok {
		t.Error("a temporary key signed by another project's key was accepted")
	}
	// A minted API key is not a temporary key: no claim, no entry through the legacy path.
	_, minted, _ := classify(k, testRef, k.SecretKey)
	if _, _, ok := classify(k, testRef, minted); ok {
		t.Error("a minted JWT was accepted as an apikey")
	}
}

func TestSigningErrorRefusesMinting(t *testing.T) {
	k := signingKeys(t, secrets.AlgES256)
	k.SigningErr = errors.New("a record does not open")
	if _, _, ok := classify(k, testRef, k.PublishableKey); ok {
		t.Error("a project whose keys could not be read minted a JWT")
	}
}

func TestAuthorizeMintsPerRoute(t *testing.T) {
	k := signingKeys(t, secrets.AlgES256)
	m := newMinter(10*time.Minute, 3*time.Hour, nil)

	life := func(tok string) time.Duration {
		c, _ := parseUnverified(t, tok)
		return time.Duration(c["exp"].(float64)-c["iat"].(float64)) * time.Second
	}

	rest := authorizeWith(m, matchRoute("/rest/v1/todos"), k, testRef, hdr("apikey", k.SecretKey), "")
	if rest.status != 0 {
		t.Fatalf("rest: %d", rest.status)
	}
	bearer := strings.TrimPrefix(rest.set["Authorization"], "Bearer ")
	if bearer != rest.set["Apikey"] || life(bearer) != 10*time.Minute {
		t.Errorf("rest: %v", rest.set)
	}
	if c, _ := parseUnverified(t, bearer); c["role"] != secrets.RoleServiceRole {
		t.Errorf("rest role: %v", c["role"])
	}

	rt := matchRoute("/realtime/v1/websocket")
	ws := authorizeWith(m, rt, k, testRef, hdr("apikey", k.PublishableKey), "vsn=1.0.0")
	if ws.status != 0 {
		t.Fatalf("realtime: %d", ws.status)
	}
	q, err := url.ParseQuery(ws.rawQuery)
	if err != nil || q.Get("apikey") != ws.set["Apikey"] || ws.set["X-Api-Key"] != ws.set["Apikey"] {
		t.Fatalf("realtime rewrites: %v %v", ws.set, ws.rawQuery)
	}
	if life(q.Get("apikey")) != 3*time.Hour {
		t.Errorf("realtime lifetime %v", life(q.Get("apikey")))
	}
	// The Realtime REST API is an ordinary request.
	api := authorizeWith(m, matchRoute("/realtime/v1/api/broadcast"), k, testRef, hdr("apikey", k.PublishableKey), "")
	if life(api.set["Apikey"]) != 10*time.Minute {
		t.Errorf("realtime api lifetime %v", life(api.set["Apikey"]))
	}

	fn := authorizeWith(m, matchRoute("/functions/v1/hello"), k, testRef, hdr("apikey", k.SecretKey), "")
	if fn.status != 0 || life(fn.set["Sb-Api-Key"]) != 10*time.Minute {
		t.Errorf("functions: %d %v", fn.status, fn.set)
	}
	if _, err := k.VerifyJWT(fn.set["Sb-Api-Key"]); err != nil {
		t.Errorf("functions token: %v", err)
	}

	// A legacy key is refused outright after the secret was revoked.
	revokeLegacy(t, k)
	res := authorizeWith(m, matchRoute("/rest/v1/todos"), k, testRef, hdr("apikey", signJWT(t, k.JWTSecret, jwt.MapClaims{"role": "anon", "exp": time.Now().Add(time.Hour).Unix()})), "")
	if res.status != 401 {
		t.Errorf("legacy JWT after the revoke: %d", res.status)
	}
}

func TestProxyForwardsMintedJWTs(t *testing.T) {
	h := newHarness(t)
	k := signingKeysFor(t, h.ref, secrets.AlgES256)
	h.keys.set(h.ref, k)
	h.srv.table.invalidateKeys(h.ref)

	resp, body := h.project("GET", "/rest/v1/todos", "apikey", k.PublishableKey)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	got := h.ups[svcRest].last(t)
	tok := strings.TrimPrefix(got.Header.Get("Authorization"), "Bearer ")
	if tok == "" || tok == k.AnonKey || got.Header.Get("Apikey") != tok {
		t.Fatalf("PostgREST saw %v", got.Header)
	}
	if claims, err := k.VerifyJWT(tok); err != nil || claims["role"] != "anon" {
		t.Errorf("PostgREST's token: %v %v", claims, err)
	}
}

func signingKeysFor(t *testing.T, ref, alg string) *secrets.ProjectKeys {
	t.Helper()
	k := testKeys(t, ref)
	if err := k.UseNewSigningKey(ref, alg, time.Now()); err != nil {
		t.Fatal(err)
	}
	return k
}

func jwksOf(t *testing.T, body string) []map[string]any {
	t.Helper()
	var doc struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil || doc.Keys == nil {
		t.Fatalf("not a JWKS: %q (%v)", body, err)
	}
	return doc.Keys
}

func TestJWKSFromTheRegistry(t *testing.T) {
	h := newHarness(t)
	auth := h.ups[svcAuth]
	get := func() (int, string, http.Header) {
		resp, body := h.project("GET", "/auth/v1/.well-known/jwks.json", "Origin", "https://client.example")
		return resp.StatusCode, body, resp.Header
	}

	// Legacy mode: no asymmetric key, an empty set (GoTrue's own answer), and no apikey needed.
	st, body, hd := get()
	if st != 200 || body != `{"keys":[]}` {
		t.Fatalf("legacy mode: %d %q", st, body)
	}
	if hd.Get("Content-Type") != "application/json" || hd.Get("Cache-Control") != "public, max-age=600" {
		t.Errorf("headers %v", hd)
	}
	if hd.Get("Access-Control-Allow-Origin") != "https://client.example" {
		t.Errorf("CORS %v", hd)
	}
	if auth.count() != 0 {
		t.Fatal("the proxy asked GoTrue for the JWKS")
	}

	// A new project: the key in use and nothing else (the legacy secret is an HS256 key, never listed).
	k := signingKeysFor(t, h.ref, secrets.AlgRS256)
	h.keys.set(h.ref, k)
	h.srv.table.invalidateKeys(h.ref)
	st, body, _ = get()
	keys := jwksOf(t, body)
	if st != 200 || len(keys) != 1 || keys[0]["kty"] != "RSA" || keys[0]["kid"] != k.Signing.InUse().ID || keys[0]["alg"] != "RS256" {
		t.Fatalf("new project: %d %s", st, body)
	}
	for _, priv := range []string{"d", "p", "q", "dp", "dq", "qi", "k"} {
		if _, ok := keys[0][priv]; ok {
			t.Errorf("the JWKS has the private member %q", priv)
		}
	}
	if strings.Contains(body, k.JWTSecret) {
		t.Error("the JWT secret is in the JWKS")
	}

	// A standby key is advertised before it is rotated in, and an ES256 key shows its curve.
	p, err := k.Signing.Create(mustKey(t, secrets.AlgES256), secrets.SigningStandby, secrets.TransitionOpts{Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	k2 := *k
	k2.Signing = p.Set
	h.keys.set(h.ref, &k2)
	h.srv.table.invalidateKeys(h.ref)
	_, body, _ = get()
	keys = jwksOf(t, body)
	if len(keys) != 2 || keys[1]["crv"] != "P-256" {
		t.Fatalf("with a standby key: %s", body)
	}

	// Revoked keys are gone: revoke the legacy one and the old key after rotating.
	k3 := k2
	p, err = k3.Signing.Transition(k3.Signing.Standby().ID, secrets.SigningInUse, secrets.TransitionOpts{Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	k3.Signing = p.Set
	old := k.Signing.InUse().ID
	p, err = k3.Signing.Transition(old, secrets.SigningRevoked, secrets.TransitionOpts{Now: time.Now(), LegacyDisabled: true})
	if err == nil {
		// previously used -> revoked is the allowed step
		k3.Signing = p.Set
	} else {
		t.Fatal(err)
	}
	h.keys.set(h.ref, &k3)
	h.srv.table.invalidateKeys(h.ref)
	_, body, _ = get()
	keys = jwksOf(t, body)
	if len(keys) != 1 || keys[0]["kid"] == old || keys[0]["kid"] != k3.Signing.InUse().ID {
		t.Fatalf("after the revoke: %s", body)
	}

	// HEAD answers the headers, other methods are refused, and GoTrue was never involved.
	resp, hb := h.project("HEAD", "/auth/v1/.well-known/jwks.json")
	if resp.StatusCode != 200 || hb != "" || resp.Header.Get("Content-Length") == "" {
		t.Errorf("HEAD: %d %q", resp.StatusCode, hb)
	}
	if resp, _ := h.project("POST", "/auth/v1/.well-known/jwks.json"); resp.StatusCode != 405 || resp.Header.Get("Allow") == "" {
		t.Errorf("POST: %d", resp.StatusCode)
	}
	if auth.count() != 0 {
		t.Errorf("GoTrue saw %d requests", auth.count())
	}
}

func TestJWKSDoesNotNeedGoTrueOrAnActiveProject(t *testing.T) {
	h := newHarness(t)
	k := signingKeysFor(t, h.ref, secrets.AlgES256)
	h.keys.set(h.ref, k)
	h.srv.table.invalidateKeys(h.ref)
	// GoTrue is down.
	h.ups[svcAuth].srv.Close()
	for _, st := range []registry.Status{registry.StatusActiveHealthy, registry.StatusInactive, registry.StatusComingUp} {
		if err := h.reg.SetProjectStatus(context.Background(), h.ref, st); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the route table to see "+string(st), func() bool {
			resp, body := h.project("GET", "/auth/v1/.well-known/jwks.json")
			return resp.StatusCode == 200 && len(jwksOf(t, body)) == 1
		})
	}
	// No waker call: nothing starts for a document the registry answers.
	if c := h.waker.calls(); len(c) != 0 {
		t.Errorf("the waker was called: %v", c)
	}
}

func TestJWKSErrors(t *testing.T) {
	h := newHarness(t)
	h.keys.setFail(errors.New("registry down"))
	h.srv.table.invalidateKeys(h.ref)
	if resp, _ := h.project("GET", "/auth/v1/.well-known/jwks.json"); resp.StatusCode != 503 {
		t.Errorf("registry error: %d, want 503", resp.StatusCode)
	}
	h.keys.setFail(nil)

	k := signingKeysFor(t, h.ref, secrets.AlgES256)
	k.SigningErr = errors.New("a record does not open")
	h.keys.set(h.ref, k)
	h.srv.table.invalidateKeys(h.ref)
	if resp, body := h.project("GET", "/auth/v1/.well-known/jwks.json"); resp.StatusCode != 503 || strings.Contains(body, "keys") {
		t.Errorf("unreadable signing keys: %d %s", resp.StatusCode, body)
	}

	// A project the registry has keys for no longer (deleted): not found, as for every route.
	h.keys.mu.Lock()
	delete(h.keys.keys, h.ref)
	h.keys.mu.Unlock()
	h.srv.table.invalidateKeys(h.ref)
	if resp, _ := h.project("GET", "/auth/v1/.well-known/jwks.json"); resp.StatusCode != 404 {
		t.Errorf("no keys: %d, want 404", resp.StatusCode)
	}
}

// The discovery documents are GoTrue's (see serveJWKS) and stay open, with the path rewrites of the
// RFC 8414 and OpenID Connect Discovery forms; TestOAuthServerRoutes covers them. This pins what the
// proxy answers itself and what it does not.
func TestDiscoveryDocumentsStayGoTrues(t *testing.T) {
	h := newHarness(t)
	k := signingKeysFor(t, h.ref, secrets.AlgES256)
	h.keys.set(h.ref, k)
	h.srv.table.invalidateKeys(h.ref)
	auth := h.ups[svcAuth]
	for target, want := range map[string]string{
		"/auth/v1/.well-known/openid-configuration":       "/.well-known/openid-configuration",
		"/.well-known/openid-configuration/auth/v1":       "/.well-known/openid-configuration",
		"/auth/v1/.well-known/oauth-authorization-server": "/.well-known/oauth-authorization-server",
		"/.well-known/oauth-authorization-server/auth/v1": "/.well-known/oauth-authorization-server",
	} {
		before := auth.count()
		if resp, _ := h.project("GET", target); resp.StatusCode != 200 || auth.count() != before+1 || auth.last(t).Path != want {
			t.Errorf("%s: %d, GoTrue saw %q", target, resp.StatusCode, auth.last(t).Path)
		}
	}
	// A path below the JWKS document is not the document.
	if resp, _ := h.project("GET", "/auth/v1/.well-known/jwks.json/x"); resp.StatusCode != 401 {
		t.Errorf("jwks.json/x without a key: %d, want the protected route's 401", resp.StatusCode)
	}
}

// A project whose key in use is asymmetric while the legacy keys are still on: the dashboard's temporary key is
// signed with that key, not with the project secret, and the gateway has to take it all the same.
func TestTemporaryKeyIsAcceptedWhileTheLegacyKeysAreOn(t *testing.T) {
	k := testKeys(t, testRef)
	now := time.Now()
	if err := k.UseNewSigningKey(testRef, secrets.AlgRS256, now); err != nil {
		t.Fatal(err)
	}
	if k.LegacyDisabled || !k.Signing.LegacyTrusted() {
		t.Fatal("the legacy keys must be on for this case")
	}
	claims := func(temporary bool) jwt.MapClaims {
		c := jwt.MapClaims{"role": "service_role", "ref": testRef, "iat": now.Unix(), "exp": now.Add(10 * time.Minute).Unix()}
		if temporary {
			c[secrets.TemporaryClaim] = true
		}
		return c
	}
	tmp, err := k.SignJWT(claims(true))
	if err != nil {
		t.Fatal(err)
	}
	if role, tok, ok := classify(k, testRef, tmp); !ok || role != secrets.RoleServiceRole || tok != tmp {
		t.Errorf("temporary key of the key in use: role %q ok=%v", role, ok)
	}
	// What is not marked as temporary is not a credential, whoever signed it.
	plain, _ := k.SignJWT(claims(false))
	if _, _, ok := classify(k, testRef, plain); ok {
		t.Error("a service_role JWT of the key in use, not marked temporary, was accepted as an apikey")
	}
	// The legacy keys still work beside it.
	if _, _, ok := classify(k, testRef, k.ServiceRoleKey); !ok {
		t.Error("the legacy service_role key stopped working")
	}
}
