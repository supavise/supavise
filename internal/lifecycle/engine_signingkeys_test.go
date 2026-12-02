package lifecycle

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/fleet"
	"github.com/supavise/supavise/internal/registry"
	"github.com/supavise/supavise/internal/secrets"
)

// sigPlane is a fake plane whose services verify tokens against the keys they were last given, as the real
// ones do: PostgREST and GoTrue each hold a copy of the keys at the time of the last reload or restart. It
// records the calls in the order they happen, with the fleet's.
type sigPlane struct {
	*fakePlane
	mu       sync.Mutex
	rest     *secrets.ProjectKeys
	auth     *secrets.ProjectKeys
	order    *[]string
	failAt   string // the first ReloadVerifiers or ReloadSigner with a state that names this fails: "signer", "verifiers"
	noSignal bool   // answer ErrNotSupported to ReloadVerifiers and ReloadSigner (the router of a project homed elsewhere)
}

func (s *sigPlane) note(c string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	*s.order = append(*s.order, c)
}

func (s *sigPlane) Create(ctx context.Context, p *registry.Project, k *secrets.ProjectKeys, seed DataSeeder) error {
	s.rest, s.auth = k, k
	return s.fakePlane.Create(ctx, p, k, seed)
}

func (s *sigPlane) Reconfigure(ctx context.Context, p *registry.Project, k *secrets.ProjectKeys) error {
	s.note("Reconfigure")
	s.rest, s.auth = k, k
	return s.fakePlane.Reconfigure(ctx, p, k)
}

func (s *sigPlane) ReloadVerifiers(_ context.Context, _ *registry.Project, k *secrets.ProjectKeys) error {
	if s.noSignal {
		return ErrNotSupported
	}
	s.note("ReloadVerifiers")
	if s.failAt == "verifiers" {
		s.failAt = "" // the rollback's reload succeeds
		return errors.New("postgrest did not come back")
	}
	s.rest = k
	return nil
}

func (s *sigPlane) ReloadSigner(_ context.Context, _ *registry.Project, k *secrets.ProjectKeys) error {
	if s.noSignal {
		return ErrNotSupported
	}
	s.note("ReloadSigner")
	if s.failAt == "signer" && k.Signing.AsymmetricInUse() {
		s.failAt = ""
		return errors.New("gotrue did not come back")
	}
	s.auth = k
	return nil
}

func (s *sigPlane) ProbeJWT(_ context.Context, _ *registry.Project, svc, token string) (int, error) {
	if s.noSignal {
		return 0, ErrNotSupported
	}
	k := s.rest
	if svc == config.SvcGoTrue {
		k = s.auth
	}
	s.note("Probe " + svc)
	if _, err := k.VerifyJWT(token); err != nil {
		return 401, nil
	}
	return 200, nil
}

// orderTenant records its calls in the same order as the plane.
type orderTenant struct {
	fakeTenant
	order *[]string
	mu2   sync.Mutex
}

func (o *orderTenant) EnsureTenant(ctx context.Context, s fleet.TenantSpec) error {
	o.mu2.Lock()
	*o.order = append(*o.order, "Tenant")
	o.mu2.Unlock()
	return o.fakeTenant.EnsureTenant(ctx, s)
}

type sigHarness struct {
	*harness
	sp     *sigPlane
	order  *[]string
	tenant *orderTenant
	now    time.Time
}

func newSigHarness(t *testing.T, mode string) *sigHarness {
	t.Helper()
	cfg := config.Default()
	cfg.Domain = "example.test"
	cfg.Projects.DefaultSigningKeys = mode
	cfg.Auth.SigningKeyCooldown = "0"
	sec, err := secrets.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	order := &[]string{}
	sh := &sigHarness{order: order, now: time.Now()}
	sh.sp = &sigPlane{fakePlane: newFakePlane(), order: order}
	sh.tenant = &orderTenant{order: order}
	h := &harness{reg: registry.NewMemory(), plane: sh.sp.fakePlane, tenant: &sh.tenant.fakeTenant, backup: &fakeBackup{}, cfg: cfg, sec: sec}
	h.e = NewEngine(cfg, h.reg, sec, fakeArts{}, sh.sp, Options{
		Fleet: fleet.Fleet{sh.tenant}, Backup: h.backup, SigningProbeTimeout: 300 * time.Millisecond,
		Now: func() time.Time { return sh.now },
	})
	sh.harness = h
	return sh
}

