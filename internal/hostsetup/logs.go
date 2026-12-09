package hostsetup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/supavise/supavise/internal/fsutil"
	"github.com/supavise/supavise/internal/logs"
)

// LogsUser is the account of the log collector (supavise-logs.service). Its primary group is
// supavise, so that the daemon can read what the collector writes, and it is in systemd-journal,
// which no other account of Supavise is.
const LogsUser = "supavise-logs"

const (
	journalGroup = "systemd-journal"
	// logDirMode is the mode of every directory of the log store: its owner and the supavise group.
	logDirMode = 0o750
	// maxLogDepth bounds how far the repair of the journal directory descends. The store is
	// <ref>/<stream>/<segment>.
	maxLogDepth = 8
)

// logDir is one directory of the log store and who owns it.
type logDir struct {
	path     string
	uid, gid int
	// tree means that a wrong owner of the directory is repaired for everything below it too.
	tree bool
}

// logDirs lists the directories of the store, parents first. The daemon writes gateway and control,
// the collector writes journal.
func logDirs(stateDir string, uid, gid, logsUID int) []logDir {
	return []logDir{
		{path: logs.StoreDir(stateDir), uid: uid, gid: gid},
		{path: logs.GatewayDir(stateDir), uid: uid, gid: gid},
		{path: logs.ControlDir(stateDir), uid: uid, gid: gid},
		{path: logs.JournalDir(stateDir), uid: logsUID, gid: gid, tree: true},
	}
}

func (o *Options) accounts() Accounts {
	if o.Accounts != nil {
		return o.Accounts
	}
	return osAccounts{}
}

// logsStep creates the collector's user and the directories of the log store. Without the supavise
// user (a fresh host, or the unit files of a test directory) it does nothing.
func logsStep(o Options) Step {
	// want lists what is wrong, or says why the step cannot tell or does not apply.
	want := func() (todo []string, why string, err error) {
		uid, gid, ok := o.owner()
		if !ok {
			return nil, "the supavise user does not exist yet", nil
		}
		if _, err := os.Stat(o.StateDir); errors.Is(err, fs.ErrNotExist) {
			return nil, o.StateDir + " does not exist yet", nil
		}
		logsUID, _, exists := o.accounts().UserByName(LogsUser)
		if !exists {
			todo = append(todo, "the user "+LogsUser+" is missing")
		}
		for _, d := range logDirs(o.StateDir, uid, gid, logsUID) {
			fi, err := os.Lstat(d.path)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				todo = append(todo, d.path+" is missing")
			case errors.Is(err, fs.ErrPermission):
				if len(todo) == 0 {
					why = "cannot look inside " + o.StateDir + " without root"
				}
				return todo, why, nil
			case err != nil:
				return nil, "", err
			case !fi.IsDir():
				return nil, "", fmt.Errorf("%s is not a directory", d.path)
			default:
				if fi.Mode().Perm() != logDirMode {
					todo = append(todo, fmt.Sprintf("%s is mode %04o", d.path, fi.Mode().Perm()))
				}
				// Without the collector's user there is no owner to compare the journal with.
				if u, g, ok := fsutil.OwnerOf(d.path); ok && (exists || !d.tree) && (u != d.uid || g != d.gid) {
					todo = append(todo, d.path+" has another owner")
				}
			}
		}
		return todo, "", nil
	}
	return &funcStep{
		id: "logs", title: titleLogs, root: true,
		check: func(context.Context) (Pending, error) {
			todo, why, err := want()
			if err != nil {
				return Pending{}, err
			}
			if why != "" {
				return Pending{Detail: why}, nil
			}
			return Pending{Pending: len(todo) > 0, Detail: strings.Join(todo, "; ")}, nil
		},
		apply: func(ctx context.Context) (Outcome, error) {
			var out Outcome
			uid, gid, ok := o.owner()
			if !ok {
				return out, nil
			}
			if _, err := os.Stat(o.StateDir); errors.Is(err, fs.ErrNotExist) {
				return out, nil
			}
			logsUID, err := o.ensureLogsUser(ctx, gid, &out)
			if err != nil {
				return out, err
			}
			return out, ensureLogDirs(o.StateDir, logDirs(o.StateDir, uid, gid, logsUID), &out)
		},
	}
}

