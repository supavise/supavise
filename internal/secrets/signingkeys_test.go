package secrets

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

const testRef = "abcdefghijklmnopqrst"

var (
	rsaOnce sync.Once
	rsaKey  SigningKeyRecord
)

// someRSA is one generated RS256 key shared by the tests (generating one costs a moment).
func someRSA(t *testing.T) SigningKeyRecord {
	t.Helper()
	rsaOnce.Do(func() {
		var err error
		rsaKey, err = GenerateSigningKey(testRef, AlgRS256, t0)
		if err != nil {
			panic(err)
		}
	})
	r := rsaKey
	r.ID = NewUUID() // a copy with its own id would not match the kid inside the JWK; callers re-import
	return rsaKey
}

func mustGen(t *testing.T, alg string) SigningKeyRecord {
	t.Helper()
	if alg == AlgRS256 {
		return someRSA(t)
	}
	r, err := GenerateSigningKey(testRef, alg, t0)
	if err != nil {
		t.Fatalf("generate %s: %v", alg, err)
	}
	return r
}

// migrated returns a set migrated with algorithm alg: legacy in use, the new key on standby.
func migrated(t *testing.T, alg string) *SigningSet {
	t.Helper()
	p, err := MigrateLegacy(testRef, alg, t0)
	if err != nil {
		t.Fatal(err)
	}
	return p.Set
}

func rotated(t *testing.T, s *SigningSet) *SigningSet {
	t.Helper()
	p, err := s.Transition(s.Standby().ID, SigningInUse, TransitionOpts{Now: t0.Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	return p.Set
}

func member(t *testing.T, raw []byte, name string) (any, bool) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("not a JSON object: %s", raw)
	}
	v, ok := m[name]
	return v, ok
}

var privateMembers = []string{"d", "p", "q", "dp", "dq", "qi", "k"}

func TestGeneratedKeyShapes(t *testing.T) {
	for _, alg := range []string{AlgES256, AlgRS256, AlgHS256} {
		r := mustGen(t, alg)
		if !ValidKeyID(r.ID) {
			t.Errorf("%s: the id %q is not a valid key id", alg, r.ID)
		}
		for name, want := range map[string]string{"alg": alg, "kid": r.ID, "use": "sig"} {
			if v, _ := member(t, r.PrivateJWK, name); v != want {
				t.Errorf("%s: private %s = %v, want %s", alg, name, v, want)
			}
		}
		if ops, _ := member(t, r.PrivateJWK, "key_ops"); fmt.Sprint(ops) != "[sign verify]" {
			t.Errorf("%s: private key_ops = %v", alg, ops)
		}
		if alg == AlgHS256 {
			if len(r.PublicJWK) != 0 {
				t.Errorf("an HS256 key has no public JWK")
			}
			continue
		}
		if ops, _ := member(t, r.PublicJWK, "key_ops"); fmt.Sprint(ops) != "[verify]" {
			t.Errorf("%s: public key_ops = %v", alg, ops)
		}
		for _, m := range privateMembers {
			if _, has := member(t, r.PublicJWK, m); has {
				t.Errorf("%s: the public JWK has the private member %q", alg, m)
			}
		}
	}
	if _, err := GenerateSigningKey(testRef, AlgEdDSA, t0); !errors.Is(err, ErrEdDSANotAvailable) {
		t.Errorf("EdDSA: err = %v", err)
	}
	if _, err := GenerateSigningKey(testRef, "PS256", t0); err == nil {
		t.Error("PS256 was generated")
	}
}

