package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/registry"
	"github.com/supavise/supavise/internal/secrets"
)

// SigningKeyManager is the Manager capability behind the dashboard's JWT Keys page and the
// Management API's signing-keys routes: the keys that sign a project's tokens and the keys that
// services trust to verify them. *Engine implements it. The model (what each state means, which moves
// are allowed, what each service is given) is internal/secrets/signingkeys.go; this file applies it.
//
// Every call that changes a key is answered after the change is in force: stored, rendered into the
// units that read it, sent to the Realtime and Storage tenants, and confirmed by a probe that asks
// PostgREST and GoTrue whether a token of the key verifies (or no longer verifies). The Edge Functions
// environment is the caller's (internal/functions), as it is for SetJWTSecret. A replica that could not
// be updated is a *ReplicaKeysError returned together with the key: the change is in force and stays.
type SigningKeyManager interface {
	// SigningKeys returns the project's signing keys: nil in legacy mode.
	SigningKeys(ctx context.Context, ref string) (*secrets.SigningSet, error)
	// MigrateLegacy makes the project's JWT secret the key in use and adds a new key on standby.
	// It returns the legacy key.
	MigrateLegacy(ctx context.Context, ref string) (secrets.SigningKeyRecord, error)
	// CreateSigningKey adds a key, generated or imported.
	CreateSigningKey(ctx context.Context, ref string, in CreateSigningKey) (secrets.SigningKeyRecord, error)
	// SetSigningKeyStatus moves a key to another state (rotate is standby to in_use).
	SetSigningKeyStatus(ctx context.Context, ref, id string, to secrets.SigningStatus) (secrets.SigningKeyRecord, error)
	// DeleteSigningKey removes a revoked key, private half and all.
	DeleteSigningKey(ctx context.Context, ref, id string) (secrets.SigningKeyRecord, error)
	// AddTrustedSigningKey adds a verify-only public key (from a hosted project).
	AddTrustedSigningKey(ctx context.Context, ref string, publicJWK json.RawMessage) (secrets.SigningKeyRecord, error)
}

var _ SigningKeyManager = (*Engine)(nil)

// CreateSigningKey is the request of Engine.CreateSigningKey.
type CreateSigningKey struct {
	// Algorithm is ES256, RS256 or HS256 (EdDSA is refused).
	Algorithm string
	// Status is in_use or standby; empty means standby.
	Status secrets.SigningStatus
	// PrivateJWK imports a key; empty generates one.
	PrivateJWK json.RawMessage
}

// ErrSigningKeyNotFound is the refusal of a call about a key that does not exist.
var ErrSigningKeyNotFound = errors.New("lifecycle: signing key not found")

// SigningKeyConflict is a change that the state of the keys does not allow (a second standby, a
// revoke of the legacy secret while the legacy API keys are on). Msg is for the person who asked.
type SigningKeyConflict struct{ Msg string }

func (e *SigningKeyConflict) Error() string { return e.Msg }

// SigningKeyInvalid is a request that cannot be done (a move the machine does not have, a key that fails
// validation). Msg is for the person who asked.
type SigningKeyInvalid struct{ Msg string }

func (e *SigningKeyInvalid) Error() string { return e.Msg }

// SigningKeyThrottled is a change refused because the previous one was too recent (config
// [auth] signing_key_cooldown). Its text is the one Studio parses.
type SigningKeyThrottled struct{ Until time.Time }

func (e *SigningKeyThrottled) Error() string {
	return "Please wait until " + e.Until.UTC().Format(time.RFC3339) + " before attempting this request again."
}

// KeyStepProbe: asking a service whether a token of a key verifies.
const KeyStepProbe KeyStep = "probe"

// SigningKeysError is the failure of a signing-keys call after it began to apply the change. The
// previous keys were put back unless NotRestored is set, which means that putting them back failed too
// (the log names the step) and the services may run on either set.
type SigningKeysError struct {
	Step        KeyStep
	Err         error
	NotRestored bool
}

func (e *SigningKeysError) Error() string {
	if e.NotRestored {
		return fmt.Sprintf("lifecycle: change the signing keys (failed at %s, and the previous keys could not be restored; check the project's services): %v", e.Step, e.Err)
	}
	return fmt.Sprintf("lifecycle: change the signing keys (the previous keys are back in use; failed at %s): %v", e.Step, e.Err)
}

func (e *SigningKeysError) Unwrap() error { return e.Err }