// ensureLogsUser creates the collector's user when it is missing and returns its uid. An account
// that exists is left as it is: the unit names its group and systemd-journal itself.
func (o *Options) ensureLogsUser(ctx context.Context, gid int, out *Outcome) (int, error) {
	if uid, _, ok := o.accounts().UserByName(LogsUser); ok {
		return uid, nil
	}
	args := []string{"--system", "--gid", strconv.Itoa(gid)}
	if _, ok := o.accounts().GroupIDByName(journalGroup); ok {
		args = append(args, "--groups", journalGroup)
	} else {
		out.Warnings = append(out.Warnings, "there is no "+journalGroup+" group, so the log collector cannot read the journal")
	}
	args = append(args, "--home-dir", "/nonexistent", "--no-create-home", "--shell", "/usr/sbin/nologin", LogsUser)
	if _, err := o.runner().Run(ctx, nil, "useradd", args...); err != nil {
		return 0, err
	}
	uid, _, ok := o.accounts().UserByName(LogsUser)
	if !ok {
		return 0, fmt.Errorf("useradd succeeded, but there is no user %s", LogsUser)
	}
	out.Changed = append(out.Changed, "created the user "+LogsUser)
	return uid, nil
}

// ensureLogDirs creates the directories and sets their owner and mode. Converge runs as root, and
// everything below the state directory belongs to accounts that are not (the daemon's, the
// collector's), which could put a link where a directory is expected: every directory is opened
// through its parent, checked to be a real directory, and changed through the open file, never by
// path.
func ensureLogDirs(stateDir string, dirs []logDir, out *Outcome) error {
	state, err := os.OpenRoot(stateDir)
	if err != nil {
		return err
	}
	opened := map[string]*os.Root{filepath.Clean(stateDir): state}
	defer func() {
		for _, r := range opened {
			_ = r.Close()
		}
	}()
	for _, d := range dirs {
		parent := opened[filepath.Dir(d.path)]
		if parent == nil {
			return fmt.Errorf("%s: its parent was not opened", d.path)
		}
		name := filepath.Base(d.path)
		err := parent.Mkdir(name, logDirMode)
		created := err == nil
		if err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		dir, err := openRealDir(parent, name)
		if err != nil {
			return fmt.Errorf("%s: %w", d.path, err)
		}
		opened[d.path] = dir
		changed, err := setOwnerAndMode(dir, d, created)
		if err != nil {
			return fmt.Errorf("%s: %w", d.path, err)
		}
		switch {
		case created:
			out.Changed = append(out.Changed, "created "+d.path)
		case changed:
			out.Changed = append(out.Changed, "set the owner and mode of "+d.path)
		}
	}
	return nil
}

// openRealDir opens the directory name of parent, and refuses a link or anything else, also one
// that was put there between the look and the open.
func openRealDir(parent *os.Root, name string) (*os.Root, error) {
	want, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !want.IsDir() {
		return nil, errors.New("not a directory")
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	got, err := dir.Stat(".")
	if err == nil && !os.SameFile(want, got) {
		err = errors.New("replaced while it was opened")
	}
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

// setOwnerAndMode gives dir the owner and mode d names and reports whether it had to. The journal
// directory of a data volume moved to another instance carries the uid the collector had there, so
// a wrong owner is repaired for what the directory holds as well, before the directory itself: a
// repair that was cut short is then found again.
func setOwnerAndMode(dir *os.Root, d logDir, created bool) (changed bool, err error) {
	f, err := dir.Open(".")
	if err != nil {
		return false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && (int(st.Uid) != d.uid || int(st.Gid) != d.gid) {
		if d.tree {
			if err := chownBelow(dir, d.uid, d.gid, maxLogDepth); err != nil {
				return false, err
			}
		}
		if err := f.Chown(d.uid, d.gid); err != nil {
			return false, err
		}
		changed = true
	}
	// A directory just made has the mode the umask left of logDirMode.
	if created || fi.Mode().Perm() != logDirMode {
		if err := f.Chmod(logDirMode); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

// chownBelow gives uid and gid to everything inside dir. A symbolic link changes owner itself and
// is not followed, and a file with more than one name is left alone: the store makes no hard links,
// so the other name may be a file outside it. What disappears on the way (a collector that is
// running prunes) is skipped.
func chownBelow(dir *os.Root, uid, gid, depth int) error {
	f, err := dir.Open(".")
	if err != nil {
		return err
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return err
	}
	for _, name := range names {
		err := chownEntry(dir, name, uid, gid, depth)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func chownEntry(dir *os.Root, name string, uid, gid, depth int) error {
	fi, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
			return nil
		}
		return dir.Lchown(name, uid, gid)
	}
	if depth <= 0 {
		return nil
	}
	sub, err := openRealDir(dir, name)
	if err != nil {
		return err
	}
	defer sub.Close()
	if err := chownBelow(sub, uid, gid, depth-1); err != nil {
		return err
	}
	f, err := sub.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Chown(uid, gid)
}
