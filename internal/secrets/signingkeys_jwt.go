package secrets

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// VerifierTarget says which service a verifier key set is for. The two differ in the legacy secret:
// PostgREST has no secret to fall back to once its secret is a key set, so the set carries the
// legacy secret as an oct key; Realtime and Storage keep the secret as a tenant field and fall back
// to it for an HS256 token, so their key set must not copy it (their tenant databases hold the
// key set unencrypted).
type VerifierTarget int

const (
	TargetPostgREST VerifierTarget = iota
	TargetTenant
)

// verifySet returns the keys whose tokens verify, in stored order.
func (s *SigningSet) verifySet() []*parsedKey {
	var out []*parsedKey
	if s == nil {
		return nil
	}
	for _, r := range s.recs {
		if r.verifies() {
			out = append(out, s.byID[r.ID])
		}
	}
	return out
}

// advertisedSet returns the keys the public JWKS lists.
func (s *SigningSet) advertisedSet() []*parsedKey {
	var out []*parsedKey
	if s == nil {
		return nil
	}
	for _, r := range s.recs {
		if r.Status.Trusted() {
			out = append(out, s.byID[r.ID])
		}
	}
	return out
}

func rawOf(m json.RawMessage) any { return m }

// VerifierJWKS is the key set that PostgREST (a file), Realtime (jwt_jwks) and Storage (jwks) verify
// with: the public JWK of every key whose tokens verify, an oct key for every HS256 key, and, for
// PostgREST, the legacy secret while it is trusted. It returns nil when the services need no key set
// (NeedsKeySet is false: legacy mode, or a migrated project whose key in use is still the legacy
// secret), where they get the plain secret as they always did. It holds no private key.
func (s *SigningSet) VerifierJWKS(legacySecret string, t VerifierTarget) ([]byte, error) {
	if !s.NeedsKeySet() {
		return nil, nil
	}
	keys := []any{}
	for _, pk := range s.verifySet() {
		switch {
		case pk.rec.Legacy:
			if t == TargetPostgREST {
				keys = append(keys, octJWK(pk.rec.ID, []byte(legacySecret), opsVerify))
			}
		case pk.rec.Algorithm == AlgHS256:
			keys = append(keys, octJWK(pk.rec.ID, pk.hmac, opsVerify))
		default:
			keys = append(keys, rawOf(pk.rec.PublicJWK))
		}
	}
	return json.Marshal(map[string]any{"keys": keys})
}

// PublicJWKS is what /auth/v1/.well-known/jwks.json serves and what an Edge Function gets as
// SUPABASE_JWKS: the public JWK of every advertised asymmetric key (a standby key included); no oct
// key, in any mode.
func (s *SigningSet) PublicJWKS() []byte {
	keys := []any{}
	for _, pk := range s.advertisedSet() {
		if pk.rec.Algorithm != AlgHS256 {
			keys = append(keys, rawOf(pk.rec.PublicJWK))
		}
	}
	b, _ := json.Marshal(map[string]any{"keys": keys})
	return b
}

// GoTrueKeysJSON is GOTRUE_JWT_KEYS: a JSON array in which the key in use is the one entry with the
// sign operation (GoTrue refuses none or two), as a private JWK; every other trusted key follows as
// a verify-only entry, public for an asymmetric key and oct for an HS256 key, the legacy one while it
// is trusted. Revoked keys are absent. Every oct entry carries alg HS256: GoTrue derives the
// algorithms it accepts from the entries, and an entry without alg would turn HS256 off.
func (s *SigningSet) GoTrueKeysJSON(legacySecret string) (string, error) {
	if !s.Migrated() {
		return "", errors.New("secrets: the project has no signing keys")
	}
	var entries []any
	signers := 0
	for _, pk := range s.verifySet() {
		inUse := pk.rec.Status == SigningInUse
		ops := opsVerify
		if inUse {
			ops, signers = opsSignVerify, signers+1
		}
		var e any
		switch {
		case pk.rec.Legacy:
			e = octJWK(pk.rec.ID, []byte(legacySecret), ops)
		case pk.rec.Algorithm == AlgHS256:
			e = octJWK(pk.rec.ID, pk.hmac, ops)
		case inUse:
			e = rawOf(pk.rec.PrivateJWK)
		default:
			e = rawOf(pk.rec.PublicJWK)
		}
		if inUse {
			entries = append([]any{e}, entries...)
		} else {
			entries = append(entries, e)
		}
	}
	if signers != 1 {
		return "", fmt.Errorf("secrets: %d signing keys are in use; GoTrue needs exactly one", signers)
	}
	b, err := json.Marshal(entries)
	return string(b), err
}