// signingRefusal turns a refusal of the model into this package's errors.
func signingRefusal(err error) error {
	var se *secrets.SigningError
	if !errors.As(err, &se) {
		return err
	}
	switch se.Kind {
	case secrets.SigningNotFound:
		return fmt.Errorf("%w", ErrSigningKeyNotFound)
	case secrets.SigningConflict:
		return &SigningKeyConflict{Msg: se.Msg}
	default:
		return &SigningKeyInvalid{Msg: se.Msg}
	}
}

// SigningPlane is the optional Plane capability the signing-key calls use to change what a service
// trusts without restarting it. *PostgresPlane has it; a plane that does not, or that answers
// ErrNotSupported (the router for a project homed on another node), is driven with Reconfigure, which
// restarts GoTrue and PostgREST.
type SigningPlane interface {
	// ReloadVerifiers renders PostgREST's key file and unit from keys and makes the running PostgREST
	// read it: a reload signal when only the file changed, a restart when the unit's environment did,
	// and returns once PostgREST answers.
	ReloadVerifiers(ctx context.Context, p *registry.Project, keys *secrets.ProjectKeys) error
	// ReloadSigner renders GoTrue's key set and secret from keys and makes the running GoTrue use
	// them: a reload signal when its launcher already reads the key directory, a restart otherwise.
	ReloadSigner(ctx context.Context, p *registry.Project, keys *secrets.ProjectKeys) error
	// ProbeJWT sends token to svc (config.SvcPostgREST or config.SvcGoTrue) of p on loopback and returns
	// the HTTP status: 200 when the service accepts the token, 401 or 403 when it does not.
	ProbeJWT(ctx context.Context, p *registry.Project, svc, token string) (int, error)
}

// signingProbe is one question asked of a service after a change.
type signingProbe struct {
	svc    string
	label  string
	token  string
	accept bool
}

// SigningKeys implements SigningKeyManager.
func (e *Engine) SigningKeys(ctx context.Context, ref string) (*secrets.SigningSet, error) {
	k, err := e.loadKeys(ctx, ref)
	if err != nil {
		return nil, err
	}
	if k.SigningErr != nil {
		return nil, fmt.Errorf("lifecycle: signing keys of %s: %w", ref, k.SigningErr)
	}
	return k.Signing, nil
}

// MigrateLegacy implements SigningKeyManager. The project's JWT secret stays what signs, so no token
// changes and, because the services render exactly as before until a key besides the legacy secret has
// to be trusted, no service is touched: the new key waits on standby in the registry. A project that
// is migrated already is a conflict.
func (e *Engine) MigrateLegacy(ctx context.Context, ref string) (secrets.SigningKeyRecord, error) {
	rec, _, err := e.changeSigning(ctx, ref, "migrate the JWT secret of", false, func(old *secrets.ProjectKeys, now time.Time) (*secrets.SigningPlan, error) {
		if old.Signing.Migrated() {
			return nil, &secrets.SigningError{Kind: secrets.SigningConflict, Msg: "The legacy JWT secret is already a signing key."}
		}
		return secrets.MigrateLegacy(ref, e.newKeyAlgorithm(), now)
	})
	return rec, err
}

// newKeyAlgorithm is the algorithm of the key a migration adds on standby: ES256, the one Studio and the
// CLI preselect and the one that is cheap to generate (the daemon migrates every project at start, and an
// RSA key takes a fraction of a second each).
func (e *Engine) newKeyAlgorithm() string { return secrets.AlgES256 }

// CreateSigningKey implements SigningKeyManager.
func (e *Engine) CreateSigningKey(ctx context.Context, ref string, in CreateSigningKey) (secrets.SigningKeyRecord, error) {
	rec, err := e.changeSigningOp(ctx, ref, "add a signing key to", true, func(old *secrets.ProjectKeys, now time.Time, o secrets.TransitionOpts) (*secrets.SigningPlan, error) {
		status := in.Status
		if status == "" {
			status = secrets.SigningStandby
		}
		var key secrets.SigningKeyRecord
		var err error
		if len(in.PrivateJWK) > 0 {
			key, err = secrets.ImportSigningKey(ref, in.Algorithm, in.PrivateJWK, old.Signing, now)
		} else {
			key, err = secrets.GenerateSigningKey(ref, in.Algorithm, now)
		}
		if err != nil {
			return nil, err
		}
		return old.Signing.Create(key, status, o)
	})
	return rec, err
}

