package config

import (
	"fmt"
	"strings"
	"time"
)

// Auth is the [auth] config section: how the node treats the JWT signing keys of its projects
// (docs/design.md, "JWT signing keys").
type Auth struct {
	// SigningKeyCooldown is how long after a change to a project's signing keys the next change is
	// refused: hosted throttles those calls for about five minutes, and that is the default. A Go
	// duration ("5m"); "0" and "off" turn the throttle off, which the tests do.
	SigningKeyCooldown string `toml:"signing_key_cooldown"`
	// SigningKeyDeleteDelay is how long a signing key must have been revoked before it can be deleted
	// (default "0": at once).
	SigningKeyDeleteDelay string `toml:"signing_key_delete_delay"`
	// AutoMigrateSigningKeys migrates every existing project to signing keys when the node starts on a
	// release that has them, as hosted did on 1 October 2025: the project's JWT secret stays the key in use
	// and a new key waits on standby, so no token changes and no service restarts. Empty, "true" and "on"
	// migrate; "false" and "off" leave each project in legacy mode until its owner migrates it.
	AutoMigrateSigningKeys string `toml:"auto_migrate_signing_keys"`
}

// Projects is the [projects] config section.
type Projects struct {
	// DefaultSigningKeys is how a new project signs: "rs256" (default, what hosted creates for new
	// projects), "es256", or "legacy" (the HS256 JWT secret alone, as before signing keys existed). The
	// legacy secret stays trusted either way, so anon and service_role keys keep working.
	DefaultSigningKeys string `toml:"default_signing_keys"`
}

// Signing key algorithms a new project can start with, and the legacy choice.
const (
	SigningKeysLegacy = "legacy"
	SigningKeysES256  = "es256"
	SigningKeysRS256  = "rs256"
)

const defaultSigningKeyCooldown = 5 * time.Minute

// Cooldown returns the throttle between changes to a project's signing keys; 0 means none.
func (a Auth) Cooldown() time.Duration {
	d, _, _ := parseSigningDuration(a.SigningKeyCooldown, defaultSigningKeyCooldown)
	return d
}

// DeleteDelay returns how long a revoked key waits before it can be deleted.
func (a Auth) DeleteDelay() time.Duration {
	d, _, _ := parseSigningDuration(a.SigningKeyDeleteDelay, 0)
	return d
}

// AutoMigrate reports whether existing projects are migrated to signing keys at start.
func (a Auth) AutoMigrate() bool {
	switch strings.ToLower(strings.TrimSpace(a.AutoMigrateSigningKeys)) {
	case "false", "off", "no", "0":
		return false
	}
	return true
}

func (a Auth) validate() error {
	if _, _, err := parseSigningDuration(a.SigningKeyCooldown, defaultSigningKeyCooldown); err != nil {
		return fmt.Errorf("config: auth.signing_key_cooldown %q: want a duration like 5m, or off", a.SigningKeyCooldown)
	}
	if _, _, err := parseSigningDuration(a.SigningKeyDeleteDelay, 0); err != nil {
		return fmt.Errorf("config: auth.signing_key_delete_delay %q: want a duration like 1h, or off", a.SigningKeyDeleteDelay)
	}
	switch strings.ToLower(strings.TrimSpace(a.AutoMigrateSigningKeys)) {
	case "", "true", "on", "yes", "1", "false", "off", "no", "0":
		return nil
	}
	return fmt.Errorf("config: auth.auto_migrate_signing_keys %q: want true or false", a.AutoMigrateSigningKeys)
}

// parseSigningDuration reads a duration that may be switched off with "0" or "off".
func parseSigningDuration(v string, def time.Duration) (d time.Duration, set bool, err error) {
	s := strings.ToLower(strings.TrimSpace(v))
	switch s {
	case "":
		return def, false, nil
	case "0", "off", "never", "none":
		return 0, true, nil
	}
	d, err = time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, false, fmt.Errorf("bad duration %q", v)
	}
	return d, true, nil
}

// SigningKeys returns how new projects sign: one of the SigningKeys constants.
func (p Projects) SigningKeys() string {
	if v := strings.ToLower(strings.TrimSpace(p.DefaultSigningKeys)); v != "" {
		return v
	}
	return SigningKeysRS256
}

func (p Projects) validate() error {
	switch p.SigningKeys() {
	case SigningKeysLegacy, SigningKeysES256, SigningKeysRS256:
		return nil
	}
	return fmt.Errorf("config: projects.default_signing_keys %q: want rs256, es256 or legacy", p.DefaultSigningKeys)
}
