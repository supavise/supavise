package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/registry"
	"github.com/supavise/supavise/internal/secrets"
	"github.com/supavise/supavise/internal/units"
)

// How the services get a key set (design: JWT signing keys).
//
// A project that verifies with a key set (secrets.SigningSet.NeedsKeySet) renders differently from a
// legacy project; every other project renders exactly as it always did, which is what keeps an upgrade
// from restarting anything and a rollback of the binary from finding units it does not understand.
//
//   - PostgREST: PGRST_JWT_SECRET is "@<service dir>/jwks.json", a file of mode 0600 that holds the key
//     set. A change of the set rewrites the file and sends SIGUSR2 (PostgREST reads it again, spike S2:
//     about 30 ms, no request fails); only the first conversion from a plain secret, and a change of the
//     secret the SQL settings carry, restart the unit.
//   - GoTrue: the launcher is `auth serve --config-dir <service dir>/config`, which reads
//     GOTRUE_JWT_KEYS, GOTRUE_JWT_SECRET and GOTRUE_JWT_VALID_METHODS from a file of that directory and
//     again on SIGUSR1 (spike S4: the new signer is in force after the grace period, 1 s here, with no
//     failed request and no restart). The unit's own environment keeps the inert secret as the secret
//     so that it never changes, and `auth migrate`, which reads only the environment, starts.
const (
	// verifierFile is PostgREST's key file in its service directory.
	verifierFile = "jwks.json"
	// goTrueKeyDir is GoTrue's configuration directory in its service directory, and goTrueKeyFile the
	// file in it that holds the keys. A .json file of the directory is a flat map of variables; the loader
	// takes it over the environment.
	goTrueKeyDir  = "config"
	goTrueKeyFile = "10-jwt.json"
	// goTrueGrace is how long GoTrue lets requests that began under the old keys finish before the new
	// ones apply (its default is 5 s).
	goTrueGrace = "1s"
)

func (pl *PostgresPlane) verifierPath(ref string) string {
	return filepath.Join(pl.cfg.Paths().ProjectService(ref, config.SvcPostgREST), verifierFile)
}

func (pl *PostgresPlane) goTrueKeyPath(ref string) string {
	return filepath.Join(pl.cfg.Paths().ProjectService(ref, config.SvcGoTrue), goTrueKeyDir, goTrueKeyFile)
}

// writeKeyFile writes b to path (mode 0600, atomically) when it differs, and removes the file when b is
// nil. It reports whether the file changed.
func writeKeyFile(path string, b []byte) (bool, error) {
	if b == nil {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return false, err
	}
	return writeFile(path, b, 0o600)
}

// syncVerifierFile makes PostgREST's key file what keys say: the key set, or no file for a project that
// does not verify with one. It reports whether the file changed.
func (pl *PostgresPlane) syncVerifierFile(ref string, keys *secrets.ProjectKeys) (bool, error) {
	if keys.SigningErr != nil {
		return false, fmt.Errorf("lifecycle: signing keys of %s are unreadable: %w", ref, keys.SigningErr)
	}
	if !keys.Signing.NeedsKeySet() {
		return writeKeyFile(pl.verifierPath(ref), nil)
	}
	b, err := keys.Signing.VerifierJWKS(keys.JWTSecret, secrets.TargetPostgREST)
	if err != nil {
		return false, err
	}
	return writeKeyFile(pl.verifierPath(ref), b)
}

// goTrueKeyVars is what GoTrue reads from its configuration directory.
func goTrueKeyVars(keys *secrets.ProjectKeys) ([]byte, error) {
	kj, err := keys.Signing.GoTrueKeysJSON(keys.JWTSecret)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]string{
		"GOTRUE_JWT_KEYS":          kj,
		"GOTRUE_JWT_SECRET":        keys.EffectiveSecret(),
		"GOTRUE_JWT_VALID_METHODS": keys.Signing.GoTrueValidMethods(),
	})
}

// syncGoTrueKeyFile is syncVerifierFile for GoTrue's configuration directory.
func (pl *PostgresPlane) syncGoTrueKeyFile(ref string, keys *secrets.ProjectKeys) (bool, error) {
	if keys.SigningErr != nil {
		return false, fmt.Errorf("lifecycle: signing keys of %s are unreadable: %w", ref, keys.SigningErr)
	}
	if !keys.Signing.NeedsKeySet() {
		return writeKeyFile(pl.goTrueKeyPath(ref), nil)
	}
	b, err := goTrueKeyVars(keys)
	if err != nil {
		return false, err
	}
	return writeKeyFile(pl.goTrueKeyPath(ref), b)
}

// reloadSignal is the signal GoTrue reloads its configuration on. GoTrue's default signal number is 10,
// SIGUSR1 on Linux and a different signal elsewhere, so the number is always set.
var reloadSignal = syscall.SIGUSR1

