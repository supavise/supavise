package lifecycle

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/registry"
	"github.com/supavise/supavise/internal/secrets"
	"github.com/supavise/supavise/internal/units"
)

// sigSup is a supervisor that can signal: recSup plus Signal.
type sigSup struct {
	*recSup
	signals []string
}

func (s *sigSup) Signal(_ context.Context, unit string, sig syscall.Signal) error {
	s.signals = append(s.signals, unit+" "+sig.String())
	return nil
}

type okTransport struct{ status int }

func (o okTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: o.status, Body: http.NoBody, Request: r, Header: http.Header{}}, nil
}

func signingKeysOf(t *testing.T, ref, mode string) *secrets.ProjectKeys {
	t.Helper()
	k := testKeys(t, ref)
	switch mode {
	case "legacy":
	case "migrated": // the legacy secret in use, a standby that never signed
		p, err := secrets.MigrateLegacy(ref, secrets.AlgES256, testNow)
		if err != nil {
			t.Fatal(err)
		}
		k.Signing = p.Set
	case "rotated":
		p, err := secrets.MigrateLegacy(ref, secrets.AlgES256, testNow)
		if err != nil {
			t.Fatal(err)
		}
		r, err := p.Set.Transition(p.Set.Standby().ID, secrets.SigningInUse, secrets.TransitionOpts{Now: testNow})
		if err != nil {
			t.Fatal(err)
		}
		k.Signing, k.InertSecret = r.Set, secrets.NewInertSecret()
	}
	return k
}

func specsOf(t *testing.T, pl *PostgresPlane, p *registry.Project, k *secrets.ProjectKeys) (auth, rest units.Spec) {
	t.Helper()
	specs, err := pl.apiSpecs(context.Background(), p, k)
	if err != nil || len(specs) != 2 {
		t.Fatalf("apiSpecs: %v %d", err, len(specs))
	}
	return specs[0], specs[1]
}

// A migrated project that still signs with the legacy secret renders exactly as a legacy project: no key
// file, no new variable, the same launcher. That is what keeps an upgrade from restarting a unit and a
// rollback of the binary from finding units it does not understand.
func TestMigratedProjectOnTheLegacySecretRendersAsLegacy(t *testing.T) {
	pl, cfg := testPlane(t)
	p := testProject(cfg, "abcdefghijklmnopqrst", 2)
	legacy := signingKeysOf(t, p.Ref, "legacy")
	migrated := *legacy
	migrated.Signing = signingKeysOf(t, p.Ref, "migrated").Signing
	la, lr := specsOf(t, pl, p, legacy)
	ma, mr := specsOf(t, pl, p, &migrated)
	for name, pair := range map[string][2]units.Spec{"gotrue": {la, ma}, "postgrest": {lr, mr}} {
		a, _ := json.Marshal(pair[0])
		b, _ := json.Marshal(pair[1])
		if string(a) != string(b) {
			t.Errorf("%s renders differently for a migrated project on the legacy secret:\n%s\n%s", name, a, b)
		}
	}
	for _, f := range []string{pl.verifierPath(p.Ref), pl.goTrueKeyPath(p.Ref)} {
		if _, err := os.Stat(f); err == nil {
			t.Errorf("%s was written for a project that verifies with the legacy secret", f)
		}
	}
}

