package lifecycle

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/registry"
)

// A Postgres upgrade swaps the binaries under an existing data directory, and the extensions
// created in the project's databases stay as they are: their catalog rows name a version, and
// their functions name a shared library. A release that no longer ships that library, or drops
// the SQL of that version, leaves the extension broken while the cluster itself starts and
// answers. Three checks stand in the way:
//
//   - planning (eligibility) and again before anything is touched: every installed extension
//     must exist in the target release with its library and a path to its default version
//     (CheckExtensionFiles);
//   - after the new cluster starts and before the upgrade is recorded: the library of every
//     function an extension owns must load and export that function (VerifyExtensions);
//     a failure rolls the upgrade back.
//
// An upgrade never runs ALTER EXTENSION UPDATE: an extension keeps its version, and the owner
// updates it afterwards, once the project is on the new release. The base backup taken first is
// the way back.
//
// One exception is a version label, not an update. A release may rename an extension's default
// version without changing its SQL (pg_graphql 1.6.2 -> 1.6.3: the Rust code changed, the SQL
// script is byte for byte the same, and the library is loaded by an unversioned name), and ship
// no script for the old label, so ALTER EXTENSION UPDATE has nothing to run. When the project's
// current release and the target release both ship the install script of the two versions, the
// two scripts are identical and both controls name the same unversioned library, the check
// accepts the extension and the upgrade records the new label in pg_extension once the new
// cluster has started and its libraries load (ExtensionRelabel, ApplyUpgradeFollowUps). Nothing
// is dropped or recreated, so grants, comments and dependent objects stay as they are.

// InstalledExtension is one extension created in one database of a project's cluster.
type InstalledExtension struct {
	Database string
	Name     string
	Version  string
}

// ExtensionProblem is an installed extension that a Postgres release cannot serve.
type ExtensionProblem struct {
	Name      string
	Version   string
	Databases []string
	Reason    string
}

func (p ExtensionProblem) String() string {
	return fmt.Sprintf("%s %s (%s): %s", p.Name, p.Version, strings.Join(p.Databases, ", "), p.Reason)
}

// ExtensionInspector is the optional Plane capability behind the extension checks of an upgrade
// that changes the Postgres release (PostgresPlane has it; a plane without it skips them).
type ExtensionInspector interface {
	// Extensions lists the extensions created in every database of p's running cluster.
	Extensions(ctx context.Context, p *registry.Project) ([]InstalledExtension, error)
	// VerifyExtensions loads the library of every function the installed extensions own and
	// returns an error naming those that fail.
	VerifyExtensions(ctx context.Context, p *registry.Project) error
	// ApplyUpgradeFollowUps runs the catalog steps an upgrade that changed the Postgres release
	// owes the project once the new cluster is up (UpgradeFollowUps), as supabase_admin.
	ApplyUpgradeFollowUps(ctx context.Context, p *registry.Project, f UpgradeFollowUps) error
}

// extensionDirs and libDirs are where a Postgres artifact keeps control and script files, and
// shared libraries.
var (
	extensionDirs = []string{"share/postgresql/extension", "share/extension"}
	libDirs       = []string{"lib", "lib/postgresql"}
	libSuffixes   = []string{".so", ".dylib"}
)

// ExtensionRelabel is a version label that an upgrade records without running any SQL: the
// extension Name installed at version From is the same code and SQL as the target release's
// version To.
type ExtensionRelabel struct {
	Name, From, To string
}

// CheckExtensionFiles checks installed against the Postgres artifact at art, from its files. For
// each extension it needs the control file, a library for the version (module_pathname, or the
// versioned name <extension>-<version> that extensions built without one use), and the version's
// own script or a chain of update scripts from it to the release's default version. Problems are
// merged across databases and sorted by extension.
func CheckExtensionFiles(art string, installed []InstalledExtension) []ExtensionProblem {
	probs, _ := CheckExtensionFilesFrom("", art, installed)
	return probs
}