func (s *sigHarness) tick() { s.now = s.now.Add(time.Minute) }

func (s *sigHarness) reset() { *s.order = nil }

func (s *sigHarness) calls() string { return strings.Join(*s.order, " ") }

func (s *sigHarness) keys(t *testing.T, ref string) *secrets.ProjectKeys {
	t.Helper()
	k, err := s.e.Keys(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if k.SigningErr != nil {
		t.Fatal(k.SigningErr)
	}
	return k
}

func (s *sigHarness) disableLegacyKeys(t *testing.T, ref string) {
	t.Helper()
	sealed, err := s.sec.Seal(secrets.MarshalLegacyState(false))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.reg.PutSecret(context.Background(), ref, secrets.NameLegacyKeys, sealed); err != nil {
		t.Fatal(err)
	}
}

func tokenOf(t *testing.T, k *secrets.ProjectKeys) string {
	t.Helper()
	tok, err := k.SignJWT(probeClaims(testRefOf(k), time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func testRefOf(*secrets.ProjectKeys) string { return "abcdefghijklmnopqrst" }

func TestNewProjectsStartInSigningKeysMode(t *testing.T) {
	for _, tc := range []struct {
		mode string
		alg  string
	}{{"es256", secrets.AlgES256}, {"rs256", secrets.AlgRS256}, {"", secrets.AlgRS256}} {
		h := newSigHarness(t, tc.mode)
		p := h.create(t)
		k := h.keys(t, p.Ref)
		in, legacy := k.Signing.InUse(), k.Signing.Legacy()
		if in == nil || in.Algorithm != tc.alg || legacy == nil || legacy.Status != secrets.SigningPreviouslyUsed {
			t.Fatalf("%q: in use %v, legacy %v", tc.mode, in, legacy)
		}
		if k.InertSecret == "" || k.InertSecret == k.JWTSecret || !k.Signing.NeedsKeySet() {
			t.Fatalf("%q: a project that verifies with a key set has an inert secret and a key set", tc.mode)
		}
		// The legacy keys still work: they verify with the legacy record.
		if _, err := k.VerifyJWT(k.AnonKey); err != nil {
			t.Errorf("%q: the anon key does not verify: %v", tc.mode, err)
		}
		// The tenants get the key set and the secret in force, never the key's private half.
		spec := h.tenant.ensured[len(h.tenant.ensured)-1]
		if spec.JWKS == nil || spec.JWTSecret != k.JWTSecret || strings.Contains(string(spec.JWKS), `"d"`) {
			t.Errorf("%q: tenant spec = %+v", tc.mode, spec)
		}
		// The sealed rows are the records and the meta, one per key.
		sealed, _ := h.reg.GetSecrets(context.Background(), p.Ref)
		n := 0
		for name := range sealed {
			if strings.HasPrefix(name, secrets.NamePrefixSigningKey) {
				n++
			}
		}
		if n != 2 || sealed[secrets.NameSigningMeta] == nil || sealed[secrets.NameInertSecret] == nil {
			t.Errorf("%q: stored rows = %d signing keys, meta %v, inert %v", tc.mode, n, sealed[secrets.NameSigningMeta] != nil, sealed[secrets.NameInertSecret] != nil)
		}
	}
	// "legacy" keeps the project as it always was.
	h := newSigHarness(t, "legacy")
	k := h.keys(t, h.create(t).Ref)
	if k.Signing != nil || k.InertSecret != "" || h.tenant.ensured[0].JWKS != nil {
		t.Fatal("a legacy project has signing keys")
	}
	// An explicit request beats the node's choice, and Keys that are given are not given signing keys unless asked.
	p, err := h.e.Create(context.Background(), CreateRequest{Name: "x", Signing: "es256"})
	if err != nil || h.keys(t, p.Ref).Signing.InUse().Algorithm != secrets.AlgES256 {
		t.Fatalf("explicit es256: %v", err)
	}
	if _, err := h.e.Create(context.Background(), CreateRequest{Name: "x", Signing: "ps256"}); err == nil {
		t.Fatal("an unknown choice was accepted")
	}
}

func TestMigrateLegacyTouchesNoService(t *testing.T) {
	h := newSigHarness(t, "legacy")
	ctx := context.Background()
	p := h.create(t)
	before := h.keys(t, p.Ref)
	tenants := len(h.tenant.ensured)
	h.reset()
	rec, err := h.e.MigrateLegacy(ctx, p.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if !rec.Legacy || rec.Status != secrets.SigningInUse || rec.Algorithm != secrets.AlgHS256 {
		t.Fatalf("the migration returned %v", rec)
	}
	k := h.keys(t, p.Ref)
	if !k.Signing.Migrated() || k.Signing.InUse().ID != rec.ID || k.Signing.Standby() == nil || k.Signing.NeedsKeySet() {
		t.Fatal("legacy must be in use with a standby, and the services must still render as a legacy project")
	}
	if k.JWTSecret != before.JWTSecret || k.AnonKey != before.AnonKey || k.InertSecret != "" {
		t.Fatal("the migration changed a credential")
	}
	// Nothing restarted, reloaded or re-sent: a migrated project that signs with the legacy secret renders as before.
	if got := h.calls(); got != "" || len(h.tenant.ensured) != tenants || len(h.sp.reconf) != 0 {
		t.Fatalf("a migration touched the services: %q, %d tenant calls, reconfigure %v", got, len(h.tenant.ensured)-tenants, h.sp.reconf)
	}
	// The same call again is a conflict, as on hosted.
	var c *SigningKeyConflict
	if _, err := h.e.MigrateLegacy(ctx, p.Ref); !errors.As(err, &c) || !strings.Contains(err.Error(), "already a signing key") {
		t.Fatalf("second migration: %v", err)
	}
	evs, _ := h.reg.ListEvents(ctx, p.Ref, 5)
	if evs[0].Kind != "project.signing_key_migrated" {
		t.Fatalf("event = %s", evs[0].Kind)
	}
	// The JWT secret may still be changed: the services verify with it alone.
	if _, err := h.e.SetJWTSecret(ctx, p.Ref, hostedSecret); err != nil {
		t.Fatalf("a migrated project that signs with the legacy secret keeps its secret changeable: %v", err)
	}
	// So does one that signs with an asymmetric key and still trusts the legacy secret: the units follow.
	std := h.keys(t, p.Ref).Signing.Standby().ID
	h.tick()
	if _, err := h.e.SetSigningKeyStatus(ctx, p.Ref, std, secrets.SigningInUse); err != nil {
		t.Fatal(err)
	}
	nk, err := h.e.RotateKeys(ctx, p.Ref)
	if err != nil {
		t.Fatalf("RotateKeys of a project with signing keys: %v", err)
	}
	if h.sp.rest.JWTSecret != nk.JWTSecret || nk.Signing.InUse().ID != std {
		t.Fatal("the services did not take the new legacy secret, or the key in use changed")
	}
	// Auto-migration of a node's projects: only legacy-mode ones, once.
	h2 := newSigHarness(t, "legacy")
	a, b := h2.create(t), h2.create(t)
	if _, err := h2.e.MigrateLegacy(ctx, a.Ref); err != nil {
		t.Fatal(err)
	}
	if errs := h2.e.AutoMigrateSigningKeys(ctx); len(errs) != 0 {
		t.Fatal(errs)
	}
	if !h2.keys(t, b.Ref).Signing.Migrated() {
		t.Fatal("a legacy project was not migrated at start")
	}
	if errs := h2.e.AutoMigrateSigningKeys(ctx); len(errs) != 0 {
		t.Fatalf("a second pass: %v", errs)
	}
	h2.cfg.Auth.AutoMigrateSigningKeys = "false"
	c2 := h2.create(t)
	h2.e.AutoMigrateSigningKeys(ctx)
	if h2.keys(t, c2.Ref).Signing.Migrated() {
		t.Fatal("auto migration ran with auto_migrate_signing_keys = false")
	}
}

func TestRotateAppliesVerifiersThenTheSigner(t *testing.T) {
	h := newSigHarness(t, "legacy")
	ctx := context.Background()
	p := h.create(t)
	if _, err := h.e.MigrateLegacy(ctx, p.Ref); err != nil {
		t.Fatal(err)
	}
	legacyToken := tokenOf(t, h.keys(t, p.Ref)) // signed with the legacy secret, as every token so far
	std := h.keys(t, p.Ref).Signing.Standby().ID
	h.reset()
	h.tick()
	rec, err := h.e.SetSigningKeyStatus(ctx, p.Ref, std, secrets.SigningInUse)
	if err != nil {
		t.Fatal(err)
	}
	if rec.ID != std || rec.Status != secrets.SigningInUse {
		t.Fatalf("returned %v", rec)
	}
	// Verifiers first (PostgREST, then the tenants), then the signer, and a probe of each service after.
	got := h.calls()
	want := "ReloadVerifiers Tenant ReloadSigner"
	if !strings.HasPrefix(got, want) {
		t.Fatalf("order = %q, want it to start with %q", got, want)
	}
	if !strings.Contains(got, "Probe postgrest") || !strings.Contains(got, "Probe gotrue") || strings.Contains(got, "Reconfigure") {
		t.Fatalf("order = %q", got)
	}
	k := h.keys(t, p.Ref)
	if k.Signing.InUse().ID != std || !k.Signing.AsymmetricInUse() || k.InertSecret == "" {
		t.Fatal("the new key is not in use")
	}
	// What the services hold is the new key set: the old HS256 token still verifies in both, and so does a new one.
	for name, got := range map[string]*secrets.ProjectKeys{"postgrest": h.sp.rest, "gotrue": h.sp.auth} {
		if _, err := got.VerifyJWT(legacyToken); err != nil {
			t.Errorf("%s refuses a token signed before the rotation: %v", name, err)
		}
		if _, err := got.VerifyJWT(tokenOf(t, k)); err != nil {
			t.Errorf("%s refuses a token of the new key: %v", name, err)
		}
	}
	// The tenants got the key set; Realtime's and Storage's secret is the legacy one while it is trusted.
	spec := h.tenant.ensured[len(h.tenant.ensured)-1]
	if spec.JWKS == nil || spec.JWTSecret != k.JWTSecret {
		t.Fatalf("tenant = %+v", spec)
	}
	// A rotation is a signer-only change for PostgREST's file, so a second change that leaves the trust alone
	// reloads nothing in the verifiers. Move the old key (the legacy secret) to... it is previously used already;
	// create a standby: the verifiers are not told because a standby that never signed is not trusted.
	h.reset()
	h.tick()
	if _, err := h.e.CreateSigningKey(ctx, p.Ref, CreateSigningKey{Algorithm: secrets.AlgES256}); err != nil {
		t.Fatal(err)
	}
	if got := h.calls(); strings.Contains(got, "ReloadVerifiers") || strings.Contains(got, "ReloadSigner") {
		t.Fatalf("a new standby key reloaded a service: %q", got)
	}
	if h.keys(t, p.Ref).Signing.Standby() == nil {
		t.Fatal("no standby")
	}
}

func TestRevokeLegacySecretRefusesItEverywhere(t *testing.T) {
	h := newSigHarness(t, "legacy")
	ctx := context.Background()
	p := h.create(t)
	if _, err := h.e.MigrateLegacy(ctx, p.Ref); err != nil {
		t.Fatal(err)
	}
	k0 := h.keys(t, p.Ref)
	legacyID, std := k0.Signing.Legacy().ID, k0.Signing.Standby().ID
	legacyToken := tokenOf(t, k0)
	h.tick()
	if _, err := h.e.SetSigningKeyStatus(ctx, p.Ref, std, secrets.SigningInUse); err != nil {
		t.Fatal(err)
	}
	// The legacy secret verifies until it is revoked, and the revoke needs the legacy API keys off first.
	h.tick()
	var c *SigningKeyConflict
	if _, err := h.e.SetSigningKeyStatus(ctx, p.Ref, legacyID, secrets.SigningRevoked); !errors.As(err, &c) || !strings.Contains(err.Error(), "Disable the legacy anon and service_role API keys") {
		t.Fatalf("revoke with the legacy keys on: %v", err)
	}
	h.disableLegacyKeys(t, p.Ref)
	h.reset()
	h.tick()
	if _, err := h.e.SetSigningKeyStatus(ctx, p.Ref, legacyID, secrets.SigningRevoked); err != nil {
		t.Fatal(err)
	}
	k := h.keys(t, p.Ref)
	if k.Signing.LegacyTrusted() || k.EffectiveSecret() == k.JWTSecret || k.EffectiveSecret() != k.InertSecret {
		t.Fatal("after the revoke the services must get the inert secret")
	}
	for name, got := range map[string]*secrets.ProjectKeys{"postgrest": h.sp.rest, "gotrue": h.sp.auth} {
		if _, err := got.VerifyJWT(legacyToken); err == nil {
			t.Errorf("%s still accepts a token signed with the revoked legacy secret", name)
		}
		if _, err := got.VerifyJWT(tokenOf(t, k)); err != nil {
			t.Errorf("%s refuses a token of the key in use: %v", name, err)
		}
	}
	spec := h.tenant.ensured[len(h.tenant.ensured)-1]
	if spec.JWTSecret != k.InertSecret || strings.Contains(string(spec.JWKS), `"oct"`) {
		t.Fatalf("the tenants still carry the legacy secret: %+v", spec)
	}
	// The secret of a project whose legacy secret is revoked cannot be changed by the old calls.
	if _, err := h.e.SetJWTSecret(ctx, p.Ref, hostedSecret); !errors.Is(err, ErrInvalidState) || !strings.Contains(err.Error(), "is revoked") {
		t.Fatalf("SetJWTSecret after the revoke: %v", err)
	}
	if _, err := h.e.RotateKeys(ctx, p.Ref); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("RotateKeys after the migration: %v", err)
	}
	// Un-revoking brings the trust back, with the real secret.
	h.tick()
	if _, err := h.e.SetSigningKeyStatus(ctx, p.Ref, legacyID, secrets.SigningStandby); err != nil {
		t.Fatal(err)
	}
	k = h.keys(t, p.Ref)
	if !k.Signing.LegacyTrusted() || k.EffectiveSecret() != k.JWTSecret {
		t.Fatal("un-revoking did not restore the legacy secret")
	}
	if _, err := h.sp.rest.VerifyJWT(legacyToken); err != nil {
		t.Errorf("postgrest refuses the legacy token after the un-revoke: %v", err)
	}
	// Delete: only a revoked key; the private half leaves the registry.
	if _, err := h.e.DeleteSigningKey(ctx, p.Ref, legacyID); err == nil {
		t.Fatal("the legacy key was deleted")
	}
}

func TestRevokedKeyIsRefusedAndDeletedForGood(t *testing.T) {
	h := newSigHarness(t, "es256")
	ctx := context.Background()
	p := h.create(t)
	first := h.keys(t, p.Ref).Signing.InUse().ID
	oldToken := tokenOf(t, h.keys(t, p.Ref))
	h.tick()
	nx, err := h.e.CreateSigningKey(ctx, p.Ref, CreateSigningKey{Algorithm: secrets.AlgRS256, Status: secrets.SigningInUse})
	if err != nil {
		t.Fatal(err)
	}
	// The first key is previously used; it still verifies.
	for _, svc := range []*secrets.ProjectKeys{h.sp.rest, h.sp.auth} {
		if _, err := svc.VerifyJWT(oldToken); err != nil {
			t.Fatalf("the previously used key's token: %v", err)
		}
	}
	h.reset()
	h.tick()
	if _, err := h.e.SetSigningKeyStatus(ctx, p.Ref, first, secrets.SigningRevoked); err != nil {
		t.Fatal(err)
	}
	for name, svc := range map[string]*secrets.ProjectKeys{"postgrest": h.sp.rest, "gotrue": h.sp.auth} {
		if _, err := svc.VerifyJWT(oldToken); err == nil {
			t.Errorf("%s still accepts the revoked key", name)
		}
	}
	// Probes asked each service about the revoked key.
	if !strings.Contains(h.calls(), "Probe postgrest") {
		t.Fatalf("calls = %q", h.calls())
	}
	h.reset()
	h.tick()
	if _, err := h.e.DeleteSigningKey(ctx, p.Ref, first); err != nil {
		t.Fatal(err)
	}
	if got := h.calls(); got != "" {
		t.Fatalf("deleting a revoked key touched a service: %q", got)
	}
	if _, has := h.keys(t, p.Ref).Signing.Record(first); has {
		t.Fatal("the deleted key is still stored")
	}
	sealed, _ := h.reg.GetSecrets(ctx, p.Ref)
	if _, has := sealed[secrets.SigningSecretName(first)]; has {
		t.Fatal("the row of the deleted key is still in the registry")
	}
	if h.keys(t, p.Ref).Signing.InUse().ID != nx.ID {
		t.Fatal("the key in use changed")
	}
}

func TestFailedApplyPutsThePreviousKeysBack(t *testing.T) {
	for _, failAt := range []string{"signer", "verifiers"} {
		h := newSigHarness(t, "legacy")
		ctx := context.Background()
		p := h.create(t)
		if _, err := h.e.MigrateLegacy(ctx, p.Ref); err != nil {
			t.Fatal(err)
		}
		before := h.keys(t, p.Ref)
		std := before.Signing.Standby().ID
		h.sp.failAt = failAt
		h.reset()
		h.tick()
		_, err := h.e.SetSigningKeyStatus(ctx, p.Ref, std, secrets.SigningInUse)
		var se *SigningKeysError
		if !errors.As(err, &se) || se.NotRestored || se.Step != KeyStepRestart {
			t.Fatalf("%s: err = %v", failAt, err)
		}
		after := h.keys(t, p.Ref)
		if after.Fingerprint() != before.Fingerprint() || after.Signing.InUse().ID != before.Signing.InUse().ID || after.Signing.Standby() == nil {
			t.Fatalf("%s: the previous keys were not restored in the registry", failAt)
		}
		// The services were told the previous keys again (the verifiers first, then the signer when it had changed).
		if h.sp.rest.Fingerprint() != before.Fingerprint() && failAt == "signer" {
			t.Errorf("%s: postgrest still holds the new keys", failAt)
		}
		if h.sp.auth.Signing.AsymmetricInUse() {
			t.Errorf("%s: gotrue signs with the new key", failAt)
		}
		evs, _ := h.reg.ListEvents(ctx, p.Ref, 3)
		if evs[0].Kind != "project.signing_keys_failed" {
			t.Errorf("%s: latest event = %s", failAt, evs[0].Kind)
		}
		// The old Keys value of the caller was not touched by the failed plan.
		if before.Signing.InUse().ID != after.Signing.InUse().ID {
			t.Errorf("%s: the stored set changed", failAt)
		}
	}
}

func TestPausedProjectOnlyStoresTheKeys(t *testing.T) {
	h := newSigHarness(t, "es256")
	ctx := context.Background()
	p := h.create(t)
	if err := h.e.Pause(ctx, p.Ref); err != nil {
		t.Fatal(err)
	}
	h.reset()
	h.tick()
	if _, err := h.e.CreateSigningKey(ctx, p.Ref, CreateSigningKey{Algorithm: secrets.AlgES256}); err != nil {
		t.Fatal(err)
	}
	std := h.keys(t, p.Ref).Signing.Standby().ID
	h.tick()
	if _, err := h.e.SetSigningKeyStatus(ctx, p.Ref, std, secrets.SigningInUse); err != nil {
		t.Fatal(err)
	}
	if got := h.calls(); got != "" {
		t.Fatalf("a paused project's services were touched: %q", got)
	}
	if h.keys(t, p.Ref).Signing.InUse().ID != std {
		t.Fatal("the change was not stored")
	}
}

func TestCooldownAndRefusals(t *testing.T) {
	h := newSigHarness(t, "legacy")
	ctx := context.Background()
	h.cfg.Auth.SigningKeyCooldown = "5m"
	p := h.create(t)
	if _, err := h.e.MigrateLegacy(ctx, p.Ref); err != nil {
		t.Fatal(err)
	}
	// The migration does not start the clock: the rotation that follows is allowed at once.
	std := h.keys(t, p.Ref).Signing.Standby().ID
	if _, err := h.e.SetSigningKeyStatus(ctx, p.Ref, std, secrets.SigningInUse); err != nil {
		t.Fatalf("rotation right after the migration: %v", err)
	}
	h.now = h.now.Add(time.Minute)
	var th *SigningKeyThrottled
	_, err := h.e.CreateSigningKey(ctx, p.Ref, CreateSigningKey{Algorithm: secrets.AlgES256})
	if !errors.As(err, &th) || !strings.HasPrefix(err.Error(), "Please wait until ") || !strings.HasSuffix(err.Error(), " before attempting this request again.") {
		t.Fatalf("a change within the cooldown: %v", err)
	}
	if got := th.Until.Sub(h.now); got != 4*time.Minute {
		t.Fatalf("until = %s from now", got)
	}
	h.now = h.now.Add(5 * time.Minute)
	if _, err := h.e.CreateSigningKey(ctx, p.Ref, CreateSigningKey{Algorithm: secrets.AlgES256}); err != nil {
		t.Fatalf("after the cooldown: %v", err)
	}
	// Refusals of the model arrive as this package's errors.
	h.cfg.Auth.SigningKeyCooldown = "0"
	var inv *SigningKeyInvalid
	if _, err := h.e.CreateSigningKey(ctx, p.Ref, CreateSigningKey{Algorithm: secrets.AlgEdDSA}); !errors.As(err, &inv) || !strings.Contains(err.Error(), "EdDSA signing keys are not available yet.") {
		t.Fatalf("EdDSA: %v", err)
	}
	if _, err := h.e.CreateSigningKey(ctx, p.Ref, CreateSigningKey{Algorithm: secrets.AlgES256}); !errors.As(err, &c409) {
		t.Fatalf("a second standby: %v", err)
	}
	if _, err := h.e.SetSigningKeyStatus(ctx, p.Ref, secrets.NewUUID(), secrets.SigningStandby); !errors.Is(err, ErrSigningKeyNotFound) {
		t.Fatalf("unknown key: %v", err)
	}
	if _, err := h.e.SetSigningKeyStatus(ctx, config.SystemRef, secrets.NewUUID(), secrets.SigningStandby); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("the system project: %v", err)
	}
	// A project in legacy mode has no keys to add to.
	l := newSigHarness(t, "legacy")
	lp := l.create(t)
	if _, err := l.e.CreateSigningKey(ctx, lp.Ref, CreateSigningKey{Algorithm: secrets.AlgES256}); !errors.As(err, &c409) || !strings.Contains(err.Error(), "Migrate the legacy JWT secret") {
		t.Fatalf("create in legacy mode: %v", err)
	}
}

var c409 *SigningKeyConflict

func TestImportedKeyAndWiderPlanes(t *testing.T) {
	h := newSigHarness(t, "legacy")
	ctx := context.Background()
	p := h.create(t)
	if _, err := h.e.MigrateLegacy(ctx, p.Ref); err != nil {
		t.Fatal(err)
	}
	gen, _ := secrets.GenerateSigningKey(p.Ref, secrets.AlgES256, h.now)
	h.tick()
	rec, err := h.e.CreateSigningKey(ctx, p.Ref, CreateSigningKey{Algorithm: secrets.AlgES256, PrivateJWK: gen.PrivateJWK, Status: secrets.SigningInUse})
	if err != nil {
		t.Fatal(err)
	}
	if rec.ID != gen.ID {
		t.Fatalf("the imported key's own kid is not kept: %s vs %s", rec.ID, gen.ID)
	}
	if h.keys(t, p.Ref).Signing.InUse().ID != gen.ID {
		t.Fatal("the imported key is not in use")
	}
	// A plane that cannot signal (a project homed on another node) is driven with Reconfigure, and is not probed.
	h2 := newSigHarness(t, "es256")
	p2 := h2.create(t)
	h2.sp.noSignal = true
	h2.reset()
	h2.tick()
	if _, err := h2.e.CreateSigningKey(ctx, p2.Ref, CreateSigningKey{Algorithm: secrets.AlgES256, Status: secrets.SigningInUse}); err != nil {
		t.Fatal(err)
	}
	if got := h2.calls(); !strings.Contains(got, "Reconfigure") || strings.Contains(got, "Probe") || strings.Count(got, "Reconfigure") != 1 {
		t.Fatalf("calls = %q", got)
	}
}

func TestTrustedPublicKeyVerifiesAndNeverSigns(t *testing.T) {
	h := newSigHarness(t, "legacy")
	ctx := context.Background()
	p := h.create(t)
	if _, err := h.e.MigrateLegacy(ctx, p.Ref); err != nil {
		t.Fatal(err)
	}
	hosted, _ := secrets.GenerateSigningKey(p.Ref, secrets.AlgES256, h.now)
	h.tick()
	rec, err := h.e.AddTrustedSigningKey(ctx, p.Ref, hosted.PublicJWK)
	if err != nil {
		t.Fatal(err)
	}
	if !rec.PublicOnly || rec.Status != secrets.SigningPreviouslyUsed {
		t.Fatalf("trusted key = %v", rec)
	}
	k := h.keys(t, p.Ref)
	if !k.Signing.NeedsKeySet() || h.sp.rest.Fingerprint() != k.Fingerprint() {
		t.Fatal("a trusted key must reach the verifiers")
	}
	// A token the hosted project signed verifies at the services; the legacy secret still signs here.
	hk, err := secrets.NewSigningSetFor(p.Ref, hosted, h.now)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := hk.Sign(probeClaims(p.Ref, h.now), k.JWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	for name, svc := range map[string]*secrets.ProjectKeys{"postgrest": h.sp.rest, "gotrue": h.sp.auth} {
		if _, err := svc.VerifyJWT(tok); err != nil {
			t.Errorf("%s refuses a token of the hosted key: %v", name, err)
		}
	}
	if k.Signing.InUse().PublicOnly {
		t.Fatal("a public-only key is in use")
	}
}

// routedSigPlane is a sigPlane that routes by home, as the leader's placement router does.
type routedSigPlane struct{ *sigPlane }

func (routedSigPlane) RoutesByHome() {}

// The leader migrates the projects homed on a follower too, through the plane that routes by home; an
// Engine that cannot reach them (no router) leaves them to their own node, and a read-only follower
// migrates nothing.
func TestAutoMigrateReachesProjectsHomedOnAFollower(t *testing.T) {
	ctx := context.Background()
	h := newSigHarness(t, "legacy")
	a, b := h.create(t), h.create(t)
	n2 := &registry.Node{Name: "second", State: registry.NodeActive}
	if err := h.reg.CreateNode(ctx, n2); err != nil {
		t.Fatal(err)
	}
	cl, err := h.reg.GetCluster(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.reg.SetProjectNode(ctx, b.Ref, n2.ID, cl.Epoch); err != nil {
		t.Fatal(err)
	}
	h.e.opts.NodeID = "n1"

	if errs := h.e.AutoMigrateSigningKeys(ctx); len(errs) != 0 {
		t.Fatal(errs)
	}
	if !h.keys(t, a.Ref).Signing.Migrated() || h.keys(t, b.Ref).Signing.Migrated() {
		t.Fatal("without a router only the project homed here is migrated")
	}
	h.e.SetPlane(routedSigPlane{h.sp})
	h.e.opts.ReadOnly = true
	if errs := h.e.AutoMigrateSigningKeys(ctx); len(errs) != 0 || h.keys(t, b.Ref).Signing.Migrated() {
		t.Fatalf("a read-only follower migrated a project: %v", errs)
	}
	h.e.opts.ReadOnly = false
	if errs := h.e.AutoMigrateSigningKeys(ctx); len(errs) != 0 {
		t.Fatal(errs)
	}
	if !h.keys(t, b.Ref).Signing.Migrated() {
		t.Fatal("the leader did not migrate the project homed on a follower")
	}
}

// An imported HS256 key is probed like the others: GoTrue reloads its keys about a second after the signal, so the
// change must not answer before a token of the new key is accepted.
func TestImportedHS256KeyIsProbed(t *testing.T) {
	h := newSigHarness(t, "legacy")
	ctx := context.Background()
	p := h.create(t)
	if _, err := h.e.MigrateLegacy(ctx, p.Ref); err != nil {
		t.Fatal(err)
	}
	gen, err := secrets.GenerateSigningKey(p.Ref, secrets.AlgHS256, h.now)
	if err != nil {
		t.Fatal(err)
	}
	h.tick()
	h.reset()
	if _, err := h.e.CreateSigningKey(ctx, p.Ref, CreateSigningKey{Algorithm: secrets.AlgHS256, PrivateJWK: gen.PrivateJWK, Status: secrets.SigningInUse}); err != nil {
		t.Fatal(err)
	}
	if got := h.calls(); !strings.Contains(got, "Probe") {
		t.Fatalf("an imported HS256 key in use was not probed: %q", got)
	}
	if h.keys(t, p.Ref).Signing.InUse().ID != gen.ID {
		t.Fatal("the imported key is not in use")
	}
}