func TestKeySetRendering(t *testing.T) {
	pl, cfg := testPlane(t)
	p := testProject(cfg, "abcdefghijklmnopqrst", 2)
	k := signingKeysOf(t, p.Ref, "rotated")
	auth, rest := specsOf(t, pl, p, k)

	// GoTrue reads its keys from a directory it reloads; its own environment holds the inert secret and no key.
	dir := filepath.Dir(pl.goTrueKeyPath(p.Ref))
	if got := strings.Join(auth.Exec, " "); got != "bin/auth serve --config-dir "+dir {
		t.Errorf("gotrue launcher = %q", got)
	}
	if auth.Env["GOTRUE_JWT_SECRET"] != k.InertSecret || auth.Env["GOTRUE_RELOADING_SIGNAL_ENABLED"] != "true" ||
		auth.Env["GOTRUE_RELOADING_NOTIFY_ENABLED"] != "false" || auth.Env["GOTRUE_RELOADING_GRACE_PERIOD_INTERVAL"] != "1s" ||
		auth.Env["GOTRUE_RELOADING_SIGNAL_NUMBER"] == "" {
		t.Errorf("gotrue env = %v", auth.Env)
	}
	for name := range auth.Env {
		if name == "GOTRUE_JWT_KEYS" || name == "GOTRUE_JWT_VALID_METHODS" {
			t.Errorf("%s is in the unit's environment, where it could not change without a restart", name)
		}
	}
	b, err := os.ReadFile(pl.goTrueKeyPath(p.Ref))
	if err != nil {
		t.Fatal(err)
	}
	var vars map[string]string
	if err := json.Unmarshal(b, &vars); err != nil {
		t.Fatalf("the key file is not a flat JSON map: %v", err)
	}
	wantKeys, _ := k.Signing.GoTrueKeysJSON(k.JWTSecret)
	if vars["GOTRUE_JWT_KEYS"] != wantKeys || vars["GOTRUE_JWT_SECRET"] != k.JWTSecret || vars["GOTRUE_JWT_VALID_METHODS"] != "ES256,HS256" {
		t.Errorf("key file = %v", vars)
	}
	if fi, _ := os.Stat(pl.goTrueKeyPath(p.Ref)); fi.Mode().Perm() != 0o600 {
		t.Errorf("the key file's mode is %v", fi.Mode().Perm())
	}
	// PostgREST reads the key set from a file; the SQL settings carry the secret in force.
	if rest.Env["PGRST_JWT_SECRET"] != "@"+pl.verifierPath(p.Ref) || rest.Env["PGRST_APP_SETTINGS_JWT_SECRET"] != k.JWTSecret {
		t.Errorf("postgrest env = %v", rest.Env)
	}
	jb, _ := os.ReadFile(pl.verifierPath(p.Ref))
	wantJWKS, _ := k.Signing.VerifierJWKS(k.JWTSecret, secrets.TargetPostgREST)
	if string(jb) != string(wantJWKS) {
		t.Errorf("jwks.json = %s", jb)
	}
	if fi, _ := os.Stat(pl.verifierPath(p.Ref)); fi.Mode().Perm() != 0o600 {
		t.Errorf("jwks.json mode is %v", fi.Mode().Perm())
	}
	// The key never appears in a unit's environment file, which systemd shows to every process of the uid.
	env, _ := units.FormatEnv(auth.Env)
	if strings.Contains(string(env), `"d"`) || strings.Contains(string(env), k.JWTSecret) {
		t.Error("GoTrue's environment holds key material")
	}
	// After the revoke the files carry the inert secret and no legacy key.
	rv, err := k.Signing.Transition(k.Signing.Legacy().ID, secrets.SigningRevoked, secrets.TransitionOpts{Now: testNow, LegacyDisabled: true})
	if err != nil {
		t.Fatal(err)
	}
	k2 := *k
	k2.Signing = rv.Set
	_, rest2 := specsOf(t, pl, p, &k2)
	jb, _ = os.ReadFile(pl.verifierPath(p.Ref))
	if strings.Contains(string(jb), `"oct"`) || rest2.Env["PGRST_APP_SETTINGS_JWT_SECRET"] != k.InertSecret {
		t.Errorf("after the revoke: %s %v", jb, rest2.Env["PGRST_APP_SETTINGS_JWT_SECRET"])
	}
	// Back to a legacy render removes the files (a key must not be left behind).
	specsOf(t, pl, p, signingKeysOf(t, p.Ref, "legacy"))
	for _, f := range []string{pl.verifierPath(p.Ref), pl.goTrueKeyPath(p.Ref)} {
		if _, err := os.Stat(f); err == nil {
			t.Errorf("%s was left behind", f)
		}
	}
}

func signalPlane(t *testing.T, state units.State, changed bool) (*PostgresPlane, *sigSup, *registry.Project, *config.Config) {
	t.Helper()
	cfg := config.Default()
	cfg.StateDir = shortTempDir(t)
	cfg.Domain = "example.test"
	cfg.BinPath = "/usr/local/bin/supavise"
	sup := &sigSup{recSup: &recSup{state: state, changed: changed}}
	pl := NewPostgresPlane(cfg, sup, fakeArts{}, registry.NewMemory(), PlaneOptions{ServiceReadyTimeout: time.Second})
	pl.http = &http.Client{Transport: okTransport{200}}
	return pl, sup, testProject(cfg, "abcdefghijklmnopqrst", 2), cfg
}

// A change of the key set alone is a signal; a change of the unit is a restart.
func TestReloadVerifiers(t *testing.T) {
	ctx := context.Background()
	k := signingKeysOf(t, "abcdefghijklmnopqrst", "rotated")

	// The unit did not change (it already reads the file): the new set is written and PostgREST gets SIGUSR2.
	pl, sup, p, _ := signalPlane(t, units.StateActive, false)
	if err := pl.ReloadVerifiers(ctx, p, k); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sup.calls, " "); got != "render" || len(sup.signals) != 1 || !strings.HasSuffix(sup.signals[0], syscall.SIGUSR2.String()) || !strings.HasPrefix(sup.signals[0], "supavise-postgrest@") {
		t.Fatalf("calls %q signals %v", got, sup.signals)
	}
	// The same keys again: the file is the same, nothing is signalled.
	sup.signals, sup.calls = nil, nil
	if err := pl.ReloadVerifiers(ctx, p, k); err != nil || len(sup.signals) != 0 {
		t.Fatalf("an unchanged key set was signalled: %v %v", err, sup.signals)
	}
	// The unit changed (the first conversion from a plain secret): a restart, and no signal.
	pl, sup, p, _ = signalPlane(t, units.StateActive, true)
	if err := pl.ReloadVerifiers(ctx, p, k); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sup.calls, " "); got != "render stop start" || len(sup.signals) != 0 {
		t.Fatalf("calls %q signals %v", got, sup.signals)
	}
	// A unit that is not running is started with the new file.
	pl, sup, p, _ = signalPlane(t, units.StateInactive, false)
	if err := pl.ReloadVerifiers(ctx, p, k); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sup.calls, " "); got != "render stop start" || len(sup.signals) != 0 {
		t.Fatalf("calls %q signals %v", got, sup.signals)
	}
}