// GoTrueValidMethods is GOTRUE_JWT_VALID_METHODS: the algorithms of the entries of GoTrueKeysJSON,
// in a stable order. It is the default GoTrue derives; it is set so that nothing depends on that.
func (s *SigningSet) GoTrueValidMethods() string {
	has := map[string]bool{}
	for _, pk := range s.verifySet() {
		has[pk.rec.Algorithm] = true
	}
	out := ""
	for _, a := range []string{AlgES256, AlgRS256, AlgHS256} {
		if has[a] {
			if out != "" {
				out += ","
			}
			out += a
		}
	}
	return out
}

// Sign signs claims with the key in use: the header carries alg and kid. In legacy mode (a nil set)
// it signs HS256 with legacySecret and no kid, as every token of a legacy project is signed.
func (s *SigningSet) Sign(claims jwt.Claims, legacySecret string) (string, error) {
	if !s.Migrated() {
		return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(legacySecret))
	}
	pk := s.byID[s.inUse]
	var tok *jwt.Token
	var key any
	switch {
	case pk.rec.Legacy:
		tok, key = jwt.NewWithClaims(jwt.SigningMethodHS256, claims), []byte(legacySecret)
	case pk.rec.Algorithm == AlgHS256:
		tok, key = jwt.NewWithClaims(jwt.SigningMethodHS256, claims), pk.hmac
	case pk.rec.Algorithm == AlgES256 && pk.signer != nil:
		tok, key = jwt.NewWithClaims(jwt.SigningMethodES256, claims), pk.signer
	case pk.rec.Algorithm == AlgRS256 && pk.signer != nil:
		tok, key = jwt.NewWithClaims(jwt.SigningMethodRS256, claims), pk.signer
	default:
		return "", fmt.Errorf("secrets: the key in use (%s) cannot sign", pk.rec.ID)
	}
	tok.Header["kid"] = pk.rec.ID
	return tok.SignedString(key)
}

// SignWith signs claims with the key id, which must be trusted and able to sign (an imported HS256 key
// included; the legacy record signs with the secret only in Sign). The engine's
// probes use it to ask a service about a key that is not the one in use.
func (s *SigningSet) SignWith(id string, claims jwt.Claims, legacySecret string) (string, error) {
	pk, ok := s.byID[id]
	if s.Migrated() && ok && pk.rec.Algorithm == AlgHS256 && !pk.rec.Legacy && pk.hmac != nil {
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		tok.Header["kid"] = id
		return tok.SignedString(pk.hmac)
	}
	if !s.Migrated() || !ok || pk.signer == nil {
		return "", fmt.Errorf("secrets: key %s cannot sign", id)
	}
	method := jwt.SigningMethod(jwt.SigningMethodES256)
	if pk.rec.Algorithm == AlgRS256 {
		method = jwt.SigningMethodRS256
	}
	tok := jwt.NewWithClaims(method, claims)
	tok.Header["kid"] = id
	return tok.SignedString(pk.signer)
}

// Verify checks token against the trusted keys and returns its claims and the key that verified it.
// The algorithm of the header is never taken on trust: ES256 and RS256 need the kid of a trusted key
// of that algorithm; HS256 needs the legacy secret (no kid, or the legacy record's kid) or the kid of
// a trusted HS256 key, and never takes the bytes of an asymmetric key as a secret; "none" and
// every other algorithm are refused. In legacy mode (a nil set) it is HS256 with legacySecret and the
// kid is ignored. opts are jwt parser options (the expiry is checked when the token has one).
func (s *SigningSet) Verify(token, legacySecret string, opts ...jwt.ParserOption) (jwt.MapClaims, *SigningKeyRecord, error) {
	claims := jwt.MapClaims{}
	var used *SigningKeyRecord
	opts = append(opts[:len(opts):len(opts)], jwt.WithValidMethods([]string{AlgES256, AlgRS256, AlgHS256}))
	_, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		alg := t.Method.Alg()
		kid, _ := t.Header["kid"].(string)
		if !s.Migrated() {
			if alg != AlgHS256 {
				return nil, errors.New("this project's tokens are signed with HS256")
			}
			return []byte(legacySecret), nil
		}
		if alg == AlgHS256 {
			switch pk := s.byID[kid]; {
			case kid == "":
				if !s.LegacyTrusted() {
					return nil, errors.New("tokens signed with the legacy JWT secret are no longer accepted")
				}
				used = s.Legacy()
				return []byte(legacySecret), nil
			case pk == nil || !pk.rec.verifies():
				return nil, errors.New("the token's kid is not a trusted key")
			case pk.rec.Legacy:
				r := pk.rec
				used = &r
				return []byte(legacySecret), nil
			case pk.rec.Algorithm == AlgHS256:
				r := pk.rec
				used = &r
				return pk.hmac, nil
			}
			return nil, errors.New("the token's kid is not an HS256 key")
		}
		pk := s.byID[kid]
		if kid == "" || pk == nil || !pk.rec.verifies() || pk.rec.Algorithm != alg || pk.pub == nil {
			return nil, errors.New("the token's kid is not a trusted key of its algorithm")
		}
		r := pk.rec
		used = &r
		return pk.pub, nil
	}, opts...)
	if err != nil {
		return nil, nil, err
	}
	return claims, used, nil
}