func TestRecordShowsNoPrivateMaterial(t *testing.T) {
	r := mustGen(t, AlgES256)
	d, _ := member(t, r.PrivateJWK, "d")
	for name, s := range map[string]string{
		"json":   mustJSON(t, r),
		"string": r.String(),
		"%v":     fmt.Sprintf("%v", r),
		"%+v":    fmt.Sprintf("%+v", r),
		"%#v":    fmt.Sprintf("%#v", r),
		"log":    logText(r),
	} {
		if strings.Contains(s, d.(string)) {
			t.Errorf("%s shows the private key: %s", name, s)
		}
	}
	// The stored form is the one place the private JWK is.
	b, err := MarshalSigningKey(r)
	if err != nil || !strings.Contains(string(b), d.(string)) {
		t.Errorf("the stored form lost the private JWK: %v", err)
	}
	back, err := UnmarshalSigningKey(b)
	if err != nil || back.ID != r.ID || string(back.PrivateJWK) != string(r.PrivateJWK) {
		t.Errorf("stored form does not round trip: %v", err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func logText(r SigningKeyRecord) string {
	var sb strings.Builder
	slog.New(slog.NewTextHandler(&sb, nil)).Info("key", "key", r)
	return sb.String()
}

// jwkWith edits a private JWK.
func jwkWith(t *testing.T, raw json.RawMessage, edit func(m map[string]any)) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	edit(m)
	b, _ := json.Marshal(m)
	return b
}

func TestImportValidation(t *testing.T) {
	ec := mustGen(t, AlgES256)
	rs := someRSA(t)
	other := mustGen(t, AlgES256)
	existing := migrated(t, AlgES256)
	taken := existing.Standby().ID
	smallRSA, _ := rsa.GenerateKey(rand.Reader, 1024)
	otherCurve, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	short := base64.RawURLEncoding.EncodeToString(make([]byte, 16))
	good32 := base64.RawURLEncoding.EncodeToString(RandomBytes(32))
	otherD, _ := member(t, other.PrivateJWK, "d")
	b64u := base64.RawURLEncoding.EncodeToString

	cases := []struct {
		name string
		alg  string
		jwk  json.RawMessage
		want string // substring of the refusal; "" = accepted
	}{
		{"ES256 as generated", AlgES256, ec.PrivateJWK, ""},
		{"RS256 as generated", AlgRS256, rs.PrivateJWK, ""},
		{"HS256 oct without alg (Studio)", AlgHS256, []byte(`{"kty":"oct","k":"` + good32 + `"}`), ""},
		{"EdDSA is refused", AlgEdDSA, []byte(`{"kty":"OKP","crv":"Ed25519"}`), "EdDSA signing keys are not available yet."},
		{"not JSON", AlgES256, []byte(`[1]`), "not a JSON object"},
		{"alg disagrees", AlgES256, jwkWith(t, ec.PrivateJWK, func(m map[string]any) { m["alg"] = "RS256" }), "does not match"},
		{"RSA given for ES256", AlgES256, rs.PrivateJWK, "must be an EC key"},
		{"EC given for RS256", AlgRS256, ec.PrivateJWK, "must be an RSA key"},
		{"missing d", AlgES256, jwkWith(t, ec.PrivateJWK, func(m map[string]any) { delete(m, "d") }), "must be private"},
		{"d of another key", AlgES256, jwkWith(t, ec.PrivateJWK, func(m map[string]any) { m["d"] = otherD }), "does not belong"},
		{"point off the curve", AlgES256, jwkWith(t, ec.PrivateJWK, func(m map[string]any) { m["y"] = b64u(make([]byte, 32)) }), "does not belong"},
		{"wrong curve", AlgES256, []byte(fmt.Sprintf(`{"kty":"EC","crv":"P-384","x":"%s","y":"%s","d":"%s"}`, b64u(otherCurve.X.Bytes()), b64u(otherCurve.Y.Bytes()), b64u(otherCurve.D.Bytes()))), "P-256"},
		{"RSA 1024 bits", AlgRS256, rsaJWK("", &smallRSA.PublicKey, smallRSA, opsSignVerify).json(), "at least 2048"},
		{"RSA exponent 3", AlgRS256, jwkWith(t, rs.PrivateJWK, func(m map[string]any) { m["e"] = b64u([]byte{3}) }), "65537"},
		{"RSA missing p", AlgRS256, jwkWith(t, rs.PrivateJWK, func(m map[string]any) { delete(m, "p") }), "must be private"},
		{"RSA inconsistent d", AlgRS256, jwkWith(t, rs.PrivateJWK, func(m map[string]any) { m["d"] = b64u([]byte{1, 2, 3, 4}) }), "not consistent"},
		{"HS256 16 bytes", AlgHS256, []byte(`{"kty":"oct","k":"` + short + `"}`), "at least 32 bytes"},
		{"HS256 wrong kty", AlgHS256, ec.PrivateJWK, "must be an oct key"},
		{"kid is not a uuid", AlgES256, jwkWith(t, ec.PrivateJWK, func(m map[string]any) { m["kid"] = "my-key" }), "kid must be a uuid"},
		{"kid is in use", AlgES256, jwkWith(t, ec.PrivateJWK, func(m map[string]any) { m["kid"] = taken }), "kid exists"},
		{"use is enc", AlgES256, jwkWith(t, ec.PrivateJWK, func(m map[string]any) { m["use"] = "enc" }), "use"},
		{"ext is false", AlgES256, jwkWith(t, ec.PrivateJWK, func(m map[string]any) { m["ext"] = false }), "ext"},
		{"key_ops encrypt", AlgES256, jwkWith(t, ec.PrivateJWK, func(m map[string]any) { m["key_ops"] = []string{"encrypt"} }), "key_ops"},
		{"unknown algorithm", "PS256", ec.PrivateJWK, "not a signing key algorithm"},
	}
	for _, c := range cases {
		r, err := ImportSigningKey(testRef, c.alg, c.jwk, existing, t0)
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
				continue
			}
			if string(r.PrivateJWK) == string(c.jwk) && c.alg == AlgHS256 {
				t.Errorf("%s: the stored JWK is the input, not a rebuilt one", c.name)
			}
			if _, err := parseRecord(r); err != nil {
				t.Errorf("%s: the stored record does not parse: %v", c.name, err)
			}
			continue
		}
		var se *SigningError
		if err == nil || !strings.Contains(err.Error(), c.want) || !errors.As(err, &se) {
			t.Errorf("%s: err = %v, want a SigningError containing %q", c.name, err, c.want)
		}
	}
	// A kid in the input is kept when it is valid and unused, and the stored JWKs carry it.
	kid := NewUUID()
	r, err := ImportSigningKey(testRef, AlgES256, jwkWith(t, ec.PrivateJWK, func(m map[string]any) { m["kid"] = strings.ToUpper(kid) }), existing, t0)
	if err != nil || r.ID != kid {
		t.Fatalf("the key's own kid is not kept: %v %q", err, r.ID)
	}
	if v, _ := member(t, r.PublicJWK, "kid"); v != kid {
		t.Errorf("the public JWK has the kid %v", v)
	}
	// The same key imported without a kid gets a new one; the JWK is not the input's.
	r2, err := ImportSigningKey(testRef, AlgES256, jwkWith(t, ec.PrivateJWK, func(m map[string]any) { delete(m, "kid") }), existing, t0)
	if err != nil || r2.ID == "" || r2.ID == ec.ID {
		t.Errorf("import without kid: %v %q", err, r2.ID)
	}
}

func TestImportPublicKey(t *testing.T) {
	ec := mustGen(t, AlgES256)
	s := migrated(t, AlgES256)
	r, err := ImportPublicKey(testRef, ec.PublicJWK, s, t0)
	if err != nil || !r.PublicOnly || r.Algorithm != AlgES256 || len(r.PrivateJWK) != 0 {
		t.Fatalf("import a public key: %+v %v", r, err)
	}
	if _, err := ImportPublicKey(testRef, ec.PrivateJWK, s, t0); err == nil || !strings.Contains(err.Error(), "private material") {
		t.Errorf("a private JWK was taken as public: %v", err)
	}
	if _, err := ImportPublicKey(testRef, []byte(`{"kty":"OKP","crv":"Ed25519","x":"AA"}`), s, t0); !errors.Is(err, ErrEdDSANotAvailable) {
		t.Errorf("an OKP key: %v", err)
	}
	if _, err := ImportPublicKey(testRef, []byte(`{"kty":"oct","k":"AAAA"}`), s, t0); err == nil {
		t.Error("an oct key was taken as public")
	}
	// It verifies, previously used, and never signs.
	plan, err := s.CreatePublic(r, TransitionOpts{Now: t0})
	if err != nil {
		t.Fatal(err)
	}
	tok := signWith(t, ec, nil)
	if _, used, err := plan.Set.Verify(tok, "secret", jwt.WithoutClaimsValidation()); err != nil || used == nil || used.ID != r.ID {
		// the token was signed with the key's own id, which the import kept
		t.Errorf("a token of the imported public key does not verify: %v", err)
	}
	if _, err := plan.Set.Transition(r.ID, SigningStandby, TransitionOpts{Now: t0}); err == nil || !strings.Contains(err.Error(), "cannot sign") {
		t.Errorf("a public-only key was moved to standby: %v", err)
	}
}

