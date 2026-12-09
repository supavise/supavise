package lifecycle

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/domains"
	"github.com/supavise/supavise/internal/registry"
	"github.com/supavise/supavise/internal/secrets"
	"github.com/supavise/supavise/internal/units"
)

// scheme is the public URL scheme: https unless TLS is switched off (dev and tests).
func (pl *PostgresPlane) scheme() string {
	if pl.cfg.TLS.Mode == "off" {
		return "http"
	}
	return "https"
}

// authExternalURL is the URL GoTrue puts in email links and OAuth redirect URIs, the
// way hosted projects and the dockerless CLI do: the API host plus /auth/v1.
func (pl *PostgresPlane) authExternalURL(ref string) string {
	host := pl.cfg.ProjectHost(ref)
	if ref == config.SystemRef {
		host = pl.cfg.APIHost()
	}
	return pl.scheme() + "://" + host + "/auth/v1"
}

// presentedAuthURL is the API_EXTERNAL_URL of a project: its own address as hosted presents it.
// Once the project has an active custom hostname (or, failing that, a vanity subdomain) GoTrue
// builds email links, OAuth redirect URIs and SAML endpoints on that host, as hosted does after
// a custom domain is activated; until then, and again after it is deleted, it is the derived
// <ref>.api.<domain>. The project's token issuer stays the derived URL either way (see
// apiSpecs), so sessions and third-party verifiers keep working across the change.
func (pl *PostgresPlane) presentedAuthURL(ctx context.Context, ref string) (string, error) {
	if ref == config.SystemRef {
		return pl.authExternalURL(ref), nil
	}
	host, err := domains.ExternalHost(ctx, pl.reg, pl.cfg, ref)
	if err != nil {
		return "", fmt.Errorf("lifecycle: custom domain of %s: %w", ref, err)
	}
	if host == "" {
		return pl.authExternalURL(ref), nil
	}
	return pl.scheme() + "://" + host + "/auth/v1", nil
}

// siteURL is GoTrue's default redirect target. Studio is where the system project's
// users land; a project starts with hosted's default and the developer changes it.
func (pl *PostgresPlane) siteURL(ref string) string {
	if ref == config.SystemRef {
		return pl.scheme() + "://" + pl.cfg.StudioHost()
	}
	return "http://localhost:3000"
}

func (pl *PostgresPlane) archiveCommand(ref string) string {
	if pl.opts.ArchiveCommandFor != nil {
		if c := pl.opts.ArchiveCommandFor(ref); c != "" {
			return c
		}
	}
	if c := pl.opts.ArchiveCommand; c != "" {
		return c
	}
	// Fallback for callers that did not wire the backup package (lifecycle cannot import
	// it): the same forms and quoting rules as backup.ArchiveCommandFor, which the daemon and
	// the CLI install through PlaneOptions.ArchiveCommandFor.
	q := func(s string) string {
		return "'" + strings.ReplaceAll(strings.ReplaceAll(s, "%", "%%"), "'", `'\''`) + "'"
	}
	if pl.cfg.WALRelayEnabled() {
		return fmt.Sprintf("%s wal push --ref %s --socket %s %%p", q(pl.cfg.BinPath), ref, q(pl.cfg.Paths().WALSocket(ref)))
	}
	return fmt.Sprintf("%s wal push --ref %s %%p", q(pl.cfg.BinPath), ref)
}

func (pl *PostgresPlane) archiveTimeout() int {
	if pl.opts.ArchiveTimeout > 0 {
		return pl.opts.ArchiveTimeout
	}
	return 900
}

// postgresSpec renders the cluster unit. The launcher (bin/supabase-postgres-start)
// initializes an empty PGDATA, runs the artifact's roles and migrations once, then execs
// postgres with the arguments below after its own pgsodium and vault getkey settings.
// Command-line settings beat the artifact's postgresql.conf and conf.d, so the sizing,
// listen address, authentication file and archiving here are what runs.
//
// wal_level stays "logical", the artifact's default and what Realtime's
// postgres_changes needs; it is a superset of "replica", so archiving and base backups
// work unchanged.
//
// summarize_wal is not on the command line: see turnSummarizeWALOff, which sets it with ALTER SYSTEM after
// the start, so that no unit changes and no project restarts for it.
//
// pg_cron runs its jobs in background workers (see cronSettings), not over libpq.
func (pl *PostgresPlane) postgresSpec(ctx context.Context, p *registry.Project, keys *secrets.ProjectKeys) (units.Spec, error) {
	return pl.postgresSpecFor(ctx, p, keys, pl.paths(p), false)
}