// TenantJWKS is the key set the Realtime and Storage tenants of the project are given, nil when they
// need none (see VerifierJWKS).
func (k *ProjectKeys) TenantJWKS() json.RawMessage {
	b, err := k.Signing.VerifierJWKS(k.JWTSecret, TargetTenant)
	if err != nil || len(b) == 0 {
		return nil
	}
	return b
}

// SignJWT signs claims with the project's key in use (HS256 with the JWT secret in legacy mode).
func (k *ProjectKeys) SignJWT(claims jwt.Claims) (string, error) {
	return k.Signing.Sign(claims, k.JWTSecret)
}

// VerifyJWT verifies a token against the project's trusted keys; see SigningSet.Verify.
func (k *ProjectKeys) VerifyJWT(token string, opts ...jwt.ParserOption) (jwt.MapClaims, error) {
	c, _, err := k.Signing.Verify(token, k.JWTSecret, opts...)
	return c, err
}

// Fingerprint is a short digest of what the services are told about the project's JWT keys: the
// JWT secret, and in signing-keys mode the inert secret and every record's id, algorithm and state
// with the version of the set. The leader sends it to a node that is to render the keys into a unit
// (a replica's PostgREST), so that the node can tell whether its copy of the registry already holds
// the keys the leader means without the keys crossing the mesh again. In legacy mode it is the
// digest of the JWT secret that earlier releases sent. It is not a key and is not stored.
func (k *ProjectKeys) Fingerprint() string {
	if !k.Signing.Migrated() {
		sum := sha256.Sum256([]byte("supavise/jwt-secret/v1\x00" + k.JWTSecret))
		return hex.EncodeToString(sum[:8])
	}
	h := sha256.New()
	h.Write([]byte("supavise/signing-keys/v1\x00" + k.JWTSecret + "\x00" + k.InertSecret + "\x00"))
	h.Write([]byte(strconv.Itoa(k.Signing.meta.Version)))
	for _, r := range k.Signing.recs {
		h.Write([]byte("\x00" + r.ID + ":" + r.Algorithm + ":" + string(r.Status)))
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// SigningSecrets returns the secrets to store for the project's signing keys, by name: one record per
// key and the bookkeeping, plaintext (the caller seals them). Nothing is returned in legacy mode.
func (k *ProjectKeys) SigningSecrets() (map[string][]byte, error) {
	return k.Signing.secrets()
}

func (s *SigningSet) secrets() (map[string][]byte, error) {
	if !s.Migrated() {
		return nil, nil
	}
	out := map[string][]byte{NameSigningMeta: MarshalSigningMeta(s.meta)}
	for _, r := range s.recs {
		b, err := MarshalSigningKey(r)
		if err != nil {
			return nil, err
		}
		out[SigningSecretName(r.ID)] = b
	}
	return out, nil
}

// PlanSecrets returns the secrets a plan changes, by name, plaintext: the changed records and the
// bookkeeping. The deleted ids are plan.Deleted.
func (p *SigningPlan) PlanSecrets() (map[string][]byte, error) {
	out := map[string][]byte{NameSigningMeta: MarshalSigningMeta(p.Set.meta)}
	for _, r := range p.Changed {
		b, err := MarshalSigningKey(r)
		if err != nil {
			return nil, err
		}
		out[SigningSecretName(r.ID)] = b
	}
	return out, nil
}

// UseNewSigningKey puts a new project in signing-keys mode with a freshly generated key of algorithm
// alg in use and the legacy secret previously used. Use it before the keys are stored.
func (k *ProjectKeys) UseNewSigningKey(ref, alg string, now time.Time) error {
	key, err := GenerateSigningKey(ref, alg, now)
	if err != nil {
		return err
	}
	return k.UseSigningKey(ref, key, now)
}

// UseSigningKey is UseNewSigningKey with a key that is given (a project created with its own private
// key). The key must not be HS256 unless it is imported as such.
func (k *ProjectKeys) UseSigningKey(ref string, key SigningKeyRecord, now time.Time) error {
	set, err := NewSigningSetFor(ref, key, now)
	if err != nil {
		return err
	}
	k.Signing, k.SigningErr = set, nil
	if k.InertSecret == "" {
		k.InertSecret = NewInertSecret()
	}
	return nil
}