// signWith signs a token with the private JWK of rec (as an outside party that holds the key would).
func signWith(t *testing.T, rec SigningKeyRecord, claims jwt.MapClaims) string {
	t.Helper()
	pk, err := parseRecord(rec)
	if err != nil {
		t.Fatal(err)
	}
	if claims == nil {
		claims = jwt.MapClaims{"sub": "u", "role": "authenticated"}
	}
	var tok *jwt.Token
	switch rec.Algorithm {
	case AlgES256:
		tok = jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	case AlgRS256:
		tok = jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	}
	tok.Header["kid"] = rec.ID
	s, err := tok.SignedString(pk.signer)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func statusOf(s *SigningSet, id string) SigningStatus {
	r, _ := s.Record(id)
	return r.Status
}

func TestMigrateLegacy(t *testing.T) {
	p, err := MigrateLegacy(testRef, AlgES256, t0)
	if err != nil {
		t.Fatal(err)
	}
	s := p.Set
	if !s.Migrated() || s.InUse() == nil || !s.InUse().Legacy || s.InUse().Algorithm != AlgHS256 {
		t.Fatalf("legacy must be in use after the migration: %+v", s.InUse())
	}
	if sb := s.Standby(); sb == nil || sb.Algorithm != AlgES256 {
		t.Fatalf("a new ES256 key must be on standby: %+v", sb)
	}
	if !s.LegacyTrusted() || s.AsymmetricInUse() {
		t.Error("legacy is trusted and in use")
	}
	if p.Kind != PlanMigrated || len(p.Changed) != 2 || !p.TrustGrew || p.SignerChanged {
		t.Errorf("plan = %+v", p)
	}
	if !s.meta.LastChangeAt.IsZero() {
		t.Error("the migration started the cooldown")
	}
	// Legacy mode: a nil set.
	var none *SigningSet
	if none.Migrated() || !none.LegacyTrusted() || none.InUse() != nil || none.AsymmetricInUse() {
		t.Error("the nil set is not the legacy mode")
	}
	if string(none.PublicJWKS()) != `{"keys":[]}` {
		t.Errorf("the legacy mode JWKS = %s", none.PublicJWKS())
	}
}

// TestTransitionTable pins every row of the state machine (design 4.2).
func TestTransitionTable(t *testing.T) {
	type start struct{ legacy, a, b SigningStatus } // statuses of the legacy key, key A and key B
	// build makes a set with legacy L, key A and optionally key B in the given states.
	build := func(t *testing.T, st start) (*SigningSet, string, string, string) {
		t.Helper()
		a, b := mustGen(t, AlgES256), mustGen(t, AlgES256)
		l := SigningKeyRecord{ID: NewUUID(), Algorithm: AlgHS256, Legacy: true, Signed: true, Status: st.legacy, Ref: testRef, CreatedAt: t0, UpdatedAt: t0}
		a.Status, b.Status = st.a, st.b
		a.Signed, b.Signed = st.a != SigningStandby, st.b != SigningStandby
		recs := []SigningKeyRecord{l, a}
		if st.b != "" {
			recs = append(recs, b)
		}
		s, err := NewSigningSet(recs, SigningMeta{})
		if err != nil {
			t.Fatalf("%+v: %v", st, err)
		}
		return s, l.ID, a.ID, b.ID
	}
	const (
		in, sb, pu, rv = SigningInUse, SigningStandby, SigningPreviouslyUsed, SigningRevoked
	)
	cases := []struct {
		name  string
		st    start
		key   string // "L", "A" or "B"
		to    SigningStatus
		kind  SigningErrorKind // 0 = allowed
		msg   string
		after map[string]SigningStatus // statuses afterwards by L/A/B
	}{
		{"rotate: standby to in_use", start{in, sb, ""}, "A", in, 0, "", map[string]SigningStatus{"L": pu, "A": in}},
		{"standby to previously_used", start{in, sb, ""}, "A", pu, 0, "", map[string]SigningStatus{"L": in, "A": pu}},
		{"standby to revoked is refused", start{in, sb, ""}, "A", rv, SigningInvalid, "previously used before revoking", nil},
		{"previously_used to standby", start{in, pu, ""}, "A", sb, 0, "", map[string]SigningStatus{"A": sb}},
		{"previously_used to standby with another on standby", start{in, pu, sb}, "A", sb, SigningConflict, "one standby key", nil},
		{"previously_used to revoked", start{in, pu, ""}, "A", rv, 0, "", map[string]SigningStatus{"A": rv}},
		{"previously_used to in_use is refused", start{in, pu, ""}, "A", in, SigningInvalid, "Move the key to standby, then rotate.", nil},
		{"revoked to standby restores trust", start{in, rv, ""}, "A", sb, 0, "", map[string]SigningStatus{"A": sb}},
		{"revoked to standby with another on standby", start{in, rv, sb}, "A", sb, SigningConflict, "one standby key", nil},
		{"revoked to in_use is refused", start{in, rv, sb}, "A", in, SigningInvalid, "Move the key to standby, then rotate.", nil},
		{"revoked to previously_used is refused", start{in, rv, ""}, "A", pu, SigningInvalid, "standby first", nil},
		{"in_use to standby is refused", start{pu, in, ""}, "A", sb, SigningInvalid, "Rotate to another key first.", nil},
		{"in_use to previously_used is refused", start{pu, in, ""}, "A", pu, SigningInvalid, "Rotate to another key first.", nil},
		{"in_use to revoked is refused", start{pu, in, ""}, "A", rv, SigningInvalid, "Rotate to another key first.", nil},
		{"legacy: previously_used to standby then rotate path", start{pu, in, ""}, "L", sb, 0, "", map[string]SigningStatus{"L": sb}},
		{"legacy: revoke needs the legacy API keys off", start{pu, in, ""}, "L", rv, SigningConflict, "Disable the legacy anon and service_role API keys", nil},
		{"same status changes nothing", start{in, sb, ""}, "A", sb, 0, "", map[string]SigningStatus{"A": sb}},
	}
	for _, c := range cases {
		s, l, a, b := build(t, c.st)
		ids := map[string]string{"L": l, "A": a, "B": b}
		plan, err := s.Transition(ids[c.key], c.to, TransitionOpts{Now: t0.Add(time.Hour)})
		if c.kind != 0 {
			var se *SigningError
			if !errors.As(err, &se) || se.Kind != c.kind || !strings.Contains(se.Msg, c.msg) {
				t.Errorf("%s: err = %v, want kind %d containing %q", c.name, err, c.kind, c.msg)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		for k, want := range c.after {
			if got := statusOf(plan.Set, ids[k]); got != want {
				t.Errorf("%s: %s is %s, want %s", c.name, k, got, want)
			}
		}
		// The receiver never changes.
		if statusOf(s, ids[c.key]) != map[SigningStatus]SigningStatus{}[c.to] && statusOf(s, ids[c.key]) == c.to && c.st.a != c.to && c.key == "A" {
			t.Errorf("%s: the old set changed", c.name)
		}
	}
	// The legacy secret can be revoked once the legacy keys are off, and then it stops verifying.
	s, l, _, _ := build(t, start{pu, in, ""})
	plan, err := s.Transition(l, rv, TransitionOpts{Now: t0, LegacyDisabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Set.LegacyTrusted() || !plan.LegacyTrustChanged || !plan.TrustShrank || plan.TrustGrew || plan.SignerChanged {
		t.Errorf("revoke of the legacy key: %+v", plan)
	}
	// Un-revoking it restores the trust.
	plan, err = plan.Set.Transition(l, sb, TransitionOpts{Now: t0})
	if err != nil || !plan.Set.LegacyTrusted() || !plan.LegacyTrustChanged || !plan.TrustGrew {
		t.Errorf("un-revoke of the legacy key: %+v %v", plan, err)
	}
	// An unknown id and a legacy-mode set are not found.
	var se *SigningError
	if _, err := s.Transition(NewUUID(), sb, TransitionOpts{}); !errors.As(err, &se) || se.Kind != SigningNotFound {
		t.Errorf("unknown id: %v", err)
	}
	var none *SigningSet
	if _, err := none.Transition(l, sb, TransitionOpts{}); !errors.As(err, &se) || se.Kind != SigningNotFound {
		t.Errorf("legacy mode: %v", err)
	}
}

func TestRotationPlan(t *testing.T) {
	s := migrated(t, AlgES256)
	std := s.Standby().ID
	legacy := s.Legacy().ID
	plan, err := s.Transition(std, SigningInUse, TransitionOpts{Now: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	ns := plan.Set
	if ns.InUse().ID != std || statusOf(ns, legacy) != SigningPreviouslyUsed || ns.Standby() != nil {
		t.Errorf("after rotation: in use %s, legacy %s", ns.InUse().ID, statusOf(ns, legacy))
	}
	// The services learn the standby key when it is rotated in: it never signed, so they did not trust it.
	if plan.Kind != PlanRotated || !plan.SignerChanged || !plan.TrustGrew || plan.TrustShrank || plan.LegacyTrustChanged {
		t.Errorf("a rotation changes the signer and makes the new key trusted: %+v", plan)
	}
	if len(plan.Changed) != 2 || ns.Meta().Version != s.Meta().Version+1 || !ns.Meta().LastChangeAt.Equal(t0.Add(time.Hour)) {
		t.Errorf("changed=%d meta=%+v", len(plan.Changed), ns.Meta())
	}
	// The old set is untouched, so an apply that fails can go back to it.
	if s.InUse().ID != legacy || statusOf(s, std) != SigningStandby {
		t.Error("Transition changed the set it was called on")
	}
	if !ns.AsymmetricInUse() {
		t.Error("an asymmetric key is in use after the rotation")
	}
	// NeedsKeySet is what keeps a migrated project that signs with the legacy secret rendering as a
	// legacy project: the standby key only exists in the registry until it is rotated in.
	if s.NeedsKeySet() || !ns.NeedsKeySet() || (*SigningSet)(nil).NeedsKeySet() {
		t.Errorf("NeedsKeySet: migrated %v, rotated %v", s.NeedsKeySet(), ns.NeedsKeySet())
	}
	if len(s.Advertised()) != 2 || len(s.Verifies()) != 1 {
		t.Errorf("the standby is advertised (%d) but not trusted (%d)", len(s.Advertised()), len(s.Verifies()))
	}
}

func TestCreateDeleteRules(t *testing.T) {
	o := TransitionOpts{Now: t0.Add(time.Hour)}
	var none *SigningSet
	if _, err := none.Create(mustGen(t, AlgES256), SigningStandby, o); err == nil || !strings.Contains(err.Error(), "Migrate the legacy JWT secret") {
		t.Errorf("create in legacy mode: %v", err)
	}
	s := migrated(t, AlgES256)
	if _, err := s.Create(mustGen(t, AlgES256), SigningStandby, o); err == nil || !strings.Contains(err.Error(), "one standby key") {
		t.Errorf("a second standby: %v", err)
	}
	plan, err := s.Create(mustGen(t, AlgES256), SigningInUse, o)
	if err != nil {
		t.Fatalf("create in_use: %v", err)
	}
	if plan.Set.InUse().ID != plan.Key.ID || statusOf(plan.Set, s.Legacy().ID) != SigningPreviouslyUsed || plan.Set.Standby() == nil {
		t.Error("a key created in_use rotates to itself and keeps the standby")
	}
	if !plan.SignerChanged || !plan.TrustGrew {
		t.Errorf("flags: %+v", plan)
	}
	if _, err := s.Create(mustGen(t, AlgES256), SigningRevoked, o); err == nil {
		t.Error("a key was created revoked")
	}
	// Delete: only revoked, never legacy, after the delay.
	s2 := rotated(t, s)
	prev := s2.Legacy().ID
	if _, err := s2.Delete(prev, o); err == nil || !strings.Contains(err.Error(), "legacy JWT secret cannot be deleted") {
		t.Errorf("delete legacy: %v", err)
	}
	k := s2.InUse().ID
	if _, err := s2.Delete(k, o); err == nil || !strings.Contains(err.Error(), "Only a revoked key") {
		t.Errorf("delete in use: %v", err)
	}
	// Revoke the second key (via standby the way the machine requires) and delete it.
	sb, _ := s2.Create(mustGen(t, AlgES256), SigningStandby, o)
	x := sb.Key.ID
	pu, _ := sb.Set.Transition(x, SigningPreviouslyUsed, o)
	rv, err := pu.Set.Transition(x, SigningRevoked, o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rv.Set.Delete(x, TransitionOpts{Now: o.Now.Add(time.Minute), DeleteDelay: time.Hour}); err == nil || !strings.Contains(err.Error(), "revoked less than") {
		t.Errorf("delete before the delay: %v", err)
	}
	del, err := rv.Set.Delete(x, TransitionOpts{Now: o.Now.Add(2 * time.Hour), DeleteDelay: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := del.Set.Record(x); ok || len(del.Deleted) != 1 || del.Key.ID != x {
		t.Errorf("delete plan: %+v", del)
	}
	if _, ok := rv.Set.Record(x); !ok {
		t.Error("Delete changed the set it was called on")
	}
}

func TestCooldown(t *testing.T) {
	s := migrated(t, AlgES256)
	if !s.CooldownUntil(t0, 5*time.Minute).IsZero() {
		t.Error("the cooldown runs after a migration")
	}
	s = rotated(t, s) // at t0+1m
	until := s.CooldownUntil(t0.Add(2*time.Minute), 5*time.Minute)
	if !until.Equal(t0.Add(6 * time.Minute)) {
		t.Errorf("until = %s", until)
	}
	if !s.CooldownUntil(t0.Add(7*time.Minute), 5*time.Minute).IsZero() || !s.CooldownUntil(t0.Add(2*time.Minute), 0).IsZero() {
		t.Error("the cooldown outlives its time or applies at 0")
	}
}

func oneOf(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var out []map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("not an array of objects: %s", raw)
	}
	return out
}

func signers(entries []map[string]any) (n int) {
	for _, e := range entries {
		for _, op := range e["key_ops"].([]any) {
			if op == "sign" {
				n++
			}
		}
	}
	return
}

func TestGoTrueKeysPerState(t *testing.T) {
	const secret = "legacy-secret-legacy-secret-legacy-secret"
	s := migrated(t, AlgES256)
	legacy, std := s.Legacy().ID, s.Standby().ID

	// legacy in use + a standby that never signed: the oct signer alone (the standby is not trusted yet).
	e := oneOf(t, mustStr(t)(s.GoTrueKeysJSON(secret)))
	if len(e) != 1 || signers(e) != 1 || e[0]["kid"] != legacy || e[0]["kty"] != "oct" {
		t.Errorf("legacy in use: %v", e)
	}
	// after the rotation: EC signer, the legacy oct verifies.
	r := rotated(t, s)
	e = oneOf(t, mustStr(t)(r.GoTrueKeysJSON(secret)))
	if len(e) != 2 || signers(e) != 1 || e[0]["kid"] != std || e[0]["d"] == nil || e[1]["kid"] != legacy || e[1]["kty"] != "oct" {
		t.Errorf("after the rotation: %v", e)
	}
	for _, x := range e {
		if x["kty"] == "oct" {
			if x["alg"] != "HS256" {
				t.Errorf("an oct entry without alg turns HS256 off in GoTrue: %v", x)
			}
			if signers([]map[string]any{x}) != 0 {
				t.Error("the legacy entry signs although it is not in use")
			}
		}
	}
	if got := r.GoTrueValidMethods(); got != "ES256,HS256" {
		t.Errorf("valid methods = %q", got)
	}
	// after the revocation: the EC key alone.
	pu, _ := r.Transition(legacy, SigningStandby, TransitionOpts{Now: t0})
	_ = pu
	rv, err := r.Transition(legacy, SigningRevoked, TransitionOpts{Now: t0, LegacyDisabled: true})
	if err != nil {
		t.Fatal(err)
	}
	e = oneOf(t, mustStr(t)(rv.Set.GoTrueKeysJSON(secret)))
	if len(e) != 1 || e[0]["kid"] != std || signers(e) != 1 {
		t.Errorf("after the revocation: %v", e)
	}
	if got := rv.Set.GoTrueValidMethods(); got != "ES256" {
		t.Errorf("valid methods after the revocation = %q", got)
	}
	if strings.Contains(mustStr(t)(rv.Set.GoTrueKeysJSON(secret)), secret) {
		t.Error("the revoked secret is still in GOTRUE_JWT_KEYS")
	}
	// An imported HS256 key as the one in use: an oct signer with its own secret.
	hs, err := ImportSigningKey(testRef, AlgHS256, []byte(`{"kty":"oct","k":"`+base64.RawURLEncoding.EncodeToString(RandomBytes(32))+`"}`), r, t0)
	if err != nil {
		t.Fatal(err)
	}
	cp, err := r.Create(hs, SigningInUse, TransitionOpts{Now: t0})
	if err != nil {
		t.Fatal(err)
	}
	e = oneOf(t, mustStr(t)(cp.Set.GoTrueKeysJSON(secret)))
	if len(e) != 3 || e[0]["kid"] != hs.ID || e[0]["kty"] != "oct" || signers(e) != 1 {
		t.Errorf("imported HS256 in use: %v", e)
	}
	// Legacy mode has no key set to give.
	var none *SigningSet
	if _, err := none.GoTrueKeysJSON(secret); err == nil {
		t.Error("the legacy mode rendered GOTRUE_JWT_KEYS")
	}
}

func mustStr(t *testing.T) func(string, error) string {
	return func(s string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
}

func jwksKids(t *testing.T, raw []byte) (kids []string, doc map[string]any) {
	t.Helper()
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	for _, k := range doc["keys"].([]any) {
		kids = append(kids, k.(map[string]any)["kid"].(string))
	}
	return
}

func TestJWKSContents(t *testing.T) {
	const secret = "legacy-secret-legacy-secret-legacy-secret"
	s := migrated(t, AlgES256)
	legacy, std := s.Legacy().ID, s.Standby().ID

	// Public JWKS: the standby is advertised, the legacy secret never is.
	kids, _ := jwksKids(t, s.PublicJWKS())
	if fmt.Sprint(kids) != fmt.Sprint([]string{std}) {
		t.Errorf("public JWKS = %v", kids)
	}
	// Legacy in use and a standby that never signed: the services need no key set.
	if pr, _ := s.VerifierJWKS(secret, TargetPostgREST); pr != nil {
		t.Errorf("a migrated project that still signs with the legacy secret got a key set: %s", pr)
	}
	// After the rotation PostgREST gets the legacy secret as an oct key; the tenants do not.
	rr := rotated(t, s)
	pr, err := rr.VerifierJWKS(secret, TargetPostgREST)
	if err != nil {
		t.Fatal(err)
	}
	kids, _ = jwksKids(t, pr)
	if len(kids) != 2 || !strings.Contains(string(pr), `"kty":"oct"`) || !strings.Contains(string(pr), base64.RawURLEncoding.EncodeToString([]byte(secret))) {
		t.Errorf("PostgREST key set = %s", pr)
	}
	tn, _ := rr.VerifierJWKS(secret, TargetTenant)
	kids, _ = jwksKids(t, tn)
	if fmt.Sprint(kids) != fmt.Sprint([]string{std}) || strings.Contains(string(tn), "oct") {
		t.Errorf("tenant key set = %s", tn)
	}
	// After the revocation the PostgREST set has no oct key either.
	r := rotated(t, s)
	rv, err := r.Transition(legacy, SigningRevoked, TransitionOpts{Now: t0, LegacyDisabled: true})
	if err != nil {
		t.Fatal(err)
	}
	pr, _ = rv.Set.VerifierJWKS(secret, TargetPostgREST)
	if strings.Contains(string(pr), "oct") || strings.Contains(string(pr), base64.RawURLEncoding.EncodeToString([]byte(secret))) {
		t.Errorf("revoked legacy secret in the PostgREST key set: %s", pr)
	}
	if v, _ := (*SigningSet)(nil).VerifierJWKS(secret, TargetPostgREST); v != nil {
		t.Error("legacy mode has a verifier key set")
	}

	// No JWKS, whatever the state, holds a private member.
	rsKey := someRSA(t)
	rimp, err := ImportSigningKey(testRef, AlgRS256, rsKey.PrivateJWK, r, t0)
	if err != nil {
		t.Fatal(err)
	}
	st, err := r.Create(rimp, SigningStandby, TransitionOpts{Now: t0})
	if err != nil {
		t.Fatal(err)
	}
	for name, set := range map[string]*SigningSet{"legacy+standby": s, "rotated": r, "revoked": rv.Set, "rs256 standby": st.Set} {
		docs := [][]byte{set.PublicJWKS()}
		for _, tg := range []VerifierTarget{TargetPostgREST, TargetTenant} {
			d, _ := set.VerifierJWKS(secret, tg)
			docs = append(docs, d)
		}
		for i, d := range docs {
			if d == nil {
				continue // no key set: the plain secret
			}
			var doc map[string]any
			_ = json.Unmarshal(d, &doc)
			for _, k := range doc["keys"].([]any) {
				m := k.(map[string]any)
				for _, p := range privateMembers {
					if _, has := m[p]; has && !(m["kty"] == "oct" && p == "k" && i > 0) {
						t.Errorf("%s: JWKS %d holds the private member %q: %s", name, i, p, d)
					}
				}
			}
		}
		if strings.Contains(string(docs[0]), "oct") {
			t.Errorf("%s: the public JWKS holds an oct key", name)
		}
	}
}

func claimsFor() jwt.MapClaims {
	return jwt.MapClaims{"sub": "u1", "role": "authenticated", "exp": time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).Unix()}
}

func TestSignVerifyRoundTrip(t *testing.T) {
	const secret = "legacy-secret-legacy-secret-legacy-secret"
	for _, alg := range []string{AlgES256, AlgRS256} {
		s := rotated(t, migrated(t, alg))
		tok, err := s.Sign(claimsFor(), secret)
		if err != nil {
			t.Fatalf("%s: %v", alg, err)
		}
		hdr := decodeHeader(t, tok)
		if hdr["alg"] != alg || hdr["kid"] != s.InUse().ID {
			t.Errorf("%s: header = %v", alg, hdr)
		}
		c, used, err := s.Verify(tok, secret)
		if err != nil || c["sub"] != "u1" || used == nil || used.ID != s.InUse().ID {
			t.Errorf("%s: verify = %v %v %v", alg, c, used, err)
		}
		// Signed by the legacy secret before the rotation, with and without a kid, still verifies.
		legacyTok := hs256(t, secret, "", claimsFor())
		if _, _, err := s.Verify(legacyTok, secret); err != nil {
			t.Errorf("%s: a kid-less legacy token after the rotation: %v", alg, err)
		}
		if _, _, err := s.Verify(hs256(t, secret, s.Legacy().ID, claimsFor()), secret); err != nil {
			t.Errorf("%s: a legacy token with the legacy kid: %v", alg, err)
		}
		// A token with a changed payload does not verify.
		parts := strings.Split(tok, ".")
		forged := parts[0] + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"admin","role":"service_role"}`)) + "." + parts[2]
		if _, _, err := s.Verify(forged, secret); err == nil {
			t.Errorf("%s: a forged payload verified", alg)
		}
	}
	// Legacy mode: HS256 with the secret, no kid, as before.
	var none *SigningSet
	tok, err := none.Sign(claimsFor(), secret)
	if err != nil {
		t.Fatal(err)
	}
	if h := decodeHeader(t, tok); h["kid"] != nil || h["alg"] != "HS256" {
		t.Errorf("legacy header = %v", h)
	}
	if _, err := ParseHS256(tok, secret); err != nil {
		t.Errorf("a legacy-mode token does not parse as it always did: %v", err)
	}
	if _, _, err := none.Verify(tok, secret); err != nil {
		t.Errorf("legacy verify: %v", err)
	}
	// With legacy in use the signer is the legacy key and the header says so.
	s := migrated(t, AlgES256)
	tok, _ = s.Sign(claimsFor(), secret)
	if h := decodeHeader(t, tok); h["alg"] != "HS256" || h["kid"] != s.Legacy().ID {
		t.Errorf("legacy in use header = %v", h)
	}
	if _, err := ParseHS256(tok, secret); err != nil {
		t.Errorf("HS256 signed by the legacy key in use does not parse as legacy: %v", err)
	}
}

func hs256(t *testing.T, secret, kid string, c jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, c)
	if kid != "" {
		tok.Header["kid"] = kid
	}
	s, err := tok.SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func decodeHeader(t *testing.T, tok string) map[string]any {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(strings.Split(tok, ".")[0])
	if err != nil {
		t.Fatal(err)
	}
	var h map[string]any
	_ = json.Unmarshal(b, &h)
	return h
}

func TestVerifyRefusesAlgorithmConfusion(t *testing.T) {
	const secret = "legacy-secret-legacy-secret-legacy-secret"
	s := rotated(t, migrated(t, AlgES256))
	ecKid := s.InUse().ID
	pub := string(s.InUse().PublicJWK)

	// HS256 with the EC public JWK, or its x coordinate, as the secret and the EC kid.
	x, _ := member(t, s.InUse().PublicJWK, "x")
	for name, key := range map[string]string{"public JWK bytes": pub, "x coordinate": x.(string)} {
		if _, _, err := s.Verify(hs256(t, key, ecKid, claimsFor()), secret); err == nil {
			t.Errorf("HS256 signed with the %s verified", name)
		}
		if _, _, err := s.Verify(hs256(t, key, "", claimsFor()), secret); err == nil {
			t.Errorf("a kid-less HS256 token signed with the %s verified", name)
		}
	}
	// The header says ES256 and the kid names the HS256 legacy record (or the reverse).
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, claimsFor())
	tok.Header["kid"] = s.Legacy().ID
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	bad, _ := tok.SignedString(k)
	if _, _, err := s.Verify(bad, secret); err == nil {
		t.Error("an ES256 token with the legacy kid verified")
	}
	// alg none, with and without a signature.
	for _, tk := range []string{
		b64j(`{"alg":"none","typ":"JWT"}`) + "." + b64j(`{"sub":"x"}`) + ".",
		b64j(`{"alg":"none","kid":"`+ecKid+`"}`) + "." + b64j(`{"sub":"x"}`) + ".AAAA",
	} {
		if _, _, err := s.Verify(tk, secret); err == nil {
			t.Errorf("alg none verified: %s", tk)
		}
	}
	// An ES256 token signed by a key that is not in the set, with a known kid.
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tk2 := jwt.NewWithClaims(jwt.SigningMethodES256, claimsFor())
	tk2.Header["kid"] = ecKid
	forged, _ := tk2.SignedString(other)
	if _, _, err := s.Verify(forged, secret); err == nil {
		t.Error("a token signed by another key verified under a known kid")
	}
	// An asymmetric token with no kid cannot verify (Realtime has the same rule).
	tk3 := jwt.NewWithClaims(jwt.SigningMethodES256, claimsFor())
	noKid, _ := tk3.SignedString(other)
	if _, _, err := s.Verify(noKid, secret); err == nil {
		t.Error("an ES256 token without a kid verified")
	}
	// PS256 and HS512 are not accepted.
	if _, _, err := s.Verify(hs512(t, secret, claimsFor()), secret); err == nil {
		t.Error("an HS512 token verified")
	}
	// HS256 with an unknown kid is refused (the legacy fallback is for kid-less tokens).
	if _, _, err := s.Verify(hs256(t, secret, NewUUID(), claimsFor()), secret); err == nil {
		t.Error("an HS256 token with an unknown kid verified")
	}
	// Expired tokens are refused.
	if _, _, err := s.Verify(hs256(t, secret, "", jwt.MapClaims{"exp": t0.Add(-time.Hour).Unix()}), secret); err == nil {
		t.Error("an expired token verified")
	}
}

func hs512(t *testing.T, secret string, c jwt.MapClaims) string {
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS512, c).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func b64j(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

func TestVerifyFollowsTrust(t *testing.T) {
	const secret = "legacy-secret-legacy-secret-legacy-secret"
	s := migrated(t, AlgES256)
	std := s.Standby()
	// A token of a standby key that never signed does not verify (nothing can hold one), and does after the
	// rotation.
	stdRec, _ := s.Record(std.ID)
	tok := signWith(t, stdRec, claimsFor())
	if _, _, err := s.Verify(tok, secret); err == nil {
		t.Error("a never-used standby key's token verified")
	}
	r := rotated(t, s)
	if _, _, err := r.Verify(tok, secret); err != nil {
		t.Errorf("the rotated key's token: %v", err)
	}
	legacyTok := hs256(t, secret, "", claimsFor())
	rv, err := r.Transition(r.Legacy().ID, SigningRevoked, TransitionOpts{Now: t0, LegacyDisabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := rv.Set.Verify(legacyTok, secret); err == nil {
		t.Error("a legacy token verified after the legacy secret was revoked")
	}
	if _, _, err := rv.Set.Verify(hs256(t, secret, r.Legacy().ID, claimsFor()), secret); err == nil {
		t.Error("a legacy token with the legacy kid verified after the revocation")
	}
	// Revoke the old asymmetric key: move the in-use key out through a new key.
	nx, _ := GenerateSigningKey(testRef, AlgES256, t0)
	c, err := r.Create(nx, SigningStandby, TransitionOpts{Now: t0})
	if err != nil {
		t.Fatal(err)
	}
	rot, _ := c.Set.Transition(nx.ID, SigningInUse, TransitionOpts{Now: t0})
	old := r.InUse()
	oldRec, _ := r.Record(old.ID)
	oldTok := signWith(t, oldRec, claimsFor())
	if _, _, err := rot.Set.Verify(oldTok, secret); err != nil {
		t.Errorf("the previously used key's token: %v", err)
	}
	// Back to standby it stays trusted: it signed, and its tokens are still in circulation.
	toStd, err := rot.Set.Transition(old.ID, SigningStandby, TransitionOpts{Now: t0})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := toStd.Set.Verify(oldTok, secret); err != nil {
		t.Errorf("a key moved back to standby after it signed: %v", err)
	}
	pu, err := toStd.Set.Transition(old.ID, SigningPreviouslyUsed, TransitionOpts{Now: t0})
	if err != nil {
		t.Fatal(err)
	}
	revoked, err := pu.Set.Transition(old.ID, SigningRevoked, TransitionOpts{Now: t0})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := revoked.Set.Verify(oldTok, secret); err == nil {
		t.Error("a revoked key's token verified")
	}
	pjwks, _ := revoked.Set.VerifierJWKS(secret, TargetPostgREST)
	if strings.Contains(string(pjwks), old.ID) {
		t.Error("a revoked key is in the verifier key set")
	}
}

func TestFingerprint(t *testing.T) {
	k := &ProjectKeys{JWTSecret: "legacy-secret-legacy-secret-legacy-secret"}
	// Legacy mode keeps the digest earlier releases sent, so a mixed fleet agrees.
	if got := k.Fingerprint(); got != k.JWTDigest() {
		t.Error("JWTDigest is not Fingerprint")
	}
	legacy := k.Fingerprint()
	if len(legacy) != 16 {
		t.Errorf("fingerprint = %q", legacy)
	}
	s := migrated(t, AlgES256)
	k.Signing = s
	f1 := k.Fingerprint()
	if f1 == legacy {
		t.Error("migrating did not change the fingerprint")
	}
	if f1 != k.Fingerprint() {
		t.Error("the fingerprint is not stable")
	}
	// Every change of status changes it.
	seen := map[string]bool{f1: true}
	cur := s
	for _, step := range []struct {
		id string
		to SigningStatus
	}{{s.Standby().ID, SigningInUse}} {
		p, err := cur.Transition(step.id, step.to, TransitionOpts{Now: t0})
		if err != nil {
			t.Fatal(err)
		}
		cur = p.Set
		k.Signing = cur
		f := k.Fingerprint()
		if seen[f] {
			t.Errorf("the change to %s kept the fingerprint", step.to)
		}
		seen[f] = true
	}
	// A new inert secret changes it; a reload of the stored rows does not.
	k.InertSecret = NewInertSecret()
	if k.Fingerprint() == f1 {
		t.Error("the inert secret is not in the fingerprint")
	}
}

func TestStorageRoundTripThroughKeysFromMap(t *testing.T) {
	k, err := NewProjectKeys(testRef, t0)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.UseNewSigningKey(testRef, AlgES256, t0); err != nil {
		t.Fatal(err)
	}
	if k.Signing.InUse().Legacy || k.Signing.Legacy().Status != SigningPreviouslyUsed || !k.Signing.AsymmetricInUse() {
		t.Fatalf("a new project: in use %v, legacy %v", k.Signing.InUse(), k.Signing.Legacy())
	}
	// Store what the engine stores, then load it as KeysFromMap does.
	m := k.Map()
	m[NameInertSecret] = k.InertSecret
	sec, err := k.SigningSecrets()
	if err != nil {
		t.Fatal(err)
	}
	for n, b := range sec {
		m[n] = string(b)
	}
	got := KeysFromMap(m)
	if got.SigningErr != nil || got.Signing == nil {
		t.Fatalf("load: %v", got.SigningErr)
	}
	if got.Fingerprint() != k.Fingerprint() {
		t.Error("the fingerprint changed through storage")
	}
	if got.Signing.InUse().ID != k.Signing.InUse().ID || string(got.Signing.PublicJWKS()) != string(k.Signing.PublicJWKS()) {
		t.Error("the keys changed through storage")
	}
	tok, err := k.SignJWT(claimsFor())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := got.VerifyJWT(tok); err != nil {
		t.Errorf("a token of the stored key does not verify after a reload: %v", err)
	}
	if err := got.CheckSigningRef(testRef); err != nil {
		t.Error(err)
	}
	if err := got.CheckSigningRef("zzzzzzzzzzzzzzzzzzzz"); err == nil {
		t.Error("a key sealed for another project was accepted")
	}
	// A row stored under another key's name is refused, and does not drop the key.
	bad := map[string]string{}
	for n, v := range m {
		bad[n] = v
	}
	other := mustGen(t, AlgES256)
	ob, _ := MarshalSigningKey(other)
	bad[SigningSecretName(NewUUID())] = string(ob)
	if g := KeysFromMap(bad); g.SigningErr == nil {
		t.Error("a signing key stored under another name loaded")
	}
	bad = map[string]string{SigningSecretName("x"): "not json"}
	if g := KeysFromMap(bad); g.SigningErr == nil {
		t.Error("an unreadable signing key row loaded")
	}
	// A legacy-mode map loads as the legacy mode.
	if g := KeysFromMap(k.Map()); g.Signing != nil || g.SigningErr != nil || g.EffectiveSecret() != k.JWTSecret {
		t.Error("legacy mode did not load as legacy mode")
	}
}

func TestEffectiveSecretFailsClosed(t *testing.T) {
	k, _ := NewProjectKeys(testRef, t0)
	s := migrated(t, AlgES256)
	k.Signing = rotated(t, s)
	if k.EffectiveSecret() != k.JWTSecret {
		t.Error("the legacy secret is trusted: services get it")
	}
	rv, err := k.Signing.Transition(k.Signing.Legacy().ID, SigningRevoked, TransitionOpts{Now: t0, LegacyDisabled: true})
	if err != nil {
		t.Fatal(err)
	}
	k.Signing = rv.Set
	if k.EffectiveSecret() != "" {
		t.Error("a revoked legacy secret with no inert secret stored must give no secret, not the revoked one")
	}
	k.InertSecret = NewInertSecret()
	if got := k.EffectiveSecret(); got == k.JWTSecret || len(got) != 40 {
		t.Errorf("effective secret = %q", got)
	}
}

func TestNewSigningSetRejectsBrokenSets(t *testing.T) {
	a, b := mustGen(t, AlgES256), mustGen(t, AlgES256)
	l := SigningKeyRecord{ID: NewUUID(), Algorithm: AlgHS256, Legacy: true, Status: SigningPreviouslyUsed, CreatedAt: t0}
	a.Status, b.Status = SigningInUse, SigningInUse
	if _, err := NewSigningSet([]SigningKeyRecord{l, a, b}, SigningMeta{}); err == nil {
		t.Error("two keys in use")
	}
	a.Status, b.Status = SigningStandby, SigningStandby
	l.Status = SigningInUse
	if _, err := NewSigningSet([]SigningKeyRecord{l, a, b}, SigningMeta{}); err == nil {
		t.Error("two keys on standby")
	}
	a.Status = SigningInUse
	if _, err := NewSigningSet([]SigningKeyRecord{a}, SigningMeta{}); err == nil {
		t.Error("no legacy record")
	}
	l.Status = SigningPreviouslyUsed
	a.Status = SigningStandby
	if _, err := NewSigningSet([]SigningKeyRecord{l, a}, SigningMeta{}); err == nil {
		t.Error("no key in use")
	}
	a.Status = SigningInUse
	l.PrivateJWK = []byte(`{"k":"x"}`)
	if _, err := NewSigningSet([]SigningKeyRecord{l, a}, SigningMeta{}); err == nil {
		t.Error("a legacy record that holds key material")
	}
	if s, err := NewSigningSet(nil, SigningMeta{}); s != nil || err != nil {
		t.Error("no records is the legacy mode")
	}
}

func TestProjectKeysJSONCarriesTheSigningKeys(t *testing.T) {
	k, _ := NewProjectKeys(testRef, t0)
	// Legacy mode: the form earlier releases sent, nothing added.
	b, err := json.Marshal(k)
	if err != nil || strings.Contains(string(b), "signing_rows") || strings.Contains(string(b), "inert_secret") {
		t.Fatalf("legacy keys JSON: %s %v", b, err)
	}
	var back ProjectKeys
	if err := json.Unmarshal(b, &back); err != nil || back.Signing != nil || back.JWTSecret != k.JWTSecret || back.Fingerprint() != k.Fingerprint() {
		t.Fatalf("legacy round trip: %v", err)
	}
	// Signing-keys mode: the key set crosses the wire so that another node renders the same units.
	if err := k.UseNewSigningKey(testRef, AlgES256, t0); err != nil {
		t.Fatal(err)
	}
	k.InertSecret = NewInertSecret()
	b, err = json.Marshal(k)
	if err != nil {
		t.Fatal(err)
	}
	var got ProjectKeys
	if err := json.Unmarshal(b, &got); err != nil || got.SigningErr != nil {
		t.Fatalf("round trip: %v %v", err, got.SigningErr)
	}
	if got.Fingerprint() != k.Fingerprint() || got.InertSecret != k.InertSecret || got.Signing.InUse().ID != k.Signing.InUse().ID {
		t.Error("the signing keys changed on the wire")
	}
	tok, _ := k.SignJWT(claimsFor())
	if _, err := got.VerifyJWT(tok); err != nil {
		t.Errorf("a token of the key does not verify on the other side: %v", err)
	}
	g1, _ := got.Signing.GoTrueKeysJSON(got.JWTSecret)
	g2, _ := k.Signing.GoTrueKeysJSON(k.JWTSecret)
	if g1 != g2 {
		t.Error("the other side would render another GOTRUE_JWT_KEYS")
	}
}

// LeftLegacy is what a rollback to a release without signing keys has to refuse.
func TestSigningSetLeftLegacy(t *testing.T) {
	now := time.Now()
	k, err := NewProjectKeys("aaaaaaaaaaaaaaaaaaaa", now)
	if err != nil {
		t.Fatal(err)
	}
	if k.Signing.LeftLegacy() {
		t.Fatal("legacy mode left legacy")
	}
	if err := k.UseNewSigningKey("aaaaaaaaaaaaaaaaaaaa", AlgES256, now); err != nil {
		t.Fatal(err)
	}
	if !k.Signing.LeftLegacy() {
		t.Fatal("an asymmetric key in use did not leave legacy")
	}
	k2, _ := NewProjectKeys("bbbbbbbbbbbbbbbbbbbb", now)
	k2.Signing = nil
	if k2.Signing.LeftLegacy() {
		t.Fatal("nil set left legacy")
	}
}