// CheckExtensionFilesFrom is CheckExtensionFiles for an upgrade from the release at oldArt (the
// directory of the project's current Postgres artifact; "" when it is not known). With it, an
// extension whose installed version has no script and no update path in art is still accepted when
// it only carries another label there (see the comment at the top of this file), and the label to
// record is returned.
func CheckExtensionFilesFrom(oldArt, art string, installed []InstalledExtension) ([]ExtensionProblem, []ExtensionRelabel) {
	c := &extChecker{art: art, extDir: firstDir(art, extensionDirs), libs: libNames(art)}
	c.scripts = scanScripts(c.extDir)
	if oldArt != "" {
		c.oldDir = firstDir(oldArt, extensionDirs)
		c.oldLibs = libNames(oldArt)
	}
	found := map[string]*ExtensionProblem{}
	relabels := map[ExtensionRelabel]bool{}
	for _, x := range installed {
		reason, relabel := c.reason(x)
		if relabel != nil {
			relabels[*relabel] = true
		}
		if reason == "" {
			continue
		}
		key := x.Name + "\x00" + x.Version
		pr := found[key]
		if pr == nil {
			pr = &ExtensionProblem{Name: x.Name, Version: x.Version, Reason: reason}
			found[key] = pr
		}
		pr.Databases = append(pr.Databases, x.Database)
	}
	out := make([]ExtensionProblem, 0, len(found))
	for _, pr := range found {
		sort.Strings(pr.Databases)
		out = append(out, *pr)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Version < out[j].Version
	})
	var rl []ExtensionRelabel
	for r := range relabels {
		rl = append(rl, r)
	}
	sort.Slice(rl, func(i, j int) bool {
		if rl[i].Name != rl[j].Name {
			return rl[i].Name < rl[j].Name
		}
		return rl[i].From < rl[j].From
	})
	return out, rl
}

func firstDir(art string, rel []string) string {
	for _, r := range rel {
		if fi, err := os.Stat(filepath.Join(art, r)); err == nil && fi.IsDir() {
			return filepath.Join(art, r)
		}
	}
	return filepath.Join(art, rel[0])
}

// libNames returns the shared libraries of the artifact by name without the suffix.
func libNames(art string) map[string]bool {
	out := map[string]bool{}
	for _, d := range libDirs {
		es, err := os.ReadDir(filepath.Join(art, d))
		if err != nil {
			continue
		}
		for _, e := range es {
			for _, suf := range libSuffixes {
				if strings.HasSuffix(e.Name(), suf) {
					out[strings.TrimSuffix(e.Name(), suf)] = true
				}
			}
		}
	}
	return out
}

// extScripts are the SQL scripts of one extension: full[v] is an install script of version v,
// edges[a] the versions an update script moves a to.
type extScripts struct {
	full  map[string]bool
	edges map[string][]string
}

func scanScripts(dir string) map[string]*extScripts {
	out := map[string]*extScripts{}
	es, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, e := range es {
		base, ok := strings.CutSuffix(e.Name(), ".sql")
		if !ok {
			continue
		}
		parts := strings.Split(base, "--")
		if len(parts) < 2 || len(parts) > 3 {
			continue
		}
		s := out[parts[0]]
		if s == nil {
			s = &extScripts{full: map[string]bool{}, edges: map[string][]string{}}
			out[parts[0]] = s
		}
		if len(parts) == 2 {
			s.full[parts[1]] = true
		} else {
			s.edges[parts[1]] = append(s.edges[parts[1]], parts[2])
		}
	}
	return out
}

// reaches reports whether a chain of update scripts leads from version from to version to.
func (s *extScripts) reaches(from, to string) bool {
	seen := map[string]bool{from: true}
	queue := []string{from}
	for len(queue) > 0 {
		v := queue[0]
		queue = queue[1:]
		if v == to {
			return true
		}
		for _, next := range s.edges[v] {
			if !seen[next] {
				seen[next] = true
				queue = append(queue, next)
			}
		}
	}
	return false
}

// parseControl reads the key = 'value' lines of an extension control file.
func parseControl(b []byte) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), "'\"")
	}
	return out
}

