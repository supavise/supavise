package lifecycle

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/supavise/supavise/internal/registry"
)

// A Postgres artifact ships the SQL its project template ran once, on the first start of an empty
// data directory (share/supabase-cli/migrations/migrations, dbmate files run as supabase_admin in
// the postgres database). A project that already exists never runs them, so a release that fixes
// one of the helper functions in "extensions" (the event triggers that notify PostgREST, the
// grants that pg_graphql and pg_cron install) reaches existing projects only through the upgrade.
// Hosted applies new migrations to existing projects the same way.
//
// The upgrade runs the files the target release has and the project's current release has not,
// once the new cluster is up, and only those named in upgradeMigrations: a person has to have read
// the file and decided that it is safe on a project that has data and changes of its own (a
// CREATE OR REPLACE of a function the project did not write, an ALTER of a function's settings).
// Any other new file is left out and logged, and a test of this package lists the files an
// artifact has that this list does not name.

// releaseMigrationsDir is where the artifact keeps the files.
const releaseMigrationsDir = "share/supabase-cli/migrations/migrations"

// upgradeMigrations are the release migrations that an upgrade applies to existing projects.
// Each statement in them is idempotent: CREATE OR REPLACE FUNCTION, and ALTER FUNCTION behind a
// to_regprocedure check.
var upgradeMigrations = map[string]string{
	// pgrst_ddl_watch and pgrst_drop_watch use the table's schema for trigger and rule events and
	// no longer send NOTIFY pgrst for the auth, realtime, _realtime and storage schemas.
	"20260923021047_update_pgrst_watch_triggers.sql": "PostgREST's schema-reload event triggers",
	// pins search_path to pg_catalog, pg_temp on the extension helper functions (pg_graphql and
	// pg_cron grants, pg_net grants, the PostgREST watchers and the pg_graphql placeholder).
	"20261016000001_search_path_for_supa_functions.sql": "search_path of the extension helper functions",
	// pins search_path on pgmq.drop_queue where pgmq is installed.
	"20261023000000_pgmq_drop_queue_search_path.sql": "search_path of pgmq.drop_queue",
}

// ReleaseMigration is one file of the artifact's migrations that an upgrade runs.
type ReleaseMigration struct {
	Name string
	// SQL is the up part of the file.
	SQL string
}

// UpgradeFollowUps are the catalog steps a Postgres release change owes a project once its new
// cluster is up.
type UpgradeFollowUps struct {
	// Relabels record the new version of extensions whose SQL did not change.
	Relabels []ExtensionRelabel
	// Migrations run in the postgres database, in order, each in its own transaction.
	Migrations []ReleaseMigration
	// SkippedMigrations are the new files of the release that upgradeMigrations does not name.
	SkippedMigrations []string
}

// Empty reports whether there is nothing to run.
func (f UpgradeFollowUps) Empty() bool { return len(f.Relabels) == 0 && len(f.Migrations) == 0 }

// Describe is a sentence for the plan: what the upgrade will do besides starting the new release.
func (f UpgradeFollowUps) Describe() []string {
	var out []string
	for _, r := range f.Relabels {
		out = append(out, fmt.Sprintf("Extension %s %s is the same SQL and library as %s in the new PostgreSQL release, which ships no update script between them; the upgrade records the new version in pg_extension without touching the extension's objects.", r.Name, r.From, r.To))
	}
	if len(f.Migrations) > 0 {
		names := make([]string, len(f.Migrations))
		for i, m := range f.Migrations {
			names[i] = upgradeMigrations[m.Name]
		}
		out = append(out, "The new PostgreSQL release fixes helper functions that every project carries ("+strings.Join(names, "; ")+"). The upgrade replaces them in the project's postgres database once the new cluster is up; each change can be run again without effect.")
	}
	return out
}

// ReleaseMigrationsBetween lists the migrations that the artifact at newArt has and the artifact at
// oldArt does not, split into those the upgrade applies and the names it leaves out. A missing
// directory in either artifact is an empty list.
func ReleaseMigrationsBetween(oldArt, newArt string) (apply []ReleaseMigration, skipped []string, err error) {
	have := map[string]bool{}
	if es, rerr := os.ReadDir(filepath.Join(oldArt, releaseMigrationsDir)); rerr == nil {
		for _, e := range es {
			have[e.Name()] = true
		}
	}
	es, rerr := os.ReadDir(filepath.Join(newArt, releaseMigrationsDir))
	if rerr != nil {
		return nil, nil, nil
	}
	var names []string
	for _, e := range es {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") && !have[e.Name()] {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, n := range names {
		if _, ok := upgradeMigrations[n]; !ok {
			skipped = append(skipped, n)
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(newArt, releaseMigrationsDir, n))
		if rerr != nil {
			return nil, nil, rerr
		}
		apply = append(apply, ReleaseMigration{Name: n, SQL: migrationUp(string(raw))})
	}
	return apply, skipped, nil
}

// migrationUp is the up part of a dbmate file: what follows "-- migrate:up" and precedes
// "-- migrate:down".
func migrationUp(sql string) string {
	if i := strings.Index(sql, "-- migrate:up"); i >= 0 {
		sql = sql[i+len("-- migrate:up"):]
	}
	if i := strings.Index(sql, "-- migrate:down"); i >= 0 {
		sql = sql[:i]
	}
	return strings.TrimSpace(sql)
}

// Events of the follow-up step. A failure is an event and a warning, not a failed upgrade: the
// cluster runs the new release, and what is left undone is a fix to a helper function or a label.
const EventUpgradeFollowUpsFailed = "project.upgrade_followups_failed"

// ApplyUpgradeFollowUps implements ExtensionInspector. Every step is tried; the errors are joined.
func (pl *PostgresPlane) ApplyUpgradeFollowUps(ctx context.Context, p *registry.Project, f UpgradeFollowUps) error {
	if f.Empty() {
		return nil
	}
	var errs []string
	if len(f.Migrations) > 0 {
		if err := pl.runReleaseMigrations(ctx, p, f.Migrations); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(f.Relabels) > 0 {
		err := pl.eachDatabase(ctx, p, func(ctx context.Context, db string, c *pgx.Conn) error {
			for _, r := range f.Relabels {
				// The row is matched by its old label, so a database that does not have the extension,
				// or already has the new label, is left alone.
				if _, err := c.Exec(ctx, `update pg_extension set extversion = $3 where extname = $1 and extversion = $2`, r.Name, r.From, r.To); err != nil {
					return fmt.Errorf("%s in %s: %w", r.Name, db, err)
				}
			}
			return nil
		})
		if err != nil {
			errs = append(errs, "record the version of an extension: "+err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func (pl *PostgresPlane) runReleaseMigrations(ctx context.Context, p *registry.Project, ms []ReleaseMigration) error {
	c, err := connect(ctx, socketDSN(pl.paths(p), "postgres"))
	if err != nil {
		return err
	}
	defer c.Close(context.WithoutCancel(ctx))
	var errs []string
	for _, m := range ms {
		tx, err := c.Begin(ctx)
		if err != nil {
			return err
		}
		// No arguments: the simple protocol runs the file's statements as written.
		if _, err := tx.Exec(ctx, m.SQL); err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			errs = append(errs, fmt.Sprintf("%s: %v", m.Name, err))
			continue
		}
		if err := tx.Commit(ctx); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", m.Name, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}