func TestReloadSigner(t *testing.T) {
	ctx := context.Background()
	k := signingKeysOf(t, "abcdefghijklmnopqrst", "rotated")
	pl, sup, p, _ := signalPlane(t, units.StateActive, false)
	if err := pl.ReloadSigner(ctx, p, k); err != nil {
		t.Fatal(err)
	}
	if len(sup.signals) != 1 || !strings.HasPrefix(sup.signals[0], "supavise-gotrue@") || !strings.HasSuffix(sup.signals[0], reloadSignal.String()) || strings.Contains(strings.Join(sup.calls, " "), "stop") {
		t.Fatalf("calls %q signals %v", sup.calls, sup.signals)
	}
	// The first rotation changes GoTrue's launcher: a restart.
	pl, sup, p, _ = signalPlane(t, units.StateActive, true)
	if err := pl.ReloadSigner(ctx, p, k); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sup.calls, " "); got != "render stop start" || len(sup.signals) != 0 {
		t.Fatalf("calls %q signals %v", got, sup.signals)
	}
	// Leaving the key set (a legacy render) is a restart even when the supervisor says nothing changed.
	pl, sup, p, _ = signalPlane(t, units.StateActive, false)
	if err := pl.ReloadSigner(ctx, p, signingKeysOf(t, p.Ref, "legacy")); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sup.calls, " "); got != "render stop start" || len(sup.signals) != 0 {
		t.Fatalf("calls %q signals %v", got, sup.signals)
	}
}

func TestProbeJWT(t *testing.T) {
	pl, _, p, cfg := signalPlane(t, units.StateActive, false)
	var urls []string
	var auths []string
	pl.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		urls = append(urls, r.URL.String())
		auths = append(auths, r.Header.Get("Authorization"))
		return &http.Response{StatusCode: 401, Body: http.NoBody, Request: r}, nil
	})}
	for _, svc := range []string{config.SvcPostgREST, config.SvcGoTrue} {
		st, err := pl.ProbeJWT(context.Background(), p, svc, "tok")
		if err != nil || st != 401 {
			t.Fatalf("%s: %d %v", svc, st, err)
		}
	}
	ports := cfg.PortsFor(p.Ref, p.Seq)
	if urls[0] != "http://127.0.0.1:"+itoa(ports.PostgREST)+"/" || urls[1] != "http://127.0.0.1:"+itoa(ports.GoTrue)+"/admin/users?per_page=1" || auths[0] != "Bearer tok" {
		t.Fatalf("urls %v auths %v", urls, auths)
	}
	if _, err := pl.ProbeJWT(context.Background(), p, config.SvcStorage, "tok"); err == nil {
		t.Fatal("a probe of Storage")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func itoa(n int) string { return strconv.Itoa(n) }

// A replica's node takes a change of the key set the same way: the file is rewritten and the running
// PostgREST gets SIGUSR2; a unit that is not running only starts on the new file.
func TestStartReplicaAPITakesAChangedKeySet(t *testing.T) {
	ctx := context.Background()
	pl, sup, p, _ := signalPlane(t, units.StateActive, false)
	id := registry.ReplicaIdentifier(p.Ref, "us-east-1", "abc123")
	target := ReplicaTarget{Identifier: id, Project: p, Keys: signingKeysOf(t, p.Ref, "rotated")}
	if err := pl.StartReplicaAPI(ctx, target); err != nil {
		t.Fatal(err)
	}
	if len(sup.signals) != 1 || !strings.HasSuffix(sup.signals[0], syscall.SIGUSR2.String()) {
		t.Fatalf("a changed key file did not reload the replica's PostgREST: %v %v", sup.calls, sup.signals)
	}
	// The same keys again change nothing.
	sup.signals, sup.calls = nil, nil
	if err := pl.StartReplicaAPI(ctx, target); err != nil || len(sup.signals) != 0 {
		t.Fatalf("signals %v err %v", sup.signals, err)
	}
	// A project that leaves the key set removes the file and the unit's secret changes, which the supervisor reports as a change.
	pl, sup, p, _ = signalPlane(t, units.StateInactive, false)
	target = ReplicaTarget{Identifier: registry.ReplicaIdentifier(p.Ref, "us-east-1", "abc123"), Project: p, Keys: signingKeysOf(t, p.Ref, "rotated")}
	if err := pl.StartReplicaAPI(ctx, target); err != nil || len(sup.signals) != 0 {
		t.Fatalf("a stopped replica was signalled: %v %v", sup.signals, err)
	}
}
