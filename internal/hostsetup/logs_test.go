package hostsetup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/supavise/supavise/internal/fsutil"
	"github.com/supavise/supavise/internal/logs"
)

// freshHost is a host without the collector's user, whose useradd creates it with the given ids.
func freshHost(t *testing.T, uid, gid int) (*host, *fakeAccounts) {
	t.Helper()
	h := newHost(t)
	a := hostAccounts()
	delete(a.users, LogsUser)
	h.opts.Accounts = a
	h.runner.do = func(name string, _ []string) ([]byte, error) {
		if name == "useradd" {
			a.users[LogsUser] = [2]int{uid, gid}
		}
		return nil, nil
	}
	return h, a
}

func storeDirs(state string) []string {
	return []string{logs.StoreDir(state), logs.GatewayDir(state), logs.ControlDir(state), logs.JournalDir(state)}
}

func TestLogsStepCreatesTheUserAndTheStoreOnce(t *testing.T) {
	ctx := context.Background()
	h, _ := freshHost(t, os.Getuid(), os.Getgid())
	s := logsStep(h.opts)
	p, err := s.Check(ctx)
	if err != nil || !p.Pending || !strings.Contains(p.Detail, "the user supavise-logs is missing") || !strings.Contains(p.Detail, "journal is missing") {
		t.Fatalf("check = %+v, %v", p, err)
	}
	if len(h.runner.calls) != 0 {
		t.Fatalf("the check ran %v", h.runner.calls)
	}
	o, err := s.Apply(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Changed) != 5 || o.Changed[0] != "created the user supavise-logs" || len(o.Warnings) != 0 || o.Reload {
		t.Fatalf("apply = %+v", o)
	}
	want := "useradd --system --gid " + strconv.Itoa(os.Getgid()) + " --groups systemd-journal --home-dir /nonexistent --no-create-home --shell /usr/sbin/nologin supavise-logs"
	if len(h.runner.calls) != 1 || h.runner.calls[0] != want {
		t.Fatalf("calls = %q", h.runner.calls)
	}
	for _, d := range storeDirs(h.state) {
		fi, err := os.Lstat(d)
		if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o750 {
			t.Errorf("%s: %v, %v", d, fi, err)
		}
	}
	if p, err := s.Check(ctx); err != nil || p.Pending {
		t.Fatalf("check after apply = %+v, %v", p, err)
	}
	if o, err := s.Apply(ctx); err != nil || len(o.Changed) != 0 || len(h.runner.calls) != 1 {
		t.Fatalf("second apply = %+v, %v, calls %q", o, err, h.runner.calls)
	}
}

func TestLogsStepRepairsTheMode(t *testing.T) {
	ctx := context.Background()
	h := newHost(t)
	s := logsStep(h.opts)
	if _, err := s.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	control := logs.ControlDir(h.state)
	if err := os.Chmod(control, 0o777); err != nil {
		t.Fatal(err)
	}
	if p, err := s.Check(ctx); err != nil || !p.Pending || !strings.Contains(p.Detail, "control is mode 0777") {
		t.Fatalf("check = %+v, %v", p, err)
	}
	o, err := s.Apply(ctx)
	if err != nil || len(o.Changed) != 1 || o.Changed[0] != "set the owner and mode of "+control {
		t.Fatalf("apply = %+v, %v", o, err)
	}
	if fi, _ := os.Stat(control); fi.Mode().Perm() != 0o750 {
		t.Errorf("mode = %v", fi.Mode())
	}
}

// otherGroup is a group of the test's user besides gid: without root, a change of group is the one
// change of ownership a test can make and read back.
func otherGroup(t *testing.T, gid int) int {
	t.Helper()
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, g := range groups {
		if g != gid && os.Chown(probe, -1, g) == nil {
			return g
		}
	}
	t.Skip("the user has no second group to give files to")
	return 0
}

func groupOf(t *testing.T, path string) int {
	t.Helper()
	_, g, ok := fsutil.OwnerOf(path)
	if !ok {
		t.Fatalf("no owner of %s", path)
	}
	return g
}