// SetSigningKeyStatus implements SigningKeyManager.
func (e *Engine) SetSigningKeyStatus(ctx context.Context, ref, id string, to secrets.SigningStatus) (secrets.SigningKeyRecord, error) {
	return e.changeSigningOp(ctx, ref, "change a signing key of", true, func(old *secrets.ProjectKeys, _ time.Time, o secrets.TransitionOpts) (*secrets.SigningPlan, error) {
		return old.Signing.Transition(id, to, o)
	})
}

// DeleteSigningKey implements SigningKeyManager. Nothing is restarted: a revoked key is trusted by
// no service, and deleting its record removes the private half from the registry.
func (e *Engine) DeleteSigningKey(ctx context.Context, ref, id string) (secrets.SigningKeyRecord, error) {
	return e.changeSigningOp(ctx, ref, "delete a signing key of", true, func(old *secrets.ProjectKeys, _ time.Time, o secrets.TransitionOpts) (*secrets.SigningPlan, error) {
		return old.Signing.Delete(id, o)
	})
}

// AddTrustedSigningKey implements SigningKeyManager.
func (e *Engine) AddTrustedSigningKey(ctx context.Context, ref string, publicJWK json.RawMessage) (secrets.SigningKeyRecord, error) {
	return e.changeSigningOp(ctx, ref, "add a trusted key to", true, func(old *secrets.ProjectKeys, now time.Time, o secrets.TransitionOpts) (*secrets.SigningPlan, error) {
		key, err := secrets.ImportPublicKey(ref, publicJWK, old.Signing, now)
		if err != nil {
			return nil, err
		}
		return old.Signing.CreatePublic(key, o)
	})
}

// changeSigningOp is changeSigning for the calls that start the cooldown.
func (e *Engine) changeSigningOp(ctx context.Context, ref, op string, throttled bool, build func(*secrets.ProjectKeys, time.Time, secrets.TransitionOpts) (*secrets.SigningPlan, error)) (secrets.SigningKeyRecord, error) {
	rec, _, err := e.changeSigning(ctx, ref, op, throttled, func(old *secrets.ProjectKeys, now time.Time) (*secrets.SigningPlan, error) {
		return build(old, now, secrets.TransitionOpts{Now: now, LegacyDisabled: old.LegacyDisabled, DeleteDelay: e.cfg.Auth.DeleteDelay()})
	})
	return rec, err
}

// changeSigning is the common path of every call that changes the keys: it takes the project's lock,
// loads the keys, asks the model for the plan, and applies it. The returned plan is nil when nothing
// changed. A *ReplicaKeysError comes back together with the record.
func (e *Engine) changeSigning(ctx context.Context, ref, op string, throttled bool, build func(*secrets.ProjectKeys, time.Time) (*secrets.SigningPlan, error)) (secrets.SigningKeyRecord, *secrets.SigningPlan, error) {
	if ref == config.SystemRef {
		return secrets.SigningKeyRecord{}, nil, fmt.Errorf("%w: the dashboard's own sign-in keeps its JWT secret; the system project has no signing keys", ErrInvalidState)
	}
	if err := e.upgradeBusy(ref, op); err != nil {
		return secrets.SigningKeyRecord{}, nil, err
	}
	unlock, err := e.lock(ctx, ref)
	if err != nil {
		return secrets.SigningKeyRecord{}, nil, err
	}
	defer unlock()
	p, err := e.reg.GetProject(ctx, ref)
	if err != nil {
		return secrets.SigningKeyRecord{}, nil, err
	}
	if err := e.atHome(p, op); err != nil {
		return secrets.SigningKeyRecord{}, nil, err
	}
	if p.Status != registry.StatusInactive && !p.Status.Running() {
		return secrets.SigningKeyRecord{}, nil, invalidState(p, op)
	}
	old, err := e.loadKeys(ctx, ref)
	if err != nil {
		return secrets.SigningKeyRecord{}, nil, err
	}
	if old.SigningErr != nil {
		return secrets.SigningKeyRecord{}, nil, fmt.Errorf("lifecycle: signing keys of %s are unreadable, nothing was changed: %w", ref, old.SigningErr)
	}
	now := e.opts.Now()
	if throttled {
		if until := old.Signing.CooldownUntil(now, e.cfg.Auth.Cooldown()); !until.IsZero() {
			return secrets.SigningKeyRecord{}, nil, &SigningKeyThrottled{Until: until}
		}
	}
	plan, err := build(old, now)
	if err != nil {
		return secrets.SigningKeyRecord{}, nil, signingRefusal(err)
	}
	if plan.NoChange() {
		return plan.Key, nil, nil
	}
	nk := *old
	nk.Signing = plan.Set
	if (plan.Set.NeedsKeySet() || !plan.Set.LegacyTrusted()) && nk.InertSecret == "" {
		// GoTrue's unit keeps the inert secret as its own so that the unit never changes when the keys do, and the
		// services get it as their secret once the legacy secret is revoked.
		nk.InertSecret = secrets.NewInertSecret()
	}
	if err := e.applySigningKeys(ctx, p, old, &nk, plan); err != nil {
		e.event(ctx, ref, "project.signing_keys_failed", map[string]string{"change": string(plan.Kind), "key": plan.Key.ID, "error": err.Error()})
		return secrets.SigningKeyRecord{}, nil, err
	}
	e.event(ctx, ref, "project.signing_key_"+string(plan.Kind), map[string]string{
		"id": plan.Key.ID, "algorithm": plan.Key.Algorithm, "from": string(plan.From), "to": string(plan.Key.Status),
	})
	if plan.Kind == secrets.PlanDeleted || plan.Kind == secrets.PlanMigrated {
		// Nothing a replica renders changed: a deleted key was not trusted, and a migrated project renders as before.
		return plan.Key, plan, nil
	}
	return plan.Key, plan, e.updateReplicaKeys(ctx, p, &nk)
}

