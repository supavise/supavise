package api

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/supavise/supavise/internal/lifecycle"
	"github.com/supavise/supavise/internal/secrets"
)

const (
	skBase  = "/v1/projects/" + testRef + "/config/auth/signing-keys"
	skAbsID = "3e0d1b6a-6b4f-4a5b-9d0e-0c1d2e3f4a5b"
)

func skList(t *testing.T, f *fixture) []map[string]any {
	t.Helper()
	rec := f.mustDo("GET", skBase, nil, 200)
	validateAgainstSpec(t, "GET /v1/projects/{ref}/config/auth/signing-keys", rec.Body.Bytes())
	raw, _ := bodyMap(t, rec)["keys"].([]any)
	if raw == nil {
		t.Fatalf("keys is not a list: %s", rec.Body)
	}
	out := make([]map[string]any, len(raw))
	for i, k := range raw {
		out[i], _ = k.(map[string]any)
	}
	return out
}

func skByStatus(keys []map[string]any, status string) map[string]any {
	for _, k := range keys {
		if k["status"] == status {
			return k
		}
	}
	return nil
}

func skMessage(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	m, _ := bodyMap(t, rec)["message"].(string)
	return m
}

// A project that has not migrated lists no key, and the legacy key answers 404: that is what makes Studio
// offer "Start using JWT signing keys".
func TestSigningKeysLegacyMode(t *testing.T) {
	f := newFixture(t)
	if keys := skList(t, f); len(keys) != 0 {
		t.Fatalf("keys = %v", keys)
	}
	rec := f.do("GET", skBase+"/legacy", nil)
	if rec.Code != 404 || skMessage(t, rec) != "The legacy JWT secret has not been migrated to a signing key." {
		t.Fatalf("legacy: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do("GET", skBase+"/"+skAbsID, nil); rec.Code != 404 || skMessage(t, rec) != "Signing key not found." {
		t.Fatalf("get: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do("PATCH", skBase+"/"+skAbsID, map[string]any{"status": "in_use"}); rec.Code != 404 {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do("DELETE", skBase+"/"+skAbsID, nil); rec.Code != 404 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	rec = f.do("POST", skBase, map[string]any{"algorithm": "ES256"})
	if rec.Code != 409 || !strings.Contains(skMessage(t, rec), "Migrate the legacy JWT secret") {
		t.Fatalf("create before migrating: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do("GET", "/v1/projects/zzzzzzzzzzzzzzzzzzzz/config/auth/signing-keys", nil); rec.Code != 404 {
		t.Errorf("unknown project: %d", rec.Code)
	}
}

// Migrating keeps the secret in use and adds an ES256 key on standby; the legacy key has no public JWK.
func TestSigningKeysMigrate(t *testing.T) {
	f := newFixture(t)
	hook := &recordingHook{}
	withHook(t, f, hook)

	rec := f.mustDo("POST", skBase+"/legacy", nil, 201)
	legacy := bodyMap(t, rec)
	if legacy["algorithm"] != "HS256" || legacy["status"] != "in_use" || legacy["public_jwk"] != nil {
		t.Fatalf("legacy key = %v", legacy)
	}
	for _, name := range []string{"id", "algorithm", "status", "public_jwk", "created_at", "updated_at"} {
		if _, ok := legacy[name]; !ok {
			t.Errorf("the response has no %s: %v", name, legacy)
		}
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(legacy["id"].(string)) {
		t.Errorf("id %v is not a v4 uuid", legacy["id"])
	}
	if hook.count() != 1 {
		t.Errorf("the Edge Functions were told %d times, want 1", hook.count())
	}

	keys := skList(t, f)
	if len(keys) != 2 {
		t.Fatalf("keys = %v", keys)
	}
	standby := skByStatus(keys, "standby")
	if standby == nil || standby["algorithm"] != "ES256" {
		t.Fatalf("no ES256 standby key: %v", keys)
	}
	jwk, _ := standby["public_jwk"].(map[string]any)
	if jwk["kty"] != "EC" || jwk["crv"] != "P-256" || jwk["kid"] != standby["id"] || jwk["d"] != nil {
		t.Errorf("public_jwk = %v", jwk)
	}

	got := bodyMap(t, f.mustDo("GET", skBase+"/legacy", nil, 200))
	if got["id"] != legacy["id"] || got["status"] != "in_use" {
		t.Errorf("GET legacy = %v", got)
	}
	got = bodyMap(t, f.mustDo("GET", skBase+"/"+standby["id"].(string), nil, 200))
	if got["id"] != standby["id"] {
		t.Errorf("GET key = %v", got)
	}

	rec = f.do("POST", skBase+"/legacy", nil)
	if rec.Code != 409 || skMessage(t, rec) != "The legacy JWT secret is already a signing key." {
		t.Fatalf("migrating twice: %d %s", rec.Code, rec.Body)
	}
}

// The walk of the guide: migrate, rotate, move the old key to standby and on, revoke, delete. Each answer is the
// key in its new state, and no response ever carries a private member.
func TestSigningKeysLifecycle(t *testing.T) {
	f := newFixture(t)
	var bodies []string
	do := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		rec := f.mustDo(method, path, body, want)
		bodies = append(bodies, rec.Body.String())
		// Studio and the CLI decode these strictly: every answer satisfies the spec's schema.
		tmpl := strings.Replace(path, testRef, "{ref}", 1)
		if i := strings.LastIndex(tmpl, "/"); !strings.HasSuffix(tmpl, "signing-keys") && !strings.HasSuffix(tmpl, "/legacy") {
			tmpl = tmpl[:i] + "/{id}"
		}
		validateAgainstSpec(t, method+" "+tmpl, rec.Body.Bytes())
		return bodyMap(t, rec)
	}
	legacy := do("POST", skBase+"/legacy", nil, 201)
	standby := skByStatus(skList(t, f), "standby")
	sid := standby["id"].(string)

	// A second standby key: one at a time, as in Studio.
	rec := f.do("POST", skBase, map[string]any{"algorithm": "ES256", "status": "standby"})
	if rec.Code != 409 || skMessage(t, rec) != "You may only have one standby key at a time." {
		t.Fatalf("second standby: %d %s", rec.Code, rec.Body)
	}

	// Rotate: the standby key signs, the legacy key is previously used.
	rotated := do("PATCH", skBase+"/"+sid, map[string]any{"status": "in_use"}, 200)
	if rotated["id"] != sid || rotated["status"] != "in_use" {
		t.Fatalf("rotated = %v", rotated)
	}
	keys := skList(t, f)
	if k := skByStatus(keys, "previously_used"); k == nil || k["id"] != legacy["id"] {
		t.Fatalf("the legacy key is not previously used: %v", keys)
	}

	// The key in use cannot be moved: rotate to another one first.
	rec = f.do("PATCH", skBase+"/"+sid, map[string]any{"status": "revoked"})
	if rec.Code != 400 || skMessage(t, rec) != "Rotate to another key first." {
		t.Fatalf("revoke in use: %d %s", rec.Code, rec.Body)
	}
	// Setting the state a key has changes nothing.
	do("PATCH", skBase+"/"+sid, map[string]any{"status": "in_use"}, 200)

	// The legacy secret is trusted until the anon and service_role keys are off.
	lid := legacy["id"].(string)
	rec = f.do("PATCH", skBase+"/"+lid, map[string]any{"status": "revoked"})
	if rec.Code != 409 || skMessage(t, rec) != "Disable the legacy anon and service_role API keys before revoking the legacy JWT secret." {
		t.Fatalf("revoke legacy: %d %s", rec.Code, rec.Body)
	}
	f.mustDo("PUT", "/v1/projects/"+testRef+"/api-keys/legacy?enabled=false", nil, 200)
	if k := do("PATCH", skBase+"/"+lid, map[string]any{"status": "revoked"}, 200); k["status"] != "revoked" {
		t.Fatalf("revoked legacy = %v", k)
	}

	// Keys signed with a revoked secret stay off until the secret is trusted again.
	rec = f.do("PUT", "/v1/projects/"+testRef+"/api-keys/legacy?enabled=true", nil)
	if rec.Code != 409 || !strings.Contains(skMessage(t, rec), "legacy JWT secret is revoked") {
		t.Fatalf("enabling the legacy keys after the revoke: %d %s", rec.Code, rec.Body)
	}

	// Only a revoked key is deleted, and never the legacy one.
	rec = f.do("DELETE", skBase+"/"+lid, nil)
	if rec.Code != 409 || skMessage(t, rec) != "The legacy JWT secret cannot be deleted." {
		t.Fatalf("delete legacy: %d %s", rec.Code, rec.Body)
	}

	// A new key on standby, then back through previously used to revoked, then gone.
	extra := do("POST", skBase, map[string]any{"algorithm": "RS256"}, 201)
	if extra["status"] != "standby" || extra["algorithm"] != "RS256" {
		t.Fatalf("created = %v", extra)
	}
	eid := extra["id"].(string)
	rec = f.do("DELETE", skBase+"/"+eid, nil)
	if rec.Code != 409 || !strings.Contains(skMessage(t, rec), "Only a revoked key can be deleted") {
		t.Fatalf("delete standby: %d %s", rec.Code, rec.Body)
	}
	rec = f.do("PATCH", skBase+"/"+eid, map[string]any{"status": "revoked"})
	if rec.Code != 400 || skMessage(t, rec) != "Move the key to previously used before revoking it." {
		t.Fatalf("revoke standby: %d %s", rec.Code, rec.Body)
	}
	do("PATCH", skBase+"/"+eid, map[string]any{"status": "previously_used"}, 200)
	do("PATCH", skBase+"/"+eid, map[string]any{"status": "revoked"}, 200)
	deleted := do("DELETE", skBase+"/"+eid, nil, 200)
	if deleted["id"] != eid || deleted["status"] != "revoked" {
		t.Fatalf("deleted = %v", deleted)
	}
	if rec := f.do("GET", skBase+"/"+eid, nil); rec.Code != 404 {
		t.Fatalf("a deleted key is still there: %d", rec.Code)
	}

	// Revoked keys go back to standby when none is waiting.
	if k := do("PATCH", skBase+"/"+lid, map[string]any{"status": "standby"}, 200); k["status"] != "standby" {
		t.Fatalf("un-revoked = %v", k)
	}

	// Rotating to a key that is created in use: the old key in use becomes previously used.
	made := do("POST", skBase, map[string]any{"algorithm": "ES256", "status": "in_use"}, 201)
	if made["status"] != "in_use" {
		t.Fatalf("created in use = %v", made)
	}
	if k := skByStatus(skList(t, f), "in_use"); k["id"] != made["id"] {
		t.Fatalf("in use = %v", k)
	}

	for _, b := range bodies {
		if strings.Contains(b, `"d":`) || strings.Contains(b, `"p":`) || strings.Contains(b, `"k":`) || strings.Contains(b, "private") {
			t.Errorf("a response carries a private member: %s", b)
		}
	}
	for _, rec := range f.mgr.signing[testRef].Records() {
		for _, b := range bodies {
			for _, secret := range privateParts(t, rec) {
				if strings.Contains(b, secret) {
					t.Errorf("a response carries private material of %s", rec.ID)
				}
			}
		}
	}
}

// privateParts returns the private members of a record's JWK, to look for them in what the API sent.
func privateParts(t *testing.T, r secrets.SigningKeyRecord) []string {
	t.Helper()
	if len(r.PrivateJWK) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(r.PrivateJWK, &m); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, k := range []string{"d", "p", "q", "dp", "dq", "qi", "k"} {
		if v, ok := m[k].(string); ok && len(v) > 8 {
			out = append(out, v)
		}
	}
	return out
}

// A key that is imported keeps its kid; what is not a key of the algorithm is refused with the reason.
func TestSigningKeysImport(t *testing.T) {
	f := newFixture(t)
	f.mustDo("POST", skBase+"/legacy", nil, 201)

	key, err := secrets.GenerateSigningKey(testRef, secrets.AlgES256, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var priv map[string]any
	_ = json.Unmarshal(key.PrivateJWK, &priv)
	kid, _ := priv["kid"].(string)
	// The standby slot is taken by the migration: import in use, as the guide does for a key from a hosted project.
	rec := f.mustDo("POST", skBase, map[string]any{"algorithm": "ES256", "status": "in_use", "private_jwk": priv}, 201)
	got := bodyMap(t, rec)
	if got["id"] != kid || got["status"] != "in_use" || got["algorithm"] != "ES256" {
		t.Fatalf("imported = %v", got)
	}
	if strings.Contains(rec.Body.String(), `"d"`) {
		t.Fatalf("the import's answer carries the private key: %s", rec.Body)
	}
	// The same key twice.
	if rec := f.do("POST", skBase, map[string]any{"algorithm": "ES256", "status": "in_use", "private_jwk": priv}); rec.Code != 409 {
		t.Fatalf("importing twice: %d %s", rec.Code, rec.Body)
	}

	// An HS256 shared secret is imported as {kty: oct, k}.
	hs := map[string]any{"kty": "oct", "k": "c2VjcmV0LXNlY3JldC1zZWNyZXQtc2VjcmV0LXNlY3JldA", "alg": "HS256"}
	rec = f.mustDo("POST", skBase, map[string]any{"algorithm": "HS256", "status": "in_use", "private_jwk": hs}, 201)
	if g := bodyMap(t, rec); g["algorithm"] != "HS256" || g["public_jwk"] != nil || g["status"] != "in_use" {
		t.Fatalf("imported HS256 = %v", g)
	}

	for name, c := range map[string]struct {
		body map[string]any
		want string
	}{
		"EdDSA":              {map[string]any{"algorithm": "EdDSA"}, "EdDSA signing keys are not available yet."},
		"unknown algorithm":  {map[string]any{"algorithm": "PS512"}, "algorithm must be one of"},
		"no algorithm":       {map[string]any{"status": "standby"}, "algorithm must be one of"},
		"bad status":         {map[string]any{"algorithm": "ES256", "status": "revoked"}, "status must be in_use or standby"},
		"key of another alg": {map[string]any{"algorithm": "RS256", "private_jwk": priv}, "An RS256 key must be an RSA key"},
		"public key only":    {map[string]any{"algorithm": "ES256", "status": "in_use", "private_jwk": map[string]any{"kty": "EC", "crv": "P-256", "x": priv["x"], "y": priv["y"]}}, "private"},
	} {
		rec := f.do("POST", skBase, c.body)
		if rec.Code != 400 || !strings.Contains(skMessage(t, rec), c.want) {
			t.Errorf("%s: %d %s, want 400 containing %q", name, rec.Code, rec.Body, c.want)
		}
	}
	if rec := f.do("POST", skBase, "not json"); rec.Code != 400 {
		t.Errorf("a body that is not JSON: %d", rec.Code)
	}
}

// The body of a PATCH is {status} and nothing else (hosted's schema has no other member).
func TestSigningKeysUpdateBody(t *testing.T) {
	f := newFixture(t)
	f.mustDo("POST", skBase+"/legacy", nil, 201)
	id := skByStatus(skList(t, f), "standby")["id"].(string)
	for name, body := range map[string]any{
		"no body":                nil,
		"empty object":           map[string]any{},
		"bad status":             map[string]any{"status": "sleeping"},
		"extra member":           map[string]any{"status": "in_use", "algorithm": "RS256"},
		"status is not a string": map[string]any{"status": 3},
	} {
		if rec := f.do("PATCH", skBase+"/"+id, body); rec.Code != 400 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if k := skByStatus(skList(t, f), "standby"); k == nil || k["id"] != id {
		t.Fatalf("a refused update changed the key: %v", skList(t, f))
	}
	// An upper-case id is the same key.
	f.mustDo("PATCH", skBase+"/"+strings.ToUpper(id), map[string]any{"status": "in_use"}, 200)
}

// Hosted throttles changes to the keys; the answer is a 429 with the sentence Studio parses the time from.
// A migration is not a change that starts the clock.
func TestSigningKeysThrottle(t *testing.T) {
	f := newFixture(t)
	f.mgr.sign.cooldown = 5 * time.Minute
	f.mustDo("POST", skBase+"/legacy", nil, 201)
	id := skByStatus(skList(t, f), "standby")["id"].(string)
	f.mustDo("PATCH", skBase+"/"+id, map[string]any{"status": "in_use"}, 200)

	for name, c := range map[string]struct {
		method, path string
		body         any
	}{
		"create": {"POST", skBase, map[string]any{"algorithm": "ES256"}},
		"update": {"PATCH", skBase + "/" + id, map[string]any{"status": "standby"}},
		"delete": {"DELETE", skBase + "/" + id, nil},
	} {
		rec := f.do(c.method, c.path, c.body)
		msg := skMessage(t, rec)
		m := regexp.MustCompile(`^Please wait until (\S+) before attempting this request again\.$`).FindStringSubmatch(msg)
		if rec.Code != 429 || m == nil {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
			continue
		}
		until, err := time.Parse(time.RFC3339, m[1])
		if err != nil || time.Until(until) < 4*time.Minute {
			t.Errorf("%s: the time in %q is %v (%v)", name, msg, until, err)
		}
		if ra := rec.Header().Get("Retry-After"); ra == "" {
			t.Errorf("%s: no Retry-After", name)
		}
	}
	// Reading is not throttled.
	f.mustDo("GET", skBase, nil, 200)
}

// A change that fails while it is applied leaves the previous keys in use and says so; a replica that
// cannot follow leaves the change in force and is named.
func TestSigningKeysFailures(t *testing.T) {
	f := newFixture(t)
	f.mustDo("POST", skBase+"/legacy", nil, 201)
	before := skList(t, f)
	id := skByStatus(before, "standby")["id"].(string)

	f.mgr.sign.applyErr = errors.New("PostgREST did not accept the key")
	rec := f.do("PATCH", skBase+"/"+id, map[string]any{"status": "in_use"})
	if rec.Code != 500 || skMessage(t, rec) != "Failed to apply the change to the signing keys; the previous keys are back in use" {
		t.Fatalf("failed apply: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "PostgREST did not accept") {
		t.Errorf("the cause is in the answer: %s", rec.Body)
	}
	if k := skByStatus(skList(t, f), "in_use"); k == nil || k["algorithm"] != "HS256" {
		t.Fatalf("the failed rotation changed the keys: %v", skList(t, f))
	}

	f.mgr.sign.applyErr = nil
	f.mgr.sign.replicas = &lifecycle.ReplicaKeysError{Failed: []lifecycle.ReplicaKeyFailure{{Identifier: "replica-b", NodeID: "n2", Err: errors.New("down")}}}
	rec = f.do("PATCH", skBase+"/"+id, map[string]any{"status": "in_use"})
	if rec.Code != 500 || !strings.Contains(skMessage(t, rec), "read replica replica-b could not be updated") {
		t.Fatalf("replica failure: %d %s", rec.Code, rec.Body)
	}
	if k := skByStatus(skList(t, f), "in_use"); k["id"] != id {
		t.Fatalf("the rotation is not in force: %v", skList(t, f))
	}
	f.mgr.sign.replicas = &lifecycle.ReplicaKeysError{Err: errors.New("registry")}
	rec = f.do("POST", skBase, map[string]any{"algorithm": "ES256"})
	if rec.Code != 500 || !strings.Contains(skMessage(t, rec), "could not be listed") {
		t.Fatalf("replicas not listed: %d %s", rec.Code, rec.Body)
	}
}

// The legacy secret of a project that has signing keys is changed through the keys: Studio's PATCH on the
// secret is a 409 with the sentence the dashboard itself shows.
func TestJWTSecretChangeIsRefusedAfterMigrating(t *testing.T) {
	f := newFixture(t)
	f.mustDo("PATCH", jwtSecretPath, map[string]any{"jwt_secret": hostedSecret, "change_tracking_id": "a"}, 200)
	f.mustDo("POST", skBase+"/legacy", nil, 201)
	rec := f.do("PATCH", jwtSecretPath, map[string]any{"jwt_secret": hostedSecret, "change_tracking_id": "b"})
	if rec.Code != 409 || skMessage(t, rec) != "Legacy JWT secret can only be changed by rotating to a standby key and then revoking it." {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if len(f.mgr.jwtSecrets) != 1 {
		t.Fatalf("the refused change reached the manager: %v", f.mgr.jwtSecrets)
	}
	if st, _ := jwtStatus(t, f, jwtStatusPath).(map[string]any); st["change_tracking_id"] != "a" {
		t.Fatalf("the refusal replaced the last status: %v", st)
	}
}

func TestSigningKeysNeedALifecycleThatCanDoIt(t *testing.T) {
	f := newFixture(t)
	f.srv.mgr = managerWithoutJWT{f.mgr}
	if rec := f.do("GET", skBase, nil); rec.Code != 501 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

// Once the legacy secret is revoked the API's own calls to a project's services carry a token of the key in
// use, because the legacy service_role key is dead; before that they carry the legacy key.
func TestServiceKeyFollowsTheKeyInUse(t *testing.T) {
	now := time.Now()
	k, err := secrets.NewProjectKeys(testRef, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := serviceKey(k, testRef, now); got != k.ServiceRoleKey {
		t.Fatal("a legacy project must keep using its service_role key")
	}
	if err := k.UseNewSigningKey(testRef, secrets.AlgES256, now); err != nil {
		t.Fatal(err)
	}
	if got := serviceKey(k, testRef, now); got != k.ServiceRoleKey {
		t.Fatal("while the legacy secret is trusted the legacy key stays")
	}
	legacy := k.Signing.Legacy()
	plan, err := k.Signing.Transition(legacy.ID, secrets.SigningRevoked, secrets.TransitionOpts{Now: now, LegacyDisabled: true})
	if err != nil {
		t.Fatal(err)
	}
	k.Signing = plan.Set
	tok := serviceKey(k, testRef, now)
	if tok == k.ServiceRoleKey {
		t.Fatal("a revoked legacy key was presented")
	}
	claims, err := k.VerifyJWT(tok)
	if err != nil || claims["role"] != secrets.RoleServiceRole {
		t.Fatalf("the token does not verify as service_role: %v %v", claims, err)
	}
	if _, err := secrets.ParseHS256(k.ServiceRoleKey, k.JWTSecret); err != nil {
		t.Fatalf("the legacy key no longer parses: %v", err)
	}
	if _, err := k.VerifyJWT(k.ServiceRoleKey); err == nil {
		t.Fatal("the revoked legacy key still verifies")
	}
}

// x-graphql-authorization carries a user's access token, which is signed by a signing key once the project has one.
func TestGraphQLVerifiesTokensOfSigningKeys(t *testing.T) {
	now := time.Now()
	k, _ := secrets.NewProjectKeys(testRef, now)
	claims := jwt.MapClaims{"sub": "u", "role": "authenticated", "exp": now.Add(time.Hour).Unix()}
	legacyTok, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(k.JWTSecret))
	if !verifiesWith(legacyTok, k) {
		t.Fatal("a legacy token does not verify")
	}
	if err := k.UseNewSigningKey(testRef, secrets.AlgRS256, now); err != nil {
		t.Fatal(err)
	}
	tok, err := k.SignJWT(claims)
	if err != nil {
		t.Fatal(err)
	}
	if !verifiesWith(tok, k) || !verifiesWith(legacyTok, k) {
		t.Fatal("tokens of the key in use and of the legacy secret must verify")
	}
	other, _ := secrets.NewProjectKeys("bbbbbbbbbbbbbbbbbbbb", now)
	_ = other.UseNewSigningKey("bbbbbbbbbbbbbbbbbbbb", secrets.AlgRS256, now)
	foreign, _ := other.SignJWT(claims)
	if verifiesWith(foreign, k) {
		t.Fatal("a token of another project's key verifies")
	}
	if verifiesWith(tok, nil) || verifiesWith("x.y.z", k) {
		t.Fatal("garbage verifies")
	}
}

// The dashboard's temporary service_role key is signed with the key in use, so the gateway still accepts
// it after the legacy JWT secret is revoked.
func TestTemporaryKeyFollowsTheKeyInUse(t *testing.T) {
	f := newFixture(t)
	now := time.Now()
	k, err := secrets.NewProjectKeys(testRef, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.UseNewSigningKey(testRef, secrets.AlgES256, now); err != nil {
		t.Fatal(err)
	}
	plan, err := k.Signing.Transition(k.Signing.Legacy().ID, secrets.SigningRevoked, secrets.TransitionOpts{Now: now, LegacyDisabled: true})
	if err != nil {
		t.Fatal(err)
	}
	f.mgr.signing[testRef] = plan.Set
	rec := f.do("POST", "/platform/projects/"+testRef+"/api-keys/temporary", nil)
	if rec.Code != 201 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	keys, _ := f.mgr.Keys(nil, testRef) //nolint:staticcheck
	claims, err := keys.VerifyJWT(jsonField(t, rec, "api_key").(string))
	if err != nil || claims["role"] != "service_role" || claims[secrets.TemporaryClaim] != true {
		t.Fatalf("the temporary key does not verify after the legacy secret is revoked: %v %v", claims, err)
	}
}