// postgresSpecFor renders the cluster unit of p listening on pp.Port. standby renders the unit of
// a replica instead of a primary: the same class and saved settings (a standby needs at least the
// primary's limits), hot_standby on, and the cluster must have been seeded already. See replica.go.
func (pl *PostgresPlane) postgresSpecFor(ctx context.Context, p *registry.Project, keys *secrets.ProjectKeys, pp pgPaths, standby bool) (units.Spec, error) {
	// A fenced primary is not rendered, which would write its launcher again (design 2.10.6).
	if !standby {
		if err := fencedErr(pl.cfg, p.Ref); err != nil {
			return units.Spec{}, err
		}
	}
	art, err := pl.artifactDir(p, config.SvcPostgres)
	if err != nil {
		return units.Spec{}, err
	}
	className := p.Class
	if p.Ref == config.SystemRef {
		className = ClassSystem
	}
	class, err := ClassFor(className)
	if err != nil {
		return units.Spec{}, err
	}
	settings := append([]string{
		"listen_addresses=127.0.0.1",
		"unix_socket_directories=" + pp.Sock,
		"unix_socket_permissions=0700",
		"hba_file=" + pp.HBA,
		"wal_level=logical",
		"max_wal_senders=5",
		"max_replication_slots=5",
		"jit=off",
	}, cronSettings...)
	settings = append(settings, class.Settings()...)
	// The project's saved Postgres settings that a running cluster cannot take over from a
	// reload (they overlap the class's command-line settings) go last, so they win.
	if pl.opts.Settings != nil && p.Ref != config.SystemRef {
		saved, err := pl.opts.Settings.PostgresSettings(ctx, p.Ref)
		if err != nil {
			return units.Spec{}, fmt.Errorf("lifecycle: saved postgres settings of %s: %w", p.Ref, err)
		}
		cmdline, _ := SplitPostgresSettings(saved)
		settings = append(settings, cmdline...)
	}
	if standby {
		// Explicit: the cluster that was backed up ships hot_standby=off in its wal-g.conf, and a
		// postgresql.auto.conf line would not beat the command line anyway. The feedback keeps the
		// primary from vacuuming rows a query on the replica still needs (spike S2/S7).
		settings = append(settings, "hot_standby=on", "hot_standby_feedback=on")
	}
	if pl.archiveCommand(p.Ref) == "off" {
		settings = append(settings, "archive_mode=off")
	} else {
		settings = append(settings, "archive_mode=on", "archive_timeout="+strconv.Itoa(pl.archiveTimeout()), "archive_command="+pl.archiveCommand(p.Ref))
	}
	args := []string{units.StandardExec(config.SvcPostgres)[0], "-p", strconv.Itoa(pp.Port)}
	for _, s := range settings {
		args = append(args, "-c", s)
	}
	env := map[string]string{
		"PGDATA":            pp.Data,
		"PGSODIUM_KEY_FILE": pp.RootKey,
		"POSTGRES_USER":     RoleAdmin,
		"POSTGRES_DB":       "postgres",
	}
	if bootstrapPending(pp.Data) && !standby {
		// Only read on the first boot, when the launcher creates the postgres and
		// supabase_admin roles; setRolePasswords replaces them with the stored ones.
		// Rendered only while the data directory is not initialized, so the superuser
		// password does not sit in the env file and in every postmaster's environment
		// for the life of the cluster.
		env["POSTGRES_PASSWORD"] = keys.AdminPassword
	}
	if pl.opts.ConfigPath != "" && !pl.cfg.WALRelayEnabled() {
		env["SUPAVISE_CONFIG"] = pl.opts.ConfigPath
	}
	return units.Spec{
		Service:     config.SvcPostgres,
		Ref:         p.Ref,
		ArtifactDir: art,
		WorkDir:     pp.Dir,
		Env:         env,
		Limits:      p.Limits,
		Exec:        args,
		// A branch cloned from its parent's data carries the parent's outbound integrations:
		// once its isolation is done (EgressDenied) its cluster reaches loopback only.
		DenyEgress: p.Branch != nil && p.Branch.Egress == registry.EgressDenied,
	}, nil
}