// putSigningRows seals and stores rows (name to plaintext).
func (e *Engine) putSigningRows(ctx context.Context, ref string, rows map[string][]byte) error {
	for name, pt := range rows {
		sealed, err := e.sec.Seal(pt)
		if err != nil {
			return err
		}
		if err := e.reg.PutSecret(ctx, ref, name, sealed); err != nil {
			return fmt.Errorf("lifecycle: store %s: %w", name, err)
		}
	}
	return nil
}

func (e *Engine) deleteSigningRows(ctx context.Context, ref string, names []string) error {
	for _, name := range names {
		if err := registry.DeleteSecret(ctx, e.reg, ref, name); err != nil {
			return fmt.Errorf("lifecycle: delete %s: %w", name, err)
		}
	}
	return nil
}

// signingRender is what the services are told, to compare two key sets without touching a service.
type signingRender struct {
	keySet    bool
	postgrest string // the key file of PostgREST and the secret of its SQL settings
	goTrue    string // GOTRUE_JWT_KEYS, the secret and the valid methods
}

func renderOf(k *secrets.ProjectKeys) signingRender {
	r := signingRender{keySet: k.Signing.NeedsKeySet()}
	if !r.keySet {
		r.postgrest, r.goTrue = "secret:"+k.JWTSecret, "secret:"+k.JWTSecret
		return r
	}
	jwks, _ := k.Signing.VerifierJWKS(k.JWTSecret, secrets.TargetPostgREST)
	r.postgrest = string(jwks) + "\x00" + k.EffectiveSecret()
	keys, _ := k.Signing.GoTrueKeysJSON(k.JWTSecret)
	r.goTrue = keys + "\x00" + k.EffectiveSecret() + "\x00" + k.Signing.GoTrueValidMethods()
	return r
}

// tenantsDiffer reports whether the Realtime and Storage tenants of a project are told something else by b
// than by a: the secret in force or the key set.
func tenantsDiffer(a, b *secrets.ProjectKeys) bool {
	return a.EffectiveSecret() != b.EffectiveSecret() || !bytes.Equal(a.TenantJWKS(), b.TenantJWKS())
}