// A data volume moved to another instance carries the collector's old ids: the journal directory's
// owner differs, and everything in it is given to this host's, without following a link out of it.
func TestLogsStepRepairsTheOwnerOfTheJournalTree(t *testing.T) {
	ctx := context.Background()
	h := newHost(t)
	if _, err := logsStep(h.opts).Apply(ctx); err != nil {
		t.Fatal(err)
	}
	old := groupOf(t, logs.JournalDir(h.state))
	next := otherGroup(t, old)

	stream := filepath.Join(logs.JournalDir(h.state), "abcdefghijklmnopqrst", "postgres_logs")
	segment := filepath.Join(stream, "2026120800-1.jsonl")
	gatewayFile := filepath.Join(logs.GatewayDir(h.state), "kept")
	outside := filepath.Join(h.state, "projects")
	secret := filepath.Join(outside, "secret")
	for _, d := range []string{stream, outside} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{segment, gatewayFile, secret} {
		if err := os.WriteFile(f, []byte("{}\n"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(f, -1, old); err != nil {
			t.Fatal(err)
		}
	}
	// One link out by an absolute path and one by a relative path that stays under the state
	// directory.
	for link, target := range map[string]string{
		filepath.Join(logs.JournalDir(h.state), "abs"): outside,
		filepath.Join(stream, "rel"):                   "../../../../projects",
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}

	h.opts.Owner = func() (int, int, bool) { return os.Getuid(), next, true }
	s := logsStep(h.opts)
	if p, err := s.Check(ctx); err != nil || !p.Pending || !strings.Contains(p.Detail, "journal has another owner") {
		t.Fatalf("check = %+v, %v", p, err)
	}
	o, err := s.Apply(ctx)
	if err != nil || len(o.Changed) != 4 {
		t.Fatalf("apply = %+v, %v", o, err)
	}
	for _, path := range append(storeDirs(h.state), stream, filepath.Dir(stream), segment) {
		if g := groupOf(t, path); g != next {
			t.Errorf("%s has group %d, want %d", path, g, next)
		}
	}
	// Only the journal is walked, and no link leads the walk out of it.
	for _, path := range []string{gatewayFile, outside, secret} {
		if g := groupOf(t, path); g != old {
			t.Errorf("%s changed group to %d", path, g)
		}
	}
	if p, err := s.Check(ctx); err != nil || p.Pending {
		t.Fatalf("check after apply = %+v, %v", p, err)
	}
}

// A hard link in the journal is a second name of a file that may live anywhere on the volume. The
// store makes none, so the repair, which runs as root, leaves such a file's owner alone.
func TestLogsStepLeavesAHardLinkedFileAlone(t *testing.T) {
	ctx := context.Background()
	h := newHost(t)
	if _, err := logsStep(h.opts).Apply(ctx); err != nil {
		t.Fatal(err)
	}
	old := groupOf(t, logs.JournalDir(h.state))
	next := otherGroup(t, old)

	outside := filepath.Join(h.state, "outside")
	stream := filepath.Join(logs.JournalDir(h.state), "abcdefghijklmnopqrst", "postgres_logs")
	if err := os.MkdirAll(stream, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("not a log"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(outside, -1, old); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(stream, "2026120800-1.jsonl")
	if err := os.Link(outside, linked); err != nil {
		t.Fatal(err)
	}

	h.opts.Owner = func() (int, int, bool) { return os.Getuid(), next, true }
	if _, err := logsStep(h.opts).Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if g := groupOf(t, stream); g != next {
		t.Errorf("the directory beside the link has group %d, want %d", g, next)
	}
	if g := groupOf(t, outside); g != old {
		t.Errorf("a file linked into the journal changed group to %d", g)
	}
}

// The daemon and the collector can write below the state directory. A link they put where converge
// expects a directory is refused, and what it points at keeps its mode.
func TestLogsStepRefusesALink(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"logstore", "logstore/journal"} {
		h := newHost(t)
		target := t.TempDir()
		if err := os.Chmod(target, 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(h.state, name)
		if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		s := logsStep(h.opts)
		if _, err := s.Check(ctx); err == nil {
			t.Errorf("%s: the check accepted a link", name)
		}
		if _, err := s.Apply(ctx); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Errorf("%s: apply = %v", name, err)
		}
		if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: the target's mode is %v", name, fi.Mode())
		}
		if ents, _ := os.ReadDir(target); len(ents) != 0 {
			t.Errorf("%s: something was written into the target: %v", name, ents)
		}
	}
}

// Without the supavise user (a test directory of unit files, a host before the installer) nothing is
// created, the collector's user included.
func TestLogsStepWithoutTheSupaviseUser(t *testing.T) {
	ctx := context.Background()
	h, _ := freshHost(t, os.Getuid(), os.Getgid())
	h.opts.Owner = nil
	s := logsStep(h.opts)
	if p, err := s.Check(ctx); err != nil || p.Pending || !strings.Contains(p.Detail, "does not exist") {
		t.Fatalf("check = %+v, %v", p, err)
	}
	if o, err := s.Apply(ctx); err != nil || len(o.Changed) != 0 {
		t.Fatalf("apply = %+v, %v", o, err)
	}
	if _, err := os.Lstat(logs.StoreDir(h.state)); !errors.Is(err, os.ErrNotExist) || len(h.runner.calls) != 0 {
		t.Errorf("something was done: %v, %q", err, h.runner.calls)
	}
}

// `--check` needs no root: a state directory it cannot look into is said, not reported pending, but
// a missing user is seen by anyone.
func TestLogsStepCheckWithoutRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root sees everything")
	}
	ctx := context.Background()
	h := newHost(t)
	if err := os.MkdirAll(logs.StoreDir(h.state), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(h.state, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(h.state, 0o750) })
	h.opts.Geteuid = func() int { return 1000 }
	p, err := logsStep(h.opts).Check(ctx)
	if err != nil || p.Pending || !strings.Contains(p.Detail, "without root") {
		t.Fatalf("check = %+v, %v", p, err)
	}
	delete(h.opts.Accounts.(*fakeAccounts).users, LogsUser)
	p, err = logsStep(h.opts).Check(ctx)
	if err != nil || !p.Pending || !strings.Contains(p.Detail, "supavise-logs is missing") {
		t.Fatalf("check without the user = %+v, %v", p, err)
	}
}