// apiSpecs returns the GoTrue spec and, for user projects, the PostgREST spec.
func (pl *PostgresPlane) apiSpecs(ctx context.Context, p *registry.Project, keys *secrets.ProjectKeys) ([]units.Spec, error) {
	auth, err := pl.authSpec(ctx, p, keys)
	if err != nil {
		return nil, err
	}
	specs := []units.Spec{auth}
	if !hasPostgREST(p.Ref) {
		return specs, nil
	}
	rest, err := pl.primaryRestSpec(ctx, p, keys)
	if err != nil {
		return nil, err
	}
	return append(specs, rest), nil
}

// primaryRestSpec renders the PostgREST unit of a project's primary.
func (pl *PostgresPlane) primaryRestSpec(ctx context.Context, p *registry.Project, keys *secrets.ProjectKeys) (units.Spec, error) {
	if err := fencedErr(pl.cfg, p.Ref); err != nil {
		return units.Spec{}, err
	}
	ports := pl.cfg.PortsFor(p.Ref, p.Seq)
	return pl.restSpec(ctx, p, keys, restTarget{
		port:    ports.PostgREST,
		dbURI:   dsnURL(RoleAuthn, keys.AuthenticatorPassword, ports.Postgres, "postgres"),
		openAPI: pl.scheme() + "://" + pl.cfg.ProjectHost(p.Ref) + "/rest/v1",
	})
}

// authSpec renders the GoTrue unit of a project.
func (pl *PostgresPlane) authSpec(ctx context.Context, p *registry.Project, keys *secrets.ProjectKeys) (units.Spec, error) {
	// GoTrue and PostgREST belong to the primary's home: on a fenced node they would serve the
	// project through the forwarder to its new home.
	if err := fencedErr(pl.cfg, p.Ref); err != nil {
		return units.Spec{}, err
	}
	ports := pl.cfg.PortsFor(p.Ref, p.Seq)
	pgPort := ports.Postgres

	authArt, err := pl.artifactDir(p, config.SvcGoTrue)
	if err != nil {
		return units.Spec{}, err
	}
	system := p.Ref == config.SystemRef
	// extURL is what hosted changes on activating a custom domain: API_EXTERNAL_URL, which
	// the mail link paths, the OAuth redirect URIs (AuthEnv) and the SAML endpoints derive from.
	// GOTRUE_JWT_ISSUER keeps the derived URL, so adding or removing a domain invalidates no session.
	extURL, err := pl.presentedAuthURL(ctx, p.Ref)
	if err != nil {
		return units.Spec{}, err
	}
	// [logs] auth_level is for the users' projects; the dashboard's Auth stays at warn. The saved
	// auth settings, merged below, still have the last word.
	logLevel := config.LogsAuthWarn
	if !system {
		logLevel = pl.cfg.Logs.AuthLogLevel()
	}
	auth := units.Spec{
		Service:     config.SvcGoTrue,
		Ref:         p.Ref,
		ArtifactDir: authArt,
		WorkDir:     pl.cfg.Paths().ProjectService(p.Ref, config.SvcGoTrue),
		Limits:      p.Limits,
		// One-shot schema migration before every start; it is a no-op once applied.
		PreStart: [][]string{{"bin/auth", "migrate"}},
		Env: map[string]string{
			"GOTRUE_API_HOST":        "127.0.0.1",
			"GOTRUE_API_PORT":        strconv.Itoa(ports.GoTrue),
			"GOTRUE_DB_DRIVER":       "postgres",
			"GOTRUE_DB_DATABASE_URL": dsnURL(RoleAuthAdmin, keys.AuthAdminPassword, pgPort, "postgres"),
			"DATABASE_URL":           dsnURL(RoleAuthAdmin, keys.AuthAdminPassword, pgPort, "postgres"),
			// Two connections is the artifact's default; five absorbs bursts of sign-ins.
			"GOTRUE_DB_MAX_POOL_SIZE": "5",
			"API_EXTERNAL_URL":        extURL,
			"GOTRUE_SITE_URL":         pl.siteURL(p.Ref),
			// GoTrue resolves these paths against API_EXTERNAL_URL with
			// url.ResolveReference, so the default "/verify" would drop the /auth/v1
			// prefix. Absolute URLs keep every email link routable.
			"GOTRUE_MAILER_URLPATHS_INVITE":       extURL + "/verify",
			"GOTRUE_MAILER_URLPATHS_CONFIRMATION": extURL + "/verify",
			"GOTRUE_MAILER_URLPATHS_RECOVERY":     extURL + "/verify",
			"GOTRUE_MAILER_URLPATHS_EMAIL_CHANGE": extURL + "/verify",
			"GOTRUE_JWT_SECRET":                   keys.EffectiveSecret(),
			"GOTRUE_JWT_ISSUER":                   pl.authExternalURL(p.Ref),
			"GOTRUE_JWT_AUD":                      "authenticated",
			"GOTRUE_JWT_DEFAULT_GROUP_NAME":       "authenticated",
			"GOTRUE_JWT_ADMIN_ROLES":              "service_role",
			"GOTRUE_JWT_EXP":                      "3600",
			"GOTRUE_EXTERNAL_EMAIL_ENABLED":       "true",
			// Without an SMTP server nobody can confirm an address, so projects start with
			// auto-confirm on; the Management API turns it off when SMTP is configured.
			"GOTRUE_MAILER_AUTOCONFIRM": "true",
			"GOTRUE_DISABLE_SIGNUP":     strconv.FormatBool(system),
			"GOTRUE_LOG_LEVEL":          logLevel,
		},
	}
	if system {
		// Outgoing mail of the dashboard (organization invitations): [mail] in config.toml.
		mergeEnv(auth.Env, pl.cfg.Mail.GoTrueEnv())
		if pl.opts.SystemAuth != nil {
			sa, err := pl.opts.SystemAuth(ctx)
			if err != nil {
				return units.Spec{}, fmt.Errorf("lifecycle: dashboard SSO configuration: %w", err)
			}
			mergeEnv(auth.Env, systemSSOEnv(sa))
		}
	}
	if pl.opts.Settings != nil && !system {
		over, err := pl.opts.Settings.AuthEnv(ctx, p.Ref, extURL)
		if err != nil {
			return units.Spec{}, fmt.Errorf("lifecycle: saved auth settings of %s: %w", p.Ref, err)
		}
		mergeEnv(auth.Env, over)
	}
	if err := pl.keyedGoTrue(p, keys, &auth); err != nil {
		return units.Spec{}, err
	}
	return auth, nil
}