// keyedGoTrue changes the GoTrue unit of a project that verifies with a key set: it reads the keys from
// its configuration directory and reloads them on a signal. A project that does not is left as it was.
func (pl *PostgresPlane) keyedGoTrue(p *registry.Project, keys *secrets.ProjectKeys, auth *units.Spec) error {
	if keys.SigningErr != nil {
		return fmt.Errorf("lifecycle: signing keys of %s are unreadable: %w", p.Ref, keys.SigningErr)
	}
	if !keys.Signing.NeedsKeySet() {
		_, err := pl.syncGoTrueKeyFile(p.Ref, keys) // removes the file of a project that left the key set
		return err
	}
	if keys.InertSecret == "" {
		return fmt.Errorf("lifecycle: %s verifies with a key set and has no inert secret stored", p.Ref)
	}
	if _, err := pl.syncGoTrueKeyFile(p.Ref, keys); err != nil {
		return err
	}
	dir := filepath.Dir(pl.goTrueKeyPath(p.Ref))
	auth.Exec = []string{units.StandardExec(config.SvcGoTrue)[0], "serve", "--config-dir", dir}
	// The unit's secret never changes (it is not what verifies); the directory's file carries the one in force.
	auth.Env["GOTRUE_JWT_SECRET"] = keys.InertSecret
	auth.Env["GOTRUE_RELOADING_SIGNAL_ENABLED"] = "true"
	auth.Env["GOTRUE_RELOADING_SIGNAL_NUMBER"] = strconv.Itoa(int(reloadSignal))
	auth.Env["GOTRUE_RELOADING_NOTIFY_ENABLED"] = "false"
	auth.Env["GOTRUE_RELOADING_GRACE_PERIOD_INTERVAL"] = goTrueGrace
	return nil
}

// keyedPostgREST points the PostgREST unit of a project that verifies with a key set at its key file.
func (pl *PostgresPlane) keyedPostgREST(p *registry.Project, keys *secrets.ProjectKeys, rest *units.Spec) error {
	if keys.SigningErr != nil {
		return fmt.Errorf("lifecycle: signing keys of %s are unreadable: %w", p.Ref, keys.SigningErr)
	}
	if _, err := pl.syncVerifierFile(p.Ref, keys); err != nil {
		return err
	}
	if keys.Signing.NeedsKeySet() {
		rest.Env["PGRST_JWT_SECRET"] = "@" + pl.verifierPath(p.Ref)
	}
	return nil
}

// canSignal reports whether the supervisor can send a signal to a unit.
func (pl *PostgresPlane) canSignal() (units.Reloader, bool) {
	r, ok := pl.sup.(units.Reloader)
	return r, ok
}

// ReloadVerifiers implements SigningPlane for PostgREST.
func (pl *PostgresPlane) ReloadVerifiers(ctx context.Context, p *registry.Project, keys *secrets.ProjectKeys) error {
	if !hasPostgREST(p.Ref) {
		return nil
	}
	fileChanged, err := pl.syncVerifierFile(p.Ref, keys)
	if err != nil {
		return err
	}
	spec, err := pl.primaryRestSpec(ctx, p, keys)
	if err != nil {
		return err
	}
	unit := spec.Unit()
	envChanged, err := pl.render(ctx, spec)
	if err != nil {
		return err
	}
	ready := func(ctx context.Context) error { return pl.checkHTTP(ctx, p, config.SvcPostgREST) }
	sig, can := pl.canSignal()
	if !pl.unitRunning(ctx, unit) || envChanged || !can {
		if err := pl.sup.Stop(ctx, unit); err != nil {
			return err
		}
		if err := pl.sup.Start(ctx, unit); err != nil {
			return err
		}
		return pl.wait(ctx, unit, config.SvcPostgREST, pl.opts.ServiceReadyTimeout, ready)
	}
	if fileChanged {
		if err := sig.Signal(ctx, unit, syscall.SIGUSR2); err != nil {
			return err
		}
	}
	return pl.wait(ctx, unit, config.SvcPostgREST, pl.opts.ServiceReadyTimeout, ready)
}

// ReloadSigner implements SigningPlane for GoTrue.
func (pl *PostgresPlane) ReloadSigner(ctx context.Context, p *registry.Project, keys *secrets.ProjectKeys) error {
	fileChanged, err := pl.syncGoTrueKeyFile(p.Ref, keys)
	if err != nil {
		return err
	}
	spec, err := pl.authSpec(ctx, p, keys)
	if err != nil {
		return err
	}
	unit := spec.Unit()
	envChanged, err := pl.render(ctx, spec)
	if err != nil {
		return err
	}
	ready := func(ctx context.Context) error { return pl.checkHTTP(ctx, p, config.SvcGoTrue) }
	sig, can := pl.canSignal()
	if !pl.unitRunning(ctx, unit) || envChanged || !can || !keys.Signing.NeedsKeySet() {
		if err := pl.sup.Stop(ctx, unit); err != nil {
			return err
		}
		if err := pl.sup.Start(ctx, unit); err != nil {
			return err
		}
		return pl.wait(ctx, unit, config.SvcGoTrue, pl.opts.ServiceReadyTimeout, ready)
	}
	if fileChanged {
		if err := sig.Signal(ctx, unit, reloadSignal); err != nil {
			return err
		}
	}
	return nil
}

// ProbeJWT implements SigningPlane: PostgREST's root and GoTrue's admin user list, which GoTrue serves
// to a service_role token and refuses to anything it does not trust.
func (pl *PostgresPlane) ProbeJWT(ctx context.Context, p *registry.Project, svc, token string) (int, error) {
	ports := pl.cfg.PortsFor(p.Ref, p.Seq)
	var url string
	switch svc {
	case config.SvcPostgREST:
		url = fmt.Sprintf("http://127.0.0.1:%d/", ports.PostgREST)
	case config.SvcGoTrue:
		url = fmt.Sprintf("http://127.0.0.1:%d/admin/users?per_page=1", ports.GoTrue)
	default:
		return 0, fmt.Errorf("lifecycle: no probe for %s", svc)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := pl.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, nil
}

var _ SigningPlane = (*PostgresPlane)(nil)
