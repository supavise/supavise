package secrets

import (
	"crypto"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"
)

// JWT signing keys, the model behind hosted Supabase's "JWT Keys" page.
//
// A project is in one of two modes. In legacy mode (no sigkey_* secret) it behaves as it always
// did: one HS256 secret, NameJWTSecret, signs every token. In signing-keys mode (the legacy secret
// was migrated, or the project was created with a signing key) each key is a sealed record named
// NamePrefixSigningKey + <id>, the legacy secret is one of them (Legacy), and the keys decide what
// signs and what verifies. A project never goes back to legacy mode: the legacy record can only be
// revoked, as on hosted.
//
// A SigningSet is immutable. Every change (Transition, Create, Delete, MigrateLegacy) returns a plan
// that carries the new set, so the caller that holds the old set still holds a set it can roll back
// to; nothing here edits a set in place.

// Names of the secrets of a project in signing-keys mode.
const (
	// NamePrefixSigningKey starts the name of a signing key record: sigkey_<id>, id being the key's kid.
	NamePrefixSigningKey = "sigkey_"
	// NameSigningMeta holds SigningMeta.
	NameSigningMeta = "sigkeys_meta"
	// NameInertSecret holds the value GoTrue, Realtime, Storage and PostgREST get as the JWT secret once
	// the legacy secret is revoked: 40 random characters nothing signs with, so that a token signed with
	// the revoked secret fails everywhere. It is created when it is first needed.
	NameInertSecret = "jwt_inert_secret"
)

// SigningStatus is the state of a signing key, with the names the Management API uses.
type SigningStatus string

const (
	// SigningInUse is the one key that signs.
	SigningInUse SigningStatus = "in_use"
	// SigningStandby is a key that is advertised and trusted but does not sign yet.
	SigningStandby SigningStatus = "standby"
	// SigningPreviouslyUsed is a key that signed before and still verifies.
	SigningPreviouslyUsed SigningStatus = "previously_used"
	// SigningRevoked is a key nothing trusts.
	SigningRevoked SigningStatus = "revoked"
)

// Valid reports whether s is one of the four states.
func (s SigningStatus) Valid() bool {
	switch s {
	case SigningInUse, SigningStandby, SigningPreviouslyUsed, SigningRevoked:
		return true
	}
	return false
}

// Trusted reports whether a key in this state verifies tokens.
func (s SigningStatus) Trusted() bool {
	return s == SigningInUse || s == SigningStandby || s == SigningPreviouslyUsed
}

// Algorithms of signing keys, as the Management API names them.
const (
	AlgES256 = "ES256"
	AlgRS256 = "RS256"
	AlgEdDSA = "EdDSA"
	AlgHS256 = "HS256"
)

// ErrEdDSANotAvailable is why an EdDSA key is refused. The services take Ed25519 (spike S5), but the
// libraries that verify a project's tokens in applications (@supabase/server) do not, and hosted lists
// the algorithm without offering it.
var ErrEdDSANotAvailable = &SigningError{Kind: SigningInvalid, Msg: "EdDSA signing keys are not available yet."}

// SigningErrorKind says what kind of refusal a SigningError is, so that the Management API can pick
// the status: SigningInvalid is a 400, SigningConflict a 409, SigningNotFound a 404.
type SigningErrorKind int

const (
	SigningInvalid SigningErrorKind = iota + 1
	SigningConflict
	SigningNotFound
)

// SigningError is a refusal of a change to the signing keys. Msg is written for the person who
// sent the request.
type SigningError struct {
	Kind SigningErrorKind
	Msg  string
}

func (e *SigningError) Error() string { return e.Msg }

func invalidf(format string, a ...any) error {
	return &SigningError{Kind: SigningInvalid, Msg: fmt.Sprintf(format, a...)}
}
func conflictf(format string, a ...any) error {
	return &SigningError{Kind: SigningConflict, Msg: fmt.Sprintf(format, a...)}
}