func TestLogsStepUserFailures(t *testing.T) {
	ctx := context.Background()

	// A useradd that fails fails the step.
	h, _ := freshHost(t, 0, 0)
	h.runner.do = func(string, []string) ([]byte, error) {
		return nil, &ExitError{Command: "useradd", Code: 1, Err: errors.New("exit status 1")}
	}
	if _, err := logsStep(h.opts).Apply(ctx); err == nil || !strings.Contains(err.Error(), "useradd") {
		t.Errorf("apply = %v", err)
	}

	// A host without systemd-journal gets the user without it, and is told.
	h, a := freshHost(t, os.Getuid(), os.Getgid())
	delete(a.gids, journalGroup)
	o, err := logsStep(h.opts).Apply(ctx)
	if err != nil || len(o.Warnings) != 1 || h.runner.ran("useradd") != 1 || strings.Contains(h.runner.calls[0], "--groups") {
		t.Errorf("apply = %+v, %v, calls %q", o, err, h.runner.calls)
	}
}

// The unit's data-mount drop-in comes with the others: it binds directories of the state volume.
func TestLogCollectorWaitsForTheDataVolume(t *testing.T) {
	data, etc := mountUnits()
	for _, list := range [][]string{data, etc} {
		var found bool
		for _, u := range list {
			found = found || u == "supavise-logs.service"
		}
		if !found {
			t.Errorf("supavise-logs.service is not among %v", list)
		}
	}
}