// applySigningKeys makes nk the signing keys of p. The order is the one that never leaves a token that
// one service issues or advertises unverifiable by another: the registry first (the proxy's key cache
// drops at once), then the verifiers (PostgREST, then the Realtime and Storage tenants), then the
// signer (GoTrue), then a probe of each service, and the replicas last (the caller does them). A step
// that fails stores and applies the previous keys again. A paused project only gets the stored rows.
// The caller holds the project's lock.
func (e *Engine) applySigningKeys(ctx context.Context, p *registry.Project, old, nk *secrets.ProjectKeys, plan *secrets.SigningPlan) error {
	ref := p.Ref
	fail := func(step KeyStep, cause error) error {
		restored := e.restoreSigning(ctx, p, old, nk, plan, step)
		return &SigningKeysError{Step: step, Err: cause, NotRestored: !restored}
	}
	rows, err := plan.PlanSecrets()
	if err != nil {
		return fail(KeyStepStore, err)
	}
	if nk.InertSecret != "" && nk.InertSecret != old.InertSecret {
		rows[secrets.NameInertSecret] = []byte(nk.InertSecret)
	}
	if err := e.putSigningRows(ctx, ref, rows); err != nil {
		return fail(KeyStepStore, err)
	}
	var gone []string
	for _, id := range plan.Deleted {
		gone = append(gone, secrets.SigningSecretName(id))
	}
	if err := e.deleteSigningRows(ctx, ref, gone); err != nil {
		return fail(KeyStepStore, err)
	}
	if !p.Status.Running() {
		return nil
	}
	if err := e.applySigningServices(ctx, p, old, nk, plan); err != nil {
		var se *SigningKeysError
		if errors.As(err, &se) {
			restored := e.restoreSigning(ctx, p, old, nk, plan, se.Step)
			se.NotRestored = !restored
			return se
		}
		return err
	}
	return nil
}

// applySigningServices does steps 3 to 5 of applySigningKeys. A failure is a *SigningKeysError that
// does not yet say whether the previous keys came back.
func (e *Engine) applySigningServices(ctx context.Context, p *registry.Project, old, nk *secrets.ProjectKeys, plan *secrets.SigningPlan) error {
	before, after := renderOf(old), renderOf(nk)
	if plan.Kind == secrets.PlanDeleted || (before == after && !plan.TrustGrew && !plan.TrustShrank && !plan.SignerChanged) {
		return nil // no service holds anything that changed (a deleted key was not trusted; a new standby key is not either)
	}
	sp, hasSP := e.plane.(SigningPlane)
	restarted := false
	reconfigure := func() error {
		if restarted {
			return nil
		}
		restarted = true
		return e.plane.Reconfigure(ctx, p, nk)
	}
	if before.postgrest != after.postgrest || before.keySet != after.keySet {
		err := ErrNotSupported
		if hasSP {
			err = sp.ReloadVerifiers(ctx, p, nk)
		}
		if errors.Is(err, ErrNotSupported) {
			err = reconfigure()
		}
		if err != nil {
			return &SigningKeysError{Step: KeyStepRestart, Err: fmt.Errorf("PostgREST: %w", err)}
		}
	}
	if len(e.opts.Fleet) > 0 && tenantsDiffer(old, nk) {
		spec, err := e.tenantSpec(ctx, p, nk)
		if err == nil {
			err = e.opts.Fleet.EnsureTenant(ctx, spec)
		}
		if err != nil {
			return &SigningKeysError{Step: KeyStepTenants, Err: fmt.Errorf("update fleet tenants: %w", err)}
		}
	}
	if before.goTrue != after.goTrue || before.keySet != after.keySet {
		err := ErrNotSupported
		if hasSP {
			err = sp.ReloadSigner(ctx, p, nk)
		}
		if errors.Is(err, ErrNotSupported) {
			err = reconfigure()
		}
		if err != nil {
			return &SigningKeysError{Step: KeyStepRestart, Err: fmt.Errorf("GoTrue: %w", err)}
		}
	}
	if hasSP {
		if err := e.probeSigning(ctx, sp, p, old, nk); err != nil {
			return &SigningKeysError{Step: KeyStepProbe, Err: err}
		}
	}
	return nil
}

// restoreSigning puts the previous keys back after a failed change: the stored rows (the records the
// plan changed as they were, the ones it added removed, the ones it deleted back), and, when the
// project runs and the failure came after the first service was told, the services. It reports whether
// everything came back.
func (e *Engine) restoreSigning(ctx context.Context, p *registry.Project, old, nk *secrets.ProjectKeys, plan *secrets.SigningPlan, step KeyStep) bool {
	cctx, cancel := cleanupCtx(ctx)
	defer cancel()
	ref := p.Ref
	ok := true
	oldRows, err := old.SigningSecrets()
	if err == nil {
		err = e.putSigningRows(cctx, ref, oldRows)
	}
	var drop []string
	for _, r := range plan.Changed {
		if _, had := old.Signing.Record(r.ID); !had {
			drop = append(drop, secrets.SigningSecretName(r.ID))
		}
	}
	if !old.Signing.Migrated() {
		drop = append(drop, secrets.NameSigningMeta)
	}
	if old.InertSecret == "" && nk.InertSecret != "" {
		drop = append(drop, secrets.NameInertSecret)
	}
	if err == nil {
		err = e.deleteSigningRows(cctx, ref, drop)
	}
	if err != nil {
		ok = false
		e.log.Error("signing keys: could not restore the previous keys in the registry", "ref", ref, "error", err)
	}
	if !p.Status.Running() || step == KeyStepStore {
		return ok
	}
	// The services: apply the previous keys the way the change applied the new ones.
	if aerr := e.applySigningServicesQuiet(cctx, p, nk, old, plan); aerr != nil {
		ok = false
		e.log.Error("signing keys: could not put the previous keys back into the services", "ref", ref, "error", aerr)
	}
	return ok
}