// SigningKeyRecord is one stored signing key. It is sealed as one secret, so it holds private
// material: PrivateJWK for a key made here or imported, none for the legacy record (its material is
// NameJWTSecret) and none for a PublicOnly key. MarshalJSON, String and LogValue show no private
// material, so a record that reaches a log line, an event or an API answer by accident leaks nothing;
// the stored form comes from MarshalSigningKey.
type SigningKeyRecord struct {
	// ID is a uuid and the JWT header kid.
	ID        string
	Algorithm string
	Status    SigningStatus
	// Legacy marks the record that stands for the project's JWT secret (HS256).
	Legacy bool
	// PrivateJWK is the full JWK with d (or k for HS256).
	PrivateJWK json.RawMessage
	// PublicJWK is the public half, derived when the record is made; absent for HS256.
	PublicJWK json.RawMessage
	// PublicOnly is a key that verifies and cannot sign: the public key of a project that was moved
	// here from hosted Supabase, whose private half is not extractable there.
	PublicOnly bool
	// Signed is true once the key has been in use (or stands for tokens that exist already: the legacy
	// secret, a trusted public key). A standby key that never signed is advertised in the public JWKS
	// but is not trusted by any service: nothing can hold a token it signed, so the services learn it
	// when it is rotated in. A key that was in use and went back to standby stays trusted.
	Signed bool
	// Ref is the project the record belongs to. A sealed record carries it so that a row moved to another
	// project's secrets is noticed when the keys are loaded (the sealing has no associated data).
	Ref       string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// storedSigningKey is the sealed form of a SigningKeyRecord.
type storedSigningKey struct {
	ID         string          `json:"id"`
	Algorithm  string          `json:"algorithm"`
	Status     SigningStatus   `json:"status"`
	Legacy     bool            `json:"legacy,omitempty"`
	PrivateJWK json.RawMessage `json:"private_jwk,omitempty"`
	PublicJWK  json.RawMessage `json:"public_jwk,omitempty"`
	PublicOnly bool            `json:"public_only,omitempty"`
	Signed     bool            `json:"signed,omitempty"`
	Ref        string          `json:"ref,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	UpdatedAt  time.Time       `json:"updated_at"`
}

// MarshalSigningKey is the plaintext stored (then sealed) for r. It includes the private JWK.
func MarshalSigningKey(r SigningKeyRecord) ([]byte, error) {
	return json.Marshal(storedSigningKey(r))
}

// UnmarshalSigningKey is the inverse of MarshalSigningKey.
func UnmarshalSigningKey(b []byte) (SigningKeyRecord, error) {
	var s storedSigningKey
	if err := json.Unmarshal(b, &s); err != nil {
		return SigningKeyRecord{}, err
	}
	return SigningKeyRecord(s), nil
}

// MarshalJSON shows the record without private material.
func (r SigningKeyRecord) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ID         string          `json:"id"`
		Algorithm  string          `json:"algorithm"`
		Status     SigningStatus   `json:"status"`
		Legacy     bool            `json:"legacy,omitempty"`
		PublicJWK  json.RawMessage `json:"public_jwk"`
		PublicOnly bool            `json:"public_only,omitempty"`
		CreatedAt  time.Time       `json:"created_at"`
		UpdatedAt  time.Time       `json:"updated_at"`
	}{r.ID, r.Algorithm, r.Status, r.Legacy, nullIfEmpty(r.PublicJWK), r.PublicOnly, r.CreatedAt, r.UpdatedAt})
}

func nullIfEmpty(b json.RawMessage) json.RawMessage {
	if len(b) == 0 {
		return json.RawMessage("null")
	}
	return b
}

// String is the record's id, algorithm and state.
func (r SigningKeyRecord) String() string {
	return fmt.Sprintf("signing key %s (%s, %s)", r.ID, r.Algorithm, r.Status)
}

// GoString keeps %#v from printing the private JWK.
func (r SigningKeyRecord) GoString() string { return r.String() }

// LogValue implements slog.LogValuer.
func (r SigningKeyRecord) LogValue() slog.Value {
	return slog.GroupValue(slog.String("id", r.ID), slog.String("algorithm", r.Algorithm), slog.String("status", string(r.Status)))
}

// SigningMeta is the stored bookkeeping of a project's signing keys.
type SigningMeta struct {
	// LastChangeAt is when a key last changed state (the cooldown clock). A migration does not start it.
	LastChangeAt time.Time `json:"last_change_at"`
	// Version grows with every change; it is part of the fingerprint.
	Version int `json:"version"`
}

// SigningSet is the signing keys of one project. The zero value and nil are the legacy mode: no
// record, HS256 with the project's secret. A set is immutable.
type SigningSet struct {
	recs   []SigningKeyRecord // ordered by creation time, then id
	byID   map[string]*parsedKey
	meta   SigningMeta
	inUse  string
	legacy string
}

// parsedKey is a record with its key material parsed once, for Sign and Verify.
type parsedKey struct {
	rec    SigningKeyRecord
	signer crypto.Signer // asymmetric private key, nil for HS256 and PublicOnly
	pub    crypto.PublicKey
	hmac   []byte // k of an imported HS256 key; the legacy record's secret is supplied by the caller
}

// NewSigningSet builds a set from stored records and checks its invariants: record ids are unique and
// match the key id inside, at most one key is in use and at most one is on standby, there is at most
// one legacy record and a set that has records has the legacy one, and every record's key material
// parses. A set without records is the legacy mode: nil.
func NewSigningSet(recs []SigningKeyRecord, meta SigningMeta) (*SigningSet, error) {
	if len(recs) == 0 {
		return nil, nil
	}
	s := &SigningSet{meta: meta, byID: make(map[string]*parsedKey, len(recs))}
	for _, r := range recs {
		if r.ID == "" {
			return nil, errors.New("secrets: a signing key record has no id")
		}
		if _, dup := s.byID[r.ID]; dup {
			return nil, fmt.Errorf("secrets: signing key %s is stored twice", r.ID)
		}
		if !r.Status.Valid() {
			return nil, fmt.Errorf("secrets: signing key %s has the unknown status %q", r.ID, r.Status)
		}
		pk, err := parseRecord(r)
		if err != nil {
			return nil, fmt.Errorf("secrets: signing key %s: %w", r.ID, err)
		}
		s.byID[r.ID] = pk
		s.recs = append(s.recs, r)
		switch {
		case r.Legacy && s.legacy != "":
			return nil, errors.New("secrets: two legacy signing keys")
		case r.Legacy:
			s.legacy = r.ID
		}
		if r.Status == SigningInUse {
			if s.inUse != "" {
				return nil, errors.New("secrets: two signing keys are in use")
			}
			s.inUse = r.ID
		}
	}
	if s.legacy == "" {
		return nil, errors.New("secrets: signing keys without the legacy record")
	}
	if s.inUse == "" {
		return nil, errors.New("secrets: no signing key is in use")
	}
	standby := 0
	for _, r := range s.recs {
		if r.Status == SigningStandby {
			standby++
		}
	}
	if standby > 1 {
		return nil, errors.New("secrets: two signing keys are on standby")
	}
	sort.SliceStable(s.recs, func(i, j int) bool {
		if !s.recs[i].CreatedAt.Equal(s.recs[j].CreatedAt) {
			return s.recs[i].CreatedAt.Before(s.recs[j].CreatedAt)
		}
		return s.recs[i].ID < s.recs[j].ID
	})
	return s, nil
}

// Migrated reports whether the project is in signing-keys mode.
func (s *SigningSet) Migrated() bool { return s != nil && len(s.recs) > 0 }

// Meta returns the stored bookkeeping.
func (s *SigningSet) Meta() SigningMeta {
	if s == nil {
		return SigningMeta{}
	}
	return s.meta
}

// Records returns every record, revoked ones included, in the order they were made. The private JWK
// of a record is shared with the set and must not be edited.
func (s *SigningSet) Records() []SigningKeyRecord {
	if s == nil {
		return nil
	}
	return append([]SigningKeyRecord(nil), s.recs...)
}

// Record returns the record with id.
func (s *SigningSet) Record(id string) (SigningKeyRecord, bool) {
	if s == nil {
		return SigningKeyRecord{}, false
	}
	if pk, ok := s.byID[id]; ok {
		return pk.rec, true
	}
	return SigningKeyRecord{}, false
}

func (s *SigningSet) one(id string) *SigningKeyRecord {
	if s == nil || id == "" {
		return nil
	}
	r := s.byID[id].rec
	return &r
}

// InUse is the key that signs, nil in legacy mode.
func (s *SigningSet) InUse() *SigningKeyRecord {
	if s == nil {
		return nil
	}
	return s.one(s.inUse)
}

// Legacy is the record that stands for the JWT secret, nil in legacy mode.
func (s *SigningSet) Legacy() *SigningKeyRecord {
	if s == nil {
		return nil
	}
	return s.one(s.legacy)
}

// Standby is the key on standby, nil if none.
func (s *SigningSet) Standby() *SigningKeyRecord {
	if s == nil {
		return nil
	}
	for _, r := range s.recs {
		if r.Status == SigningStandby {
			r := r
			return &r
		}
	}
	return nil
}

// verifies reports whether tokens signed by the key verify: it is in use, previously used, or on standby
// after it has signed. A standby key that never signed is advertised but not trusted (see Signed).
func (r SigningKeyRecord) verifies() bool {
	return r.Status.Trusted() && (r.Status != SigningStandby || r.Signed)
}

// Verifies returns the keys that verify tokens.
func (s *SigningSet) Verifies() []SigningKeyRecord {
	if s == nil {
		return nil
	}
	var out []SigningKeyRecord
	for _, r := range s.recs {
		if r.verifies() {
			out = append(out, r)
		}
	}
	return out
}

// Advertised returns the keys the public JWKS lists: every trusted key, a standby that never signed
// included, so that clients have it cached before the rotation.
func (s *SigningSet) Advertised() []SigningKeyRecord {
	if s == nil {
		return nil
	}
	var out []SigningKeyRecord
	for _, r := range s.recs {
		if r.Status.Trusted() {
			out = append(out, r)
		}
	}
	return out
}

// NeedsKeySet reports whether the services must be given a key set instead of the plain JWT secret:
// some key besides the legacy secret verifies tokens. A project whose key in use is the legacy secret
// and that has no other key that ever signed renders exactly as a legacy project does, so migrating
// it (the standby key only exists in the registry) touches no service and a rollback of the binary
// finds the units as it left them.
func (s *SigningSet) NeedsKeySet() bool {
	if !s.Migrated() {
		return false
	}
	for _, r := range s.recs {
		if !r.Legacy && r.verifies() {
			return true
		}
	}
	return false
}

// LegacyTrusted reports whether tokens signed with the project's JWT secret verify: always in legacy
// mode, and in signing-keys mode until the legacy record is revoked.
func (s *SigningSet) LegacyTrusted() bool {
	if !s.Migrated() {
		return true
	}
	return s.byID[s.legacy].rec.Status.Trusted()
}

// LeftLegacy reports whether the project's tokens no longer depend on the legacy JWT secret alone: a key
// other than the legacy secret is in use, or the legacy secret is revoked. A release that does not know
// signing keys cannot run such a project, because it renders the JWT secret alone and would trust the
// revoked secret again.
func (s *SigningSet) LeftLegacy() bool {
	if !s.Migrated() {
		return false
	}
	if u := s.InUse(); u != nil && !u.Legacy {
		return true
	}
	return !s.LegacyTrusted()
}

// AsymmetricInUse reports whether the key that signs is asymmetric. Only then can Auth issue ID
// tokens, and only then does the gateway mint JWTs for the opaque API keys.
func (s *SigningSet) AsymmetricInUse() bool {
	r := s.InUse()
	return r != nil && r.Algorithm != AlgHS256
}

// CooldownUntil returns when the next change is allowed, given the cooldown; the zero time when it
// is allowed now.
func (s *SigningSet) CooldownUntil(now time.Time, cooldown time.Duration) time.Time {
	if cooldown <= 0 || s == nil || s.meta.LastChangeAt.IsZero() {
		return time.Time{}
	}
	if until := s.meta.LastChangeAt.Add(cooldown); now.Before(until) {
		return until
	}
	return time.Time{}
}

// TransitionOpts are the facts a change depends on.
type TransitionOpts struct {
	Now time.Time
	// LegacyDisabled is true when the anon and service_role API keys are switched off, which revoking
	// the legacy secret requires.
	LegacyDisabled bool
	// DeleteDelay is how long a key must have been revoked before it can be deleted.
	DeleteDelay time.Duration
}

// PlanKind names a change, for the event it leaves.
type PlanKind string

const (
	PlanNone          PlanKind = "none"
	PlanCreated       PlanKind = "created"
	PlanRotated       PlanKind = "rotated"
	PlanStatusChanged PlanKind = "status_changed"
	PlanDeleted       PlanKind = "deleted"
	PlanMigrated      PlanKind = "migrated"
)

// SigningPlan is the outcome of a change to a set, computed without touching any service.
type SigningPlan struct {
	Kind PlanKind
	// Set is the set after the change; the receiver of the call is unchanged.
	Set *SigningSet
	// Key is the record the change is about, in its new state (for a deletion, the deleted record).
	Key SigningKeyRecord
	// Changed are the records to store, in their new state; Deleted are ids whose rows are removed.
	Changed []SigningKeyRecord
	Deleted []string
	// From is the previous status of Key ("" for a new key).
	From SigningStatus
	// SignerChanged: the key in use is another one. TrustGrew: a key verifies that did not (a verifier
	// must learn it before the signer may use it). TrustShrank: a key stopped verifying.
	SignerChanged bool
	TrustGrew     bool
	TrustShrank   bool
	// LegacyTrustChanged: tokens signed with the JWT secret verify now (or no longer verify), so the
	// services that get the secret get the real or the inert one.
	LegacyTrustChanged bool
}

// NoChange reports whether the plan changes nothing.
func (p *SigningPlan) NoChange() bool { return p.Kind == PlanNone }

// trustedIDs is the set of ids whose tokens verify.
func (s *SigningSet) trustedIDs() map[string]bool {
	out := map[string]bool{}
	for _, r := range s.Verifies() {
		out[r.ID] = true
	}
	return out
}

// with returns a copy of s in which changed replaces or adds records and deleted are removed, with
// the bookkeeping updated.
func (s *SigningSet) with(changed []SigningKeyRecord, deleted []string, now time.Time, startsCooldown bool) (*SigningSet, error) {
	recs := map[string]SigningKeyRecord{}
	for _, r := range s.Records() {
		recs[r.ID] = r
	}
	for _, id := range deleted {
		delete(recs, id)
	}
	for _, r := range changed {
		recs[r.ID] = r
	}
	list := make([]SigningKeyRecord, 0, len(recs))
	for _, r := range recs {
		list = append(list, r)
	}
	meta := s.Meta()
	meta.Version++
	if startsCooldown {
		meta.LastChangeAt = now
	}
	return NewSigningSet(list, meta)
}

// plan fills the flags of a plan by comparing the sets.
func (s *SigningSet) plan(next *SigningSet, p *SigningPlan) *SigningPlan {
	p.Set = next
	before, after := s.trustedIDs(), next.trustedIDs()
	for id := range after {
		if !before[id] {
			p.TrustGrew = true
		}
	}
	for id := range before {
		if !after[id] {
			p.TrustShrank = true
		}
	}
	oldIn, newIn := "", ""
	if s != nil {
		oldIn = s.inUse
	}
	if next != nil {
		newIn = next.inUse
	}
	p.SignerChanged = oldIn != newIn
	p.LegacyTrustChanged = s.LegacyTrusted() != next.LegacyTrusted()
	return p
}

// transitionRule is one row of the state machine. ok is called with the set and the key and returns
// the refusal, or nil.
type transitionRule struct {
	from, to SigningStatus
	ok       func(s *SigningSet, k SigningKeyRecord, o TransitionOpts) error
}

func always(*SigningSet, SigningKeyRecord, TransitionOpts) error { return nil }

func needsNoStandby(s *SigningSet, k SigningKeyRecord, _ TransitionOpts) error {
	if k.PublicOnly {
		return invalidf("A public-only key cannot sign, so it cannot be on standby.")
	}
	if sb := s.Standby(); sb != nil && sb.ID != k.ID {
		return conflictf("You may only have one standby key at a time.")
	}
	return nil
}

func refuse400(msg string) func(*SigningSet, SigningKeyRecord, TransitionOpts) error {
	return func(*SigningSet, SigningKeyRecord, TransitionOpts) error { return invalidf("%s", msg) }
}

// transitionRules is section 4.2 of the design as a table. A pair that is not listed is refused with
// "that change is not possible".
var transitionRules = []transitionRule{
	{SigningStandby, SigningInUse, func(_ *SigningSet, k SigningKeyRecord, _ TransitionOpts) error {
		if k.PublicOnly {
			return invalidf("A public-only key cannot sign.")
		}
		return nil
	}},
	{SigningStandby, SigningPreviouslyUsed, always},
	{SigningStandby, SigningRevoked, refuse400("Move the key to previously used before revoking it.")},
	{SigningPreviouslyUsed, SigningStandby, needsNoStandby},
	{SigningPreviouslyUsed, SigningRevoked, func(_ *SigningSet, k SigningKeyRecord, o TransitionOpts) error {
		if k.Legacy && !o.LegacyDisabled {
			return conflictf("Disable the legacy anon and service_role API keys before revoking the legacy JWT secret.")
		}
		return nil
	}},
	{SigningPreviouslyUsed, SigningInUse, refuse400("Move the key to standby, then rotate.")},
	{SigningRevoked, SigningStandby, needsNoStandby},
	{SigningRevoked, SigningInUse, refuse400("Move the key to standby, then rotate.")},
	{SigningRevoked, SigningPreviouslyUsed, refuse400("Move the key to standby first.")},
	{SigningInUse, SigningStandby, refuse400("Rotate to another key first.")},
	{SigningInUse, SigningPreviouslyUsed, refuse400("Rotate to another key first.")},
	{SigningInUse, SigningRevoked, refuse400("Rotate to another key first.")},
}

// Transition moves the key id to the status to. Setting a key to the status it has is a plan that
// changes nothing. Moving a standby key to in_use is a rotation: the key in use becomes previously
// used in the same plan.
func (s *SigningSet) Transition(id string, to SigningStatus, o TransitionOpts) (*SigningPlan, error) {
	if !to.Valid() {
		return nil, invalidf("%q is not a signing key status.", to)
	}
	if !s.Migrated() {
		return nil, &SigningError{Kind: SigningNotFound, Msg: "Signing key not found."}
	}
	pk, ok := s.byID[id]
	if !ok {
		return nil, &SigningError{Kind: SigningNotFound, Msg: "Signing key not found."}
	}
	k := pk.rec
	if k.Status == to {
		return &SigningPlan{Kind: PlanNone, Set: s, Key: k, From: k.Status}, nil
	}
	var rule *transitionRule
	for i := range transitionRules {
		if transitionRules[i].from == k.Status && transitionRules[i].to == to {
			rule = &transitionRules[i]
			break
		}
	}
	if rule == nil {
		return nil, invalidf("A key that is %s cannot be moved to %s.", k.Status, to)
	}
	if err := rule.ok(s, k, o); err != nil {
		return nil, err
	}
	p := &SigningPlan{Kind: PlanStatusChanged, From: k.Status}
	moved := k
	moved.Status, moved.UpdatedAt = to, o.Now
	changed := []SigningKeyRecord{moved}
	if to == SigningInUse {
		moved.Signed = true
		changed[0] = moved
		p.Kind = PlanRotated
		prev := s.byID[s.inUse].rec
		prev.Status, prev.UpdatedAt = SigningPreviouslyUsed, o.Now
		changed = append(changed, prev)
	}
	next, err := s.with(changed, nil, o.Now, true)
	if err != nil {
		return nil, err
	}
	p.Key, p.Changed = moved, changed
	return s.plan(next, p), nil
}

// Create adds the new key rec in the status status (in_use or standby). A key that is created in use
// rotates to itself in the same plan. The set must be migrated.
func (s *SigningSet) Create(rec SigningKeyRecord, status SigningStatus, o TransitionOpts) (*SigningPlan, error) {
	if !s.Migrated() {
		return nil, conflictf("Migrate the legacy JWT secret before adding signing keys.")
	}
	if status != SigningInUse && status != SigningStandby {
		return nil, invalidf("A new signing key is created in_use or standby.")
	}
	if rec.PublicOnly || rec.Legacy {
		return nil, invalidf("That key cannot be created through this call.")
	}
	if _, dup := s.byID[rec.ID]; dup {
		return nil, conflictf("A signing key with that id exists.")
	}
	if status == SigningStandby && s.Standby() != nil {
		return nil, conflictf("You may only have one standby key at a time.")
	}
	rec.Status, rec.CreatedAt, rec.UpdatedAt = status, o.Now, o.Now
	rec.Signed = status == SigningInUse
	changed := []SigningKeyRecord{rec}
	p := &SigningPlan{Kind: PlanCreated, Key: rec}
	if status == SigningInUse {
		prev := s.byID[s.inUse].rec
		prev.Status, prev.UpdatedAt = SigningPreviouslyUsed, o.Now
		changed = append(changed, prev)
	}
	next, err := s.with(changed, nil, o.Now, true)
	if err != nil {
		return nil, err
	}
	p.Changed = changed
	return s.plan(next, p), nil
}

// CreatePublic adds a verify-only key (a public key of a project that was moved here), previously used.
func (s *SigningSet) CreatePublic(rec SigningKeyRecord, o TransitionOpts) (*SigningPlan, error) {
	if !s.Migrated() {
		return nil, conflictf("Migrate the legacy JWT secret before adding signing keys.")
	}
	if !rec.PublicOnly {
		return nil, invalidf("That is not a public-only key.")
	}
	if _, dup := s.byID[rec.ID]; dup {
		return nil, conflictf("A signing key with that id exists.")
	}
	rec.Status, rec.CreatedAt, rec.UpdatedAt, rec.Signed = SigningPreviouslyUsed, o.Now, o.Now, true
	next, err := s.with([]SigningKeyRecord{rec}, nil, o.Now, true)
	if err != nil {
		return nil, err
	}
	return s.plan(next, &SigningPlan{Kind: PlanCreated, Key: rec, Changed: []SigningKeyRecord{rec}}), nil
}

// Delete removes a revoked key for good: only a revoked key, never the legacy record, and only once it
// has been revoked for o.DeleteDelay.
func (s *SigningSet) Delete(id string, o TransitionOpts) (*SigningPlan, error) {
	if !s.Migrated() {
		return nil, &SigningError{Kind: SigningNotFound, Msg: "Signing key not found."}
	}
	pk, ok := s.byID[id]
	if !ok {
		return nil, &SigningError{Kind: SigningNotFound, Msg: "Signing key not found."}
	}
	k := pk.rec
	switch {
	case k.Legacy:
		return nil, conflictf("The legacy JWT secret cannot be deleted.")
	case k.Status != SigningRevoked:
		return nil, conflictf("Only a revoked key can be deleted; this key is %s.", k.Status)
	case o.DeleteDelay > 0 && o.Now.Before(k.UpdatedAt.Add(o.DeleteDelay)):
		return nil, conflictf("The key was revoked less than %s ago; it can be deleted after %s.", o.DeleteDelay, k.UpdatedAt.Add(o.DeleteDelay).UTC().Format(time.RFC3339))
	}
	next, err := s.with(nil, []string{id}, o.Now, true)
	if err != nil {
		return nil, err
	}
	return s.plan(next, &SigningPlan{Kind: PlanDeleted, Key: k, From: k.Status, Deleted: []string{id}}), nil
}

// MigrateLegacy is the dashboard's "Migrate JWT secret": the project's JWT secret becomes the key in
// use (so no token changes), and a new key of algorithm alg is created on standby. s must be the
// legacy mode. The cooldown does not start: the rotation that follows is the point of the migration.
func MigrateLegacy(ref, alg string, now time.Time) (*SigningPlan, error) {
	standby, err := GenerateSigningKey(ref, alg, now)
	if err != nil {
		return nil, err
	}
	standby.Status = SigningStandby
	legacy := SigningKeyRecord{
		ID: NewUUID(), Algorithm: AlgHS256, Status: SigningInUse, Legacy: true, Signed: true, Ref: ref,
		CreatedAt: now.Add(-time.Nanosecond), UpdatedAt: now,
	}
	changed := []SigningKeyRecord{legacy, standby}
	next, err := NewSigningSet(changed, SigningMeta{Version: 1})
	if err != nil {
		return nil, err
	}
	var none *SigningSet
	p := none.plan(next, &SigningPlan{Kind: PlanMigrated, Key: legacy, Changed: changed})
	p.SignerChanged = false // the project's secret signed before and signs now
	return p, nil
}

// NewSigningSetFor builds the set of a new project: the key key in use and the legacy record
// previously used, so that the anon and service_role keys and the opaque keys keep verifying.
func NewSigningSetFor(ref string, key SigningKeyRecord, now time.Time) (*SigningSet, error) {
	key.Status, key.CreatedAt, key.UpdatedAt, key.Ref, key.Signed = SigningInUse, now, now, ref, true
	legacy := SigningKeyRecord{
		ID: NewUUID(), Algorithm: AlgHS256, Status: SigningPreviouslyUsed, Legacy: true, Signed: true, Ref: ref,
		CreatedAt: now.Add(-time.Nanosecond), UpdatedAt: now,
	}
	return NewSigningSet([]SigningKeyRecord{legacy, key}, SigningMeta{Version: 1})
}

// SigningSecretName is the secret name of the record with id.
func SigningSecretName(id string) string { return NamePrefixSigningKey + id }

// loadSigningKeys decodes the signing-key secrets of a plaintext secret map.
func (k *ProjectKeys) loadSigningKeys(m map[string]string) {
	k.Signing, k.SigningErr = nil, nil
	k.InertSecret = m[NameInertSecret]
	var recs []SigningKeyRecord
	for name, v := range m {
		if !strings.HasPrefix(name, NamePrefixSigningKey) {
			continue
		}
		r, err := UnmarshalSigningKey([]byte(v))
		if err != nil || r.ID == "" {
			k.SigningErr = fmt.Errorf("secrets: signing key secret %s is unreadable", name)
			return
		}
		if name != SigningSecretName(r.ID) {
			k.SigningErr = fmt.Errorf("secrets: signing key secret %s holds the key %s", name, r.ID)
			return
		}
		recs = append(recs, r)
	}
	var meta SigningMeta
	if v := m[NameSigningMeta]; v != "" {
		_ = json.Unmarshal([]byte(v), &meta)
	}
	k.Signing, k.SigningErr = NewSigningSet(recs, meta)
}

// CheckSigningRef reports a signing key record that was sealed for another project.
func (k *ProjectKeys) CheckSigningRef(ref string) error {
	if k.SigningErr != nil {
		return k.SigningErr
	}
	for _, r := range k.Signing.Records() {
		if r.Ref != "" && r.Ref != ref {
			return fmt.Errorf("secrets: signing key %s belongs to project %s, not %s", r.ID, r.Ref, ref)
		}
	}
	return nil
}

// MarshalSigningMeta is the plaintext stored for the bookkeeping.
func MarshalSigningMeta(m SigningMeta) []byte {
	b, _ := json.Marshal(m)
	return b
}

// EffectiveSecret is the JWT secret the services get: the project's secret while tokens signed with it
// verify, else the inert one (see NameInertSecret). Once the legacy secret is revoked and no inert
// secret is stored it is empty, never the revoked secret: the services refuse to start on it, which
// fails closed. The signing-key calls store the inert secret before they render anything.
func (k *ProjectKeys) EffectiveSecret() string {
	if k.Signing.LegacyTrusted() {
		return k.JWTSecret
	}
	return k.InertSecret
}

// NewInertSecret returns a value for NameInertSecret.
func NewInertSecret() string { return RandomString(40, alnum) }

// keysWire is ProjectKeys without its methods, so that its JSON form can be extended without recursion.
type keysWire ProjectKeys

// signingWire is the JSON form of ProjectKeys: the fields it always had, plus the signing keys that
// the in-memory form keeps out of its exported fields. A project's keys cross the mesh when the engine
// drives a project homed on another node (internal/placement), and that node must render the same key
// set; the rows are the same plaintext the registry holds sealed.
type signingWire struct {
	keysWire
	SigningRows map[string]string `json:"signing_rows,omitempty"`
	Inert       string            `json:"inert_secret,omitempty"`
}

// MarshalJSON implements json.Marshaler.
func (k ProjectKeys) MarshalJSON() ([]byte, error) {
	rows, err := k.Signing.secrets()
	if err != nil {
		return nil, err
	}
	w := signingWire{keysWire: keysWire(k), Inert: k.InertSecret}
	if len(rows) > 0 {
		w.SigningRows = make(map[string]string, len(rows))
		for n, b := range rows {
			w.SigningRows[n] = string(b)
		}
	}
	return json.Marshal(w)
}

// UnmarshalJSON implements json.Unmarshaler.
func (k *ProjectKeys) UnmarshalJSON(b []byte) error {
	var w signingWire
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*k = ProjectKeys(w.keysWire)
	m := map[string]string{NameInertSecret: w.Inert}
	for n, v := range w.SigningRows {
		m[n] = v
	}
	k.loadSigningKeys(m)
	return nil
}