// extChecker holds what one check reads from the artifacts.
type extChecker struct {
	art, extDir string
	// oldDir is the extension directory of the project's current release, "" when unknown.
	oldDir  string
	libs    map[string]bool
	oldLibs map[string]bool // the libraries of the current release; nil when it is not known
	scripts map[string]*extScripts
}

// needsLib reports whether the target release has to ship the library lib for x. When the current
// release is known the answer is what the project already does: it needs the library if the
// current release ships it, and runs without one if it does not (pgmq 1.5.1 is plain SQL, and its
// control file still names $libdir/pgmq, which no release ships). When it is not known, an
// extension whose control file names a library (scan) and whose installed version's install script
// mentions no library is plain SQL too. A wrong guess is caught after the start: VerifyExtensions
// fails on a C function whose library is missing, and the upgrade rolls back.
func (c *extChecker) needsLib(x InstalledExtension, lib string, scan bool) bool {
	if c.oldLibs != nil {
		return c.oldLibs[lib]
	}
	if scan {
		if raw, err := os.ReadFile(filepath.Join(c.extDir, x.Name+"--"+x.Version+".sql")); err == nil {
			return bytes.Contains(raw, []byte("MODULE_PATHNAME")) || bytes.Contains(raw, []byte("$libdir"))
		}
	}
	return true
}

// sameSurface reports whether the install script of version from in the current release and the one
// of version to in the target release are the same bytes, and both controls load the same library
// by one unversioned name. Then the target release's code runs the extension as it is, and only
// the version label differs.
func (c *extChecker) sameSurface(name, from, to string, newCtl map[string]string) bool {
	if c.oldDir == "" {
		return false
	}
	rawCtl, err := os.ReadFile(filepath.Join(c.oldDir, name+".control"))
	if err != nil {
		return false
	}
	mp := newCtl["module_pathname"]
	if mp == "" || parseControl(rawCtl)["module_pathname"] != mp {
		return false
	}
	oldSQL, err := os.ReadFile(filepath.Join(c.oldDir, name+"--"+from+".sql"))
	if err != nil {
		return false
	}
	newSQL, err := os.ReadFile(filepath.Join(c.extDir, name+"--"+to+".sql"))
	return err == nil && bytes.Equal(oldSQL, newSQL)
}

// noPathReason is the reason for an installed version the target release cannot reach. It names
// ALTER EXTENSION UPDATE only where that can work: the current release has a newer version than the
// installed one.
func (c *extChecker) noPathReason(name, v, def string) string {
	oldDef := ""
	if c.oldDir != "" {
		if raw, err := os.ReadFile(filepath.Join(c.oldDir, name+".control")); err == nil {
			oldDef = parseControl(raw)["default_version"]
		}
	}
	switch {
	case oldDef != "" && oldDef != v:
		return fmt.Sprintf("the target release has no script for version %s and no update path from it to %s; run ALTER EXTENSION %s UPDATE while the project runs its current release (it has version %s)", v, def, name, oldDef)
	case oldDef == v:
		return fmt.Sprintf("the target release has no script for version %s and no update path from it to %s, and the project's current release has no newer version, so ALTER EXTENSION %s UPDATE cannot help; either stay on the current release, or recreate the extension on the new one (DROP EXTENSION %s, without CASCADE so that it stops if anything depends on it, then CREATE EXTENSION %s; the extension's own objects and data are dropped with it)", v, def, name, name, name)
	}
	return fmt.Sprintf("the target release has no script for version %s and no update path from it to %s; if the project's current release has a newer version, run ALTER EXTENSION %s UPDATE while it runs that release", v, def, name)
}