// restTarget is what differs between the PostgREST of a project's primary and that of one of its
// replicas: where it listens, which database it reads and the URL its OpenAPI document names.
type restTarget struct {
	port    int
	dbURI   string
	openAPI string
}

// restSpec renders the PostgREST unit of p. Everything but t is the project's: its JWT secret, so
// that one apikey works on every database, its saved settings, its limits.
func (pl *PostgresPlane) restSpec(ctx context.Context, p *registry.Project, keys *secrets.ProjectKeys, t restTarget) (units.Spec, error) {
	restArt, err := pl.artifactDir(p, config.SvcPostgREST)
	if err != nil {
		return units.Spec{}, err
	}
	rest := units.Spec{
		Service:     config.SvcPostgREST,
		Ref:         p.Ref,
		ArtifactDir: restArt,
		WorkDir:     pl.cfg.Paths().ProjectService(p.Ref, config.SvcPostgREST),
		Limits:      p.Limits,
		Env: map[string]string{
			"PGRST_SERVER_HOST":          "127.0.0.1",
			"PGRST_SERVER_PORT":          strconv.Itoa(t.port),
			"PGRST_DB_URI":               t.dbURI,
			"PGRST_DB_SCHEMAS":           "public,graphql_public",
			"PGRST_DB_EXTRA_SEARCH_PATH": "public,extensions",
			"PGRST_DB_ANON_ROLE":         "anon",
			"PGRST_DB_USE_LEGACY_GUCS":   "false",
			"PGRST_DB_MAX_ROWS":          "1000",
			"PGRST_DB_POOL":              "5",
			"PGRST_JWT_SECRET":           keys.EffectiveSecret(),
			// Read by SQL that calls current_setting('app.settings.jwt_secret'), as in
			// upstream's compose file.
			"PGRST_APP_SETTINGS_JWT_SECRET":  keys.EffectiveSecret(),
			"PGRST_APP_SETTINGS_JWT_EXP":     "3600",
			"PGRST_LOG_LEVEL":                "warn",
			"PGRST_OPENAPI_SERVER_PROXY_URI": t.openAPI,
		},
	}
	if pl.opts.Settings != nil {
		over, err := pl.opts.Settings.PostgRESTEnv(ctx, p.Ref)
		if err != nil {
			return units.Spec{}, fmt.Errorf("lifecycle: saved postgrest settings of %s: %w", p.Ref, err)
		}
		mergeEnv(rest.Env, over)
	}
	if err := pl.keyedPostgREST(p, keys, &rest); err != nil {
		return units.Spec{}, err
	}
	return rest, nil
}