// applySigningServicesQuiet applies keys to the services, from the state that from left them in, without
// probes (the rollback is not judged by them).
func (e *Engine) applySigningServicesQuiet(ctx context.Context, p *registry.Project, from, to *secrets.ProjectKeys, plan *secrets.SigningPlan) error {
	before, after := renderOf(from), renderOf(to)
	sp, hasSP := e.plane.(SigningPlane)
	var first error
	note := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}
	restarted := false
	reconfigure := func() {
		if !restarted {
			restarted = true
			note(e.plane.Reconfigure(ctx, p, to))
		}
	}
	// A half-applied change may have left any of the services on the new keys, so everything that differs
	// is applied again, verifiers first.
	if before.postgrest != after.postgrest || before.keySet != after.keySet {
		err := ErrNotSupported
		if hasSP {
			err = sp.ReloadVerifiers(ctx, p, to)
		}
		if errors.Is(err, ErrNotSupported) {
			reconfigure()
		} else {
			note(err)
		}
	}
	if len(e.opts.Fleet) > 0 && tenantsDiffer(from, to) {
		spec, err := e.tenantSpec(ctx, p, to)
		if err == nil {
			err = e.opts.Fleet.EnsureTenant(ctx, spec)
		}
		note(err)
	}
	if before.goTrue != after.goTrue || before.keySet != after.keySet {
		err := ErrNotSupported
		if hasSP {
			err = sp.ReloadSigner(ctx, p, to)
		}
		if errors.Is(err, ErrNotSupported) {
			reconfigure()
		} else {
			note(err)
		}
	}
	return first
}