// reason is why x cannot run on the target release, "" when it can. A non-nil relabel says that it
// can once its version label is recorded.
func (c *extChecker) reason(x InstalledExtension) (string, *ExtensionRelabel) {
	raw, err := os.ReadFile(filepath.Join(c.extDir, x.Name+".control"))
	if err != nil {
		return "the target release does not ship this extension", nil
	}
	ctl := parseControl(raw)
	def := ctl["default_version"]
	var relabel *ExtensionRelabel
	if s := c.scripts[x.Name]; x.Version != def && !(s != nil && (s.full[x.Version] || s.reaches(x.Version, def))) {
		if !c.sameSurface(x.Name, x.Version, def, ctl) {
			return c.noPathReason(x.Name, x.Version, def), nil
		}
		relabel = &ExtensionRelabel{Name: x.Name, From: x.Version, To: def}
	}
	if mp := ctl["module_pathname"]; mp != "" {
		if filepath.IsAbs(mp) {
			return "", relabel
		}
		lib := strings.TrimPrefix(mp, "$libdir/")
		if !c.libs[lib] && c.needsLib(x, lib, true) {
			return fmt.Sprintf("the target release does not ship the library %s", lib), nil
		}
		return "", relabel
	}
	// Without module_pathname an extension is either SQL only or built in "versioned shared-object
	// mode", where its functions name a library with the version in its file name.
	versioned := false
	for l := range c.libs {
		if strings.HasPrefix(l, x.Name+"-") {
			versioned = true
			break
		}
	}
	if versioned && !c.libs[x.Name+"-"+x.Version] && c.needsLib(x, x.Name+"-"+x.Version, false) {
		return fmt.Sprintf("the target release does not ship the library %s-%s that this version uses", x.Name, x.Version), nil
	}
	return "", relabel
}

// postgresArtifactDir finds the Postgres artifact of tag: the node's pin, or by tag.
func (e *Engine) postgresArtifactDir(tag string) (string, error) {
	if pin, err := e.arts.Tag(config.SvcPostgres); err == nil && pin == tag {
		return e.arts.Dir(config.SvcPostgres)
	}
	if ta, ok := e.arts.(TagArtifacts); ok {
		return ta.DirFor(config.SvcPostgres, tag)
	}
	return "", fmt.Errorf("the artifact store cannot find %s by tag", tag)
}

// extensionCheck is the outcome of checking a project's extensions, and the catalog steps the
// target release owes it, against a changed Postgres release.
type extensionCheck struct {
	Problems []ExtensionProblem
	// FollowUps are run once the new cluster is up (ApplyUpgradeFollowUps).
	FollowUps UpgradeFollowUps
}

// extensionProblems checks the extensions installed in p's databases against the Postgres release
// in to. Nothing to check (the release stays, or the plane cannot list extensions) returns nil.
// An error means the check could not be made: planning notes it, and the upgrade itself fails
// closed on it.
func (e *Engine) extensionProblems(ctx context.Context, p *registry.Project, to map[string]string) (*extensionCheck, error) {
	cur, err := e.EffectiveVersions(p)
	if err != nil {
		return nil, err
	}
	tag := to[config.SvcPostgres]
	if tag == "" || tag == cur[config.SvcPostgres] {
		return nil, nil
	}
	insp, ok := e.plane.(ExtensionInspector)
	if !ok {
		return nil, nil
	}
	art, err := e.postgresArtifactDir(tag)
	if err != nil {
		return nil, fmt.Errorf("the PostgreSQL release %s is not on disk yet: %w", ShortVersion(config.SvcPostgres, tag), err)
	}
	installed, err := insp.Extensions(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("list the installed extensions: %w", err)
	}
	// The project's current release is the other half of the comparison. Without it (its files
	// are gone) nothing can be proven equal, and the check is the strict one.
	oldArt, oerr := e.postgresArtifactDir(cur[config.SvcPostgres])
	if fi, serr := os.Stat(oldArt); oerr != nil || serr != nil || !fi.IsDir() {
		oldArt = ""
	}
	installed, pending := throughPending(installed, e.readPendingRelabels(p.Ref))
	probs, relabels := CheckExtensionFilesFrom(oldArt, art, installed)
	out := &extensionCheck{Problems: probs}
	out.FollowUps.Relabels = append(pending, relabels...)
	if oldArt != "" {
		out.FollowUps.Migrations, out.FollowUps.SkippedMigrations, err = ReleaseMigrationsBetween(oldArt, art)
		if err != nil {
			return nil, fmt.Errorf("read the migrations of the PostgreSQL release: %w", err)
		}
	}
	return out, nil
}