// systemSSOEnv is what turns on single sign-on in supavise-gotrue@system: SAML with the node's own
// signing key, and a sign-up that is open to GoTrue but closed to everyone the hook does not
// vouch for (see SystemAuth). GOTRUE_DISABLE_SIGNUP cannot stay on: it also stops the first
// sign-in of an SSO user, whose account is created by that sign-in.
func systemSSOEnv(sa *SystemAuth) map[string]string {
	return map[string]string{
		"GOTRUE_DISABLE_SIGNUP":                   "false",
		"GOTRUE_SAML_ENABLED":                     "true",
		"GOTRUE_SAML_PRIVATE_KEY":                 sa.SigningKey,
		"GOTRUE_HOOK_BEFORE_USER_CREATED_ENABLED": "true",
		"GOTRUE_HOOK_BEFORE_USER_CREATED_URI":     sa.HookURL,
		"GOTRUE_HOOK_BEFORE_USER_CREATED_SECRETS": sa.HookSecret,
	}
}

// mergeEnv lays the saved settings over a unit's base environment; an empty value removes
// the variable.
func mergeEnv(base, over map[string]string) {
	for k, v := range over {
		if v == "" {
			delete(base, k)
		} else {
			base[k] = v
		}
	}
}

// bootstrapPending reports whether the launcher still has first-boot work to do in
// dataDir: the cluster does not exist yet, or an earlier initialization was cut short.
func bootstrapPending(dataDir string) bool {
	if _, err := os.Stat(filepath.Join(dataDir, "PG_VERSION")); err != nil {
		return true
	}
	_, err := os.Stat(filepath.Join(dataDir, initPendingWitness))
	return err == nil
}

// turnSummarizeWALOff sets summarize_wal to off in postgresql.auto.conf of a running primary whose release's
// template turns it on (17.12.0.006 and later, see summarizesWAL), and reloads. The summaries exist for
// incremental base backups, which Supavise does not take, and a standby that is promoted waits for the summarizer
// to reach the end of its WAL: a replica seeded from a base backup has no summaries and no WAL before its start,
// so the summarizer stuck at the first record and the promotion died after 60 seconds with "WAL summarization is
// not progressing" (the two-servers failback on CI, where pg_promote then answered with an unexpected EOF).
//
// ALTER SYSTEM and not the command line, because a line in the unit changes the unit of every project that
// follows the node's pin, and an upgrade restarts no project (the I4 tests). postgresql.auto.conf beats the
// artifact's postgresql.conf, goes with the cluster into a base backup and so reaches the standbys seeded from
// it, and a reload applies it. Best effort: a cluster that is a standby (the system cluster of a follower)
// refuses ALTER SYSTEM, and that is as good as the setting being there.
func (pl *PostgresPlane) turnSummarizeWALOff(ctx context.Context, p *registry.Project) {
	if !summarizesWAL(pl.postgresTag(p)) {
		return
	}
	if err := pl.sql().AlterSystem(ctx, addrOf(pl.paths(p)), "summarize_wal", "off"); err != nil {
		pl.log.Debug("summarize_wal not turned off", "ref", p.Ref, "error", err)
	}
}

// postgresTag is the Postgres release the project runs: its own pin, or the node's.
func (pl *PostgresPlane) postgresTag(p *registry.Project) string {
	if tag := p.Versions[config.SvcPostgres]; tag != "" {
		return tag
	}
	tag, _ := pl.arts.Tag(config.SvcPostgres)
	return tag
}

// summarizesWAL reports whether the template of this Postgres release turns summarize_wal on: 17.12.0.006
// and later. An unknown or older tag does not.
func summarizesWAL(tag string) bool {
	short, _, _ := strings.Cut(ShortVersion(config.SvcPostgres, tag), "-r")
	var have [4]int
	for i, part := range strings.SplitN(short, ".", 4) {
		n, err := strconv.Atoi(part)
		if err != nil {
			return false
		}
		have[i] = n
	}
	for i, want := range [4]int{17, 12, 0, 6} {
		if have[i] != want {
			return have[i] > want
		}
	}
	return true
}