// probeSigning asks PostgREST and GoTrue whether the new key set is the one in force: a token of the new
// key in use is accepted; a token of a key that stopped being trusted (a revoked key, the revoked legacy
// secret) is refused, and one of a key that started being trusted is accepted. Each attempt uses a new
// token, so that an answer PostgREST cached for an earlier one cannot stand in for a reload that did not
// happen. A service gets up to Options.SigningProbeTimeout to give the answer: GoTrue takes the grace
// period of its reload (about two seconds) to change its signer.
func (e *Engine) probeSigning(ctx context.Context, sp SigningPlane, p *registry.Project, old, nk *secrets.ProjectKeys) error {
	if !nk.Signing.NeedsKeySet() && !old.Signing.NeedsKeySet() {
		return nil // legacy renders on both sides: nothing about the keys changed in a service
	}
	type question struct {
		label  string
		accept bool
		// sign makes a token of the key the question is about, with the keys that hold its private half.
		sign func() (string, error)
	}
	var qs []question
	now := e.opts.Now()
	oldTrust, newTrust := map[string]bool{}, map[string]bool{}
	for _, r := range old.Signing.Verifies() {
		oldTrust[r.ID] = true
	}
	for _, r := range nk.Signing.Verifies() {
		newTrust[r.ID] = true
	}
	about := func(keys *secrets.ProjectKeys, id string) (rec secrets.SigningKeyRecord, ok bool) {
		rec, found := keys.Signing.Record(id)
		// A probe needs a private half the engine holds: an imported HS256 key, a legacy record and a
		// public-only key have none to sign with here (the legacy secret has its own question below).
		return rec, found && !rec.Legacy && !rec.PublicOnly && rec.Algorithm != secrets.AlgHS256
	}
	if in := nk.Signing.InUse(); in != nil {
		if rec, ok := about(nk, in.ID); ok {
			qs = append(qs, question{"the key in use " + rec.ID, true, func() (string, error) {
				return nk.Signing.SignWith(rec.ID, probeClaims(p.Ref, now), nk.JWTSecret)
			}})
		}
	}
	for id := range newTrust {
		if rec, ok := about(nk, id); ok && !oldTrust[id] && (nk.Signing.InUse() == nil || nk.Signing.InUse().ID != id) {
			qs = append(qs, question{"the key " + rec.ID, true, func() (string, error) {
				return nk.Signing.SignWith(rec.ID, probeClaims(p.Ref, now), nk.JWTSecret)
			}})
		}
	}
	for id := range oldTrust {
		if rec, ok := about(old, id); ok && !newTrust[id] {
			qs = append(qs, question{"the revoked key " + rec.ID, false, func() (string, error) {
				return old.Signing.SignWith(rec.ID, probeClaims(p.Ref, now), old.JWTSecret)
			}})
		}
	}
	if old.Signing.LegacyTrusted() != nk.Signing.LegacyTrusted() {
		qs = append(qs, question{"the legacy JWT secret", nk.Signing.LegacyTrusted(), func() (string, error) {
			return jwt.NewWithClaims(jwt.SigningMethodHS256, probeClaims(p.Ref, now)).SignedString([]byte(old.JWTSecret))
		}})
	}
	svcs := []string{config.SvcPostgREST, config.SvcGoTrue}
	if !hasPostgREST(p.Ref) {
		svcs = svcs[1:]
	}
	timeout := e.opts.SigningProbeTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	for _, q := range qs {
		for _, svc := range svcs {
			deadline := time.Now().Add(timeout)
			for {
				tok, err := q.sign()
				if err != nil {
					return fmt.Errorf("probe %s of %s: %w", q.label, svc, err)
				}
				status, perr := sp.ProbeJWT(ctx, p, svc, tok)
				if errors.Is(perr, ErrNotSupported) {
					return nil // the project's services run on another node: Reconfigure waited for them
				}
				var last string
				switch {
				case perr != nil:
					last = perr.Error()
				case q.accept && status == 200, !q.accept && (status == 401 || status == 403):
				default:
					last = fmt.Sprintf("answered %d", status)
				}
				if last == "" {
					break
				}
				if time.Now().After(deadline) || ctx.Err() != nil {
					verb := "refuse"
					if q.accept {
						verb = "accept"
					}
					return fmt.Errorf("%s did not %s a token of %s within %s (%s)", svc, verb, q.label, timeout, last)
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(250 * time.Millisecond):
				}
			}
		}
	}
	return nil
}

// probeClaims are the claims of a probe token: a service_role key's, so that GoTrue's admin API takes it
// and PostgREST switches to a role it has, with a lifetime of a minute and an id that is new every time.
func probeClaims(ref string, now time.Time) jwt.MapClaims {
	return jwt.MapClaims{
		"iss": "supabase", "ref": ref, "role": secrets.RoleServiceRole, "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
		"jti": secrets.NewUUID(),
	}
}

// AutoMigrateSigningKeys migrates every project this node drives (the ones homed on it, and on the leader
// every project, through the plane that routes by home) that is still in legacy mode, when
// [auth] auto_migrate_signing_keys allows it, one at a time, and returns the errors by ref. The migration
// of a project touches the registry only (see MigrateLegacy), so nothing restarts and no token changes;
// a node that is rolled back to a release without signing keys renders every project as it did. A
// migrated project is left alone, so the call is safe to repeat.
func (e *Engine) AutoMigrateSigningKeys(ctx context.Context) map[string]error {
	errs := map[string]error{}
	if !e.cfg.Auth.AutoMigrate() || e.opts.ReadOnly {
		return errs
	}
	ps, err := e.reg.ListProjects(ctx)
	if err != nil {
		errs[""] = err
		return errs
	}
	for i := range ps {
		p := ps[i]
		if p.Ref == config.SystemRef || !e.drives(&p) || (p.Status != registry.StatusInactive && !p.Status.Running()) {
			continue
		}
		if _, _, err := e.changeSigning(ctx, p.Ref, "migrate the JWT secret of", false, func(old *secrets.ProjectKeys, now time.Time) (*secrets.SigningPlan, error) {
			if old.Signing.Migrated() {
				return &secrets.SigningPlan{Kind: secrets.PlanNone}, nil
			}
			return secrets.MigrateLegacy(p.Ref, e.newKeyAlgorithm(), now)
		}); err != nil {
			errs[p.Ref] = err
		}
	}
	return errs
}