func describeProblems(ps []ExtensionProblem) string {
	parts := make([]string, len(ps))
	for i, p := range ps {
		parts[i] = p.String()
	}
	return strings.Join(parts, "; ")
}

// Extensions implements ExtensionInspector.
func (pl *PostgresPlane) Extensions(ctx context.Context, p *registry.Project) ([]InstalledExtension, error) {
	var out []InstalledExtension
	err := pl.eachDatabase(ctx, p, func(ctx context.Context, db string, c *pgx.Conn) error {
		rows, err := c.Query(ctx, `select extname, extversion from pg_extension order by 1`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			x := InstalledExtension{Database: db}
			if err := rows.Scan(&x.Name, &x.Version); err != nil {
				return err
			}
			out = append(out, x)
		}
		return rows.Err()
	})
	return out, err
}

// VerifyExtensions implements ExtensionInspector. fmgr_c_validator is the validator Postgres
// runs when a C function is created: it loads the function's library and looks up its symbol, so
// a library the release dropped, one built for another server version and a function the new
// library no longer exports all fail here. (LOAD would not do: pg_cron and pg_net refuse to be
// loaded outside shared_preload_libraries, and a loaded library says nothing about its symbols.)
func (pl *PostgresPlane) VerifyExtensions(ctx context.Context, p *registry.Project) error {
	var bad []string
	err := pl.eachDatabase(ctx, p, func(ctx context.Context, db string, c *pgx.Conn) error {
		rows, err := c.Query(ctx, `select e.extname, p.proname, p.oid::int8
			from pg_proc p
			join pg_language l on l.oid = p.prolang and l.lanname = 'c'
			join pg_depend d on d.classid = 'pg_proc'::regclass and d.objid = p.oid and d.deptype = 'e'
			join pg_extension e on e.oid = d.refobjid
			order by 1, 2`)
		if err != nil {
			return err
		}
		type fn struct {
			ext, name string
			oid       int64
		}
		var fns []fn
		for rows.Next() {
			var f fn
			if err := rows.Scan(&f.ext, &f.name, &f.oid); err != nil {
				rows.Close()
				return err
			}
			fns = append(fns, f)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		failed := map[string]bool{}
		for _, f := range fns {
			if failed[f.ext] {
				continue
			}
			if _, err := c.Exec(ctx, `select pg_catalog.fmgr_c_validator($1::int8::oid)`, f.oid); err != nil {
				failed[f.ext] = true
				bad = append(bad, fmt.Sprintf("%s in %s: %s: %v", f.ext, db, f.name, err))
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(bad) > 0 {
		return fmt.Errorf("extension code does not load on the new release: %s", strings.Join(bad, "; "))
	}
	return nil
}

// eachDatabase runs f on a connection to every database of p's cluster that accepts
// connections, as the superuser the cluster trusts on its socket.
func (pl *PostgresPlane) eachDatabase(ctx context.Context, p *registry.Project, f func(ctx context.Context, db string, c *pgx.Conn) error) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	pp := pl.paths(p)
	c, err := connect(ctx, socketDSN(pp, "postgres"))
	if err != nil {
		return err
	}
	rows, err := c.Query(ctx, `select datname from pg_database where datallowconn and not datistemplate order by 1`)
	if err != nil {
		_ = c.Close(context.WithoutCancel(ctx))
		return err
	}
	var dbs []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			rows.Close()
			_ = c.Close(context.WithoutCancel(ctx))
			return err
		}
		dbs = append(dbs, d)
	}
	rows.Close()
	_ = c.Close(context.WithoutCancel(ctx))
	if err := rows.Err(); err != nil {
		return err
	}
	for _, db := range dbs {
		dc, err := connect(ctx, socketDSN(pp, db))
		if err != nil {
			return fmt.Errorf("database %s: %w", db, err)
		}
		err = f(ctx, db, dc)
		_ = dc.Close(context.WithoutCancel(ctx))
		if err != nil {
			return fmt.Errorf("database %s: %w", db, err)
		}
	}
	return nil
}
