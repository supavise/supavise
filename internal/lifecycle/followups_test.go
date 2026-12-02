package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/registry"
)

const gqlSQL = "-- pg_graphql\ncreate schema if not exists graphql;\n"

// gqlArtifact is a release whose pg_graphql is at version ver, with the given script body and
// module_pathname line ("" for a versioned library).
func gqlArtifact(t *testing.T, ver, body, mp string) string {
	t.Helper()
	ctl := "default_version = '" + ver + "'\n"
	if mp != "" {
		ctl += "module_pathname = '" + mp + "'\n"
	}
	art := fakePostgresArtifact(t, map[string]string{"pg_graphql": ctl}, nil, []string{"pg_graphql"})
	if err := os.WriteFile(filepath.Join(art, "share/postgresql/extension/pg_graphql--"+ver+".sql"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return art
}

// pg_graphql 1.6.2 -> 1.6.3: the SQL is the same and no update script exists. The check accepts it
// and asks for the new label; any difference in what is proven refuses it with a reason that does
// not send the owner to a command that cannot work.
func TestExtensionRelabelWhenOnlyTheVersionLabelChanged(t *testing.T) {
	inst := []InstalledExtension{{Database: "postgres", Name: "pg_graphql", Version: "1.6.2"}}
	oldArt := gqlArtifact(t, "1.6.2", gqlSQL, "$libdir/pg_graphql")

	probs, rl := CheckExtensionFilesFrom(oldArt, gqlArtifact(t, "1.6.3", gqlSQL, "$libdir/pg_graphql"), inst)
	if len(probs) != 0 || len(rl) != 1 || rl[0] != (ExtensionRelabel{Name: "pg_graphql", From: "1.6.2", To: "1.6.3"}) {
		t.Fatalf("same SQL: problems %v, relabels %v", probs, rl)
	}

	// Without the current release nothing is proven: the strict check.
	probs, rl = CheckExtensionFilesFrom("", gqlArtifact(t, "1.6.3", gqlSQL, "$libdir/pg_graphql"), inst)
	if len(probs) != 1 || len(rl) != 0 || strings.Contains(probs[0].Reason, "cannot help") {
		t.Fatalf("unknown current release: problems %v, relabels %v", probs, rl)
	}

	// A different SQL surface is a real change: refused, and the reason says that UPDATE cannot help,
	// because the current release has no newer version than the installed one.
	probs, rl = CheckExtensionFilesFrom(oldArt, gqlArtifact(t, "1.6.3", gqlSQL+"create function graphql.x() returns int language sql as 'select 1';\n", "$libdir/pg_graphql"), inst)
	if len(probs) != 1 || len(rl) != 0 || !strings.Contains(probs[0].Reason, "cannot help") || !strings.Contains(probs[0].Reason, "DROP EXTENSION pg_graphql") {
		t.Fatalf("changed SQL: problems %v, relabels %v", probs, rl)
	}

	// A library whose name carries the version is a different library: refused.
	probs, rl = CheckExtensionFilesFrom(gqlArtifact(t, "1.6.2", gqlSQL, "$libdir/pg_graphql-1.6.2"), gqlArtifact(t, "1.6.3", gqlSQL, "$libdir/pg_graphql"), inst)
	if len(probs) != 1 || len(rl) != 0 {
		t.Fatalf("library names differ: problems %v, relabels %v", probs, rl)
	}

	// The current release has a newer version than the installed one: UPDATE works there, and the
	// reason says so.
	cur := gqlArtifact(t, "1.6.2", gqlSQL, "$libdir/pg_graphql")
	probs, _ = CheckExtensionFilesFrom(cur, gqlArtifact(t, "1.7.0", "-- other\n", "$libdir/pg_graphql"), []InstalledExtension{{Database: "postgres", Name: "pg_graphql", Version: "1.5.0"}})
	if len(probs) != 1 || !strings.Contains(probs[0].Reason, "ALTER EXTENSION pg_graphql UPDATE while the project runs its current release (it has version 1.6.2)") {
		t.Fatalf("an update is possible: %v", probs)
	}
}

func migrationsArtifact(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, releaseMigrationsDir), 0o755); err != nil {
		t.Fatal(err)
	}
	for n, body := range files {
		if err := os.WriteFile(filepath.Join(dir, releaseMigrationsDir, n), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestReleaseMigrationsBetween(t *testing.T) {
	const old = "20260421000000_pg_graphql-off-by-default.sql"
	up := "-- migrate:up\n\ncreate or replace function extensions.f() returns int language sql as 'select 1';\n\n-- migrate:down\ndrop function extensions.f();\n"
	oldArt := migrationsArtifact(t, map[string]string{old: "-- migrate:up\nselect 1;\n-- migrate:down\n"})
	newArt := migrationsArtifact(t, map[string]string{
		old: "-- migrate:up\nselect 1;\n-- migrate:down\n",
		"20261016000001_search_path_for_supa_functions.sql": up,
		"20260923021047_update_pgrst_watch_triggers.sql":    "-- migrate:up\nselect 2;\n-- migrate:down\n",
		"29990101000000_somebody_elses.sql":                 "-- migrate:up\ndrop table important;\n-- migrate:down\n",
	})
	apply, skipped, err := ReleaseMigrationsBetween(oldArt, newArt)
	if err != nil {
		t.Fatal(err)
	}
	if len(apply) != 2 || apply[0].Name != "20260923021047_update_pgrst_watch_triggers.sql" || apply[1].Name != "20261016000001_search_path_for_supa_functions.sql" {
		t.Fatalf("apply = %+v", apply)
	}
	if strings.Contains(apply[1].SQL, "migrate:") || strings.Contains(apply[1].SQL, "drop function") || !strings.HasPrefix(apply[1].SQL, "create or replace function") {
		t.Fatalf("the up part is %q", apply[1].SQL)
	}
	if len(skipped) != 1 || skipped[0] != "29990101000000_somebody_elses.sql" {
		t.Fatalf("a file nobody reviewed was not left out: skipped %v", skipped)
	}
	// Nothing new, or no directory: nothing to run.
	// The same release: the reviewed files run again (they can), and nothing is left out.
	if a, s, err := ReleaseMigrationsBetween(newArt, newArt); err != nil || len(a) != 2 || len(s) != 0 {
		t.Fatalf("same release: %v %v %v", a, s, err)
	}
	if a, s, err := ReleaseMigrationsBetween(oldArt, t.TempDir()); err != nil || len(a)+len(s) != 0 {
		t.Fatalf("no directory: %v %v %v", a, s, err)
	}
}

// Every statement an upgrade runs from the release's migrations must be one that can run twice.
func TestReviewedUpgradeMigrationsAreNamedAndIdempotent(t *testing.T) {
	for n, why := range upgradeMigrations {
		if why == "" || !strings.HasSuffix(n, ".sql") {
			t.Errorf("%q: %q", n, why)
		}
	}
}

// upgradeWithFollowUps runs a Postgres upgrade between two fake releases whose pg_graphql SQL is
// the same, and returns the harness after it.
func upgradeWithFollowUps(t *testing.T, followErr error) *upHarness {
	t.Helper()
	newArt := gqlArtifact(t, "1.6.3", gqlSQL, "$libdir/pg_graphql")
	h := pgUpgradeHarness(t, newArt, InstalledExtension{Database: "postgres", Name: "pg_graphql", Version: "1.6.2"})
	h.arts.dirs[config.SvcPostgres+" "+oldPG] = gqlArtifact(t, "1.6.2", gqlSQL, "$libdir/pg_graphql")
	// the new release has one migration the old one lacks
	if err := os.MkdirAll(filepath.Join(newArt, releaseMigrationsDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newArt, releaseMigrationsDir, "20261023000000_pgmq_drop_queue_search_path.sql"), []byte("-- migrate:up\nselect 1;\n-- migrate:down\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.plane.followErr = followErr
	return h
}

func TestUpgradeRecordsTheLabelOfAnUnchangedExtensionAndAppliesTheMigrations(t *testing.T) {
	ctx := context.Background()
	h := upgradeWithFollowUps(t, nil)
	el, err := h.e.UpgradeEligibility(ctx, h.ref)
	if err != nil || !el.Eligible || len(el.Extensions) != 0 {
		t.Fatalf("eligibility = %+v, %v", el, err)
	}
	notes := strings.Join(el.Notes, "|")
	if !strings.Contains(notes, "pg_graphql 1.6.2 is the same SQL") || !strings.Contains(notes, "search_path of pgmq.drop_queue") {
		t.Fatalf("the plan does not say what the follow-ups do: %s", notes)
	}
	if _, err := h.e.UpgradeProject(ctx, h.ref, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.plane.followUps) != 1 {
		t.Fatalf("follow-ups ran %d times", len(h.plane.followUps))
	}
	f := h.plane.followUps[0]
	if len(f.Relabels) != 1 || f.Relabels[0].To != "1.6.3" || len(f.Migrations) != 1 {
		t.Fatalf("follow-ups = %+v", f)
	}
	if p := h.project(t); p.Status != registry.StatusActiveHealthy || p.Versions[config.SvcPostgres] != "postgres-17.2.0-r1" {
		t.Fatalf("project = %s %v", p.Status, p.Versions)
	}
}

// A failed follow-up is an event and a warning: the project runs the new release.
func TestFailedFollowUpsDoNotUndoTheUpgrade(t *testing.T) {
	h := upgradeWithFollowUps(t, errors.New("permission denied"))
	if _, err := h.e.UpgradeProject(context.Background(), h.ref, nil); err != nil {
		t.Fatal(err)
	}
	if p := h.project(t); p.Status != registry.StatusActiveHealthy || p.Versions[config.SvcPostgres] != "postgres-17.2.0-r1" {
		t.Fatalf("project = %s %v", p.Status, p.Versions)
	}
	if ev := h.events(t); !strings.Contains(ev, EventUpgradeFollowUpsFailed) || !strings.HasSuffix(ev, "project.upgrade_succeeded") {
		t.Fatalf("events = %s", ev)
	}
}

// No follow-ups, no call: an upgrade of a project with nothing to record does not reach the plane.
func TestUpgradeWithoutFollowUpsDoesNotCallThePlane(t *testing.T) {
	art := fakePostgresArtifact(t, map[string]string{"pg_net": releaseControls["pg_net"]}, []string{"pg_net--0.20.4"}, []string{"pg_net"})
	h := pgUpgradeHarness(t, art, InstalledExtension{Database: "postgres", Name: "pg_net", Version: "0.20.4"})
	if _, err := h.e.UpgradeProject(context.Background(), h.ref, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.plane.followUps) != 0 {
		t.Fatalf("follow-ups = %+v", h.plane.followUps)
	}
}

// pgmq 1.5.1 is plain SQL: its control file names $libdir/pgmq and no release ships that library.
// A project with it must not be refused for a library that never existed, while a library the
// current release shipped and the target drops still is.
func TestExtensionWithoutCompiledCodeNeedsNoLibrary(t *testing.T) {
	mk := func(libs []string, script string) string {
		art := fakePostgresArtifact(t, map[string]string{"pgmq": "default_version = '1.5.1'\nmodule_pathname = '$libdir/pgmq'\n"}, nil, libs)
		if err := os.WriteFile(filepath.Join(art, "share/postgresql/extension/pgmq--1.5.1.sql"), []byte(script), 0o644); err != nil {
			t.Fatal(err)
		}
		return art
	}
	inst := []InstalledExtension{{Database: "postgres", Name: "pgmq", Version: "1.5.1"}}
	plain, withC := "create schema pgmq;\n", "create function pgmq.f() returns int as 'MODULE_PATHNAME', 'f' language c;\n"

	// Neither release ships a library: nothing was running from one.
	if probs, _ := CheckExtensionFilesFrom(mk(nil, plain), mk(nil, plain), inst); len(probs) != 0 {
		t.Fatalf("both releases without a library: %v", probs)
	}
	// The current release is not known: the install script of the installed version says it is plain SQL.
	if probs := CheckExtensionFiles(mk(nil, plain), inst); len(probs) != 0 {
		t.Fatalf("a plain SQL script: %v", probs)
	}
	// The script names the library: still refused.
	if probs := CheckExtensionFiles(mk(nil, withC), inst); len(probs) != 1 || !strings.Contains(probs[0].Reason, "library pgmq") {
		t.Fatalf("compiled code without its library: %v", probs)
	}
	// The current release shipped the library and the target does not: refused, whatever the script says.
	if probs, _ := CheckExtensionFilesFrom(mk([]string{"pgmq"}, plain), mk(nil, plain), inst); len(probs) != 1 {
		t.Fatalf("a dropped library: %v", probs)
	}
}

// A relabel that failed after an upgrade is recorded and tried again by the next upgrade's check, which reads
// the installed version through it: without that the old release has no script for the label that is left and
// the project is refused with a reason ALTER EXTENSION UPDATE cannot fix.
func TestFailedRelabelIsRetriedByTheNextUpgrade(t *testing.T) {
	ctx := context.Background()
	h := upgradeWithFollowUps(t, errors.New("could not connect"))
	h.cfg.StateDir = t.TempDir()
	if _, err := h.e.UpgradeProject(ctx, h.ref, nil); err != nil {
		t.Fatal(err)
	}
	// pg_extension still says 1.6.2 (the plane failed), and the next release ships 1.6.4 with the same SQL.
	const third = "postgres-17.3.0-r0"
	h.arts.dirs[config.SvcPostgres+" "+third] = gqlArtifact(t, "1.6.4", gqlSQL, "$libdir/pg_graphql")
	h.arts.pin(config.SvcPostgres, third)
	el, err := h.e.UpgradeEligibility(ctx, h.ref)
	if err != nil || !el.Eligible || len(el.Extensions) != 0 {
		t.Fatalf("a project with an unrecorded label was refused: %+v, %v", el, err)
	}
	h.plane.followUps, h.plane.followErr = nil, nil
	if _, err := h.e.UpgradeProject(ctx, h.ref, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.plane.followUps) != 1 {
		t.Fatalf("follow-ups ran %d times", len(h.plane.followUps))
	}
	want := []ExtensionRelabel{{Name: "pg_graphql", From: "1.6.2", To: "1.6.3"}, {Name: "pg_graphql", From: "1.6.3", To: "1.6.4"}}
	if got := h.plane.followUps[0].Relabels; len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("relabels = %+v, want %+v", got, want)
	}
	// It worked, so nothing is owed any more.
	if _, err := os.Stat(h.e.pendingFollowUpsPath(h.ref)); !os.IsNotExist(err) {
		t.Fatalf("the record of the failed relabel is still there: %v", err)
	}
}

// The reviewed migrations run on every upgrade of the Postgres release, not only the ones the old release lacked, so
// a migration that failed once is run again.
func TestReviewedMigrationsRunAgainOnTheNextUpgrade(t *testing.T) {
	const f = "20261023000000_pgmq_drop_queue_search_path.sql"
	art := migrationsArtifact(t, map[string]string{f: "-- migrate:up\nselect 1;\n-- migrate:down\n"})
	apply, skipped, err := ReleaseMigrationsBetween(art, art)
	if err != nil || len(apply) != 1 || apply[0].Name != f || len(skipped) != 0 {
		t.Fatalf("apply %+v skipped %v err %v", apply, skipped, err)
	}
}
