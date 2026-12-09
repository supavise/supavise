package logs

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/supavise/supavise/internal/fsutil"
)

// The layout under the state directory. Records are in
// <state_dir>/logstore/{gateway,journal}/<ref>/<stream>/; the daemon writes gateway and control,
// the collector writes journal. The two class directories are separate so that a flood of requests
// cannot push out what the services logged.
//
// The journal root also holds status.json, cursor.json and backlog.json (the place of the second
// pass over what lies far behind), and after a crash their temporary files (.status.json.*,
// .cursor.json.*, .backlog.json.*): none of these is a project. The collector's user owns that tree,
// so whoever walks it from another process follows no symbolic link and reads regular files only,
// without waiting on a pipe.

// StoreDir is the root of everything the log feature keeps.
func StoreDir(stateDir string) string { return filepath.Join(stateDir, "logstore") }

// GatewayDir holds the records the daemon writes.
func GatewayDir(stateDir string) string { return filepath.Join(StoreDir(stateDir), "gateway") }

// JournalDir holds the records the collector writes, with its status and cursor files.
func JournalDir(stateDir string) string { return filepath.Join(StoreDir(stateDir), "journal") }

// ControlDir holds what the daemon tells the collector.
func ControlDir(stateDir string) string { return filepath.Join(StoreDir(stateDir), "control") }

// ControlPath is the file of Control.
func ControlPath(stateDir string) string { return filepath.Join(ControlDir(stateDir), "control.json") }

// StatusPath is the file of Status.
func StatusPath(stateDir string) string { return filepath.Join(JournalDir(stateDir), "status.json") }

// CursorPath is where the collector keeps its place in the journal.
func CursorPath(stateDir string) string { return filepath.Join(JournalDir(stateDir), "cursor.json") }

// FileVersion is the V of Control and Status. A reader refuses any other.
const FileVersion = 1

// Control is what the daemon tells the collector: control/control.json, written every 5 seconds.
// The collector reads no config file, no registry and no project secret, and nothing in here
// reaches the arguments of journalctl.
type Control struct {
	V int `json:"v"`
	// Generated is the time of the registry read the file was built from. The file is not
	// rewritten when the read fails.
	Generated time.Time `json:"generated"`
	Enabled   bool      `json:"enabled"`
	NodeID    string    `json:"node_id,omitempty"`
	// Refs are the registered projects. Identifiers maps the ref of a replica on this node to its
	// identifier.
	Refs        []string          `json:"refs"`
	Identifiers map[string]string `json:"identifiers,omitempty"`
	// RetentionSeconds, MaxProjectBytes and MaxTotalBytes bound the journal class.
	RetentionSeconds int64 `json:"retention_seconds"`
	MaxProjectBytes  int64 `json:"max_project_bytes"`
	MaxTotalBytes    int64 `json:"max_total_bytes"`
	// PoolerJSON reports that the connection pooler on this server writes structured logs, and
	// PoolerJSONSince since when: the start of the running pooler. A pooler that wrote text
	// printed the names clients send as they are, and what it printed then is still in the
	// journal, where it can read as any project's JSON: no pooler line older than
	// PoolerJSONSince is parsed. Without both, the pooler is not collected.
	PoolerJSON      bool      `json:"pooler_json"`
	PoolerJSONSince time.Time `json:"pooler_json_since"`
}

// PoolerStructured reports that the pooler's lines can be collected: it writes JSON, and since
// when is known.
func (c Control) PoolerStructured() bool { return c.PoolerJSON && !c.PoolerJSONSince.IsZero() }

// Status is what the collector tells the daemon: journal/status.json, written every 5 seconds.
type Status struct {
	V       int       `json:"v"`
	Updated time.Time `json:"updated"`
	// Following reports a healthy follow of the journal; Reason says why there is none.
	Following bool   `json:"following"`
	Reason    string `json:"reason,omitempty"`
	// Dropped counts records lost to a limit, Rejected lines that were not accepted.
	Dropped  int64 `json:"dropped,omitempty"`
	Rejected int64 `json:"rejected,omitempty"`
}

// Both files are readable by the group the daemon and the collector share, and no one else.
const contractMode = 0o640

// maxContractFile bounds what a reader takes in: the other process wrote the file.
const maxContractFile = 4 << 20

// WriteControl replaces the control file at path; a reader never sees half of it. V is set.
func WriteControl(path string, c Control) error {
	c.V = FileVersion
	return fsutil.WriteJSON(path, c, contractMode, fsutil.Options{})
}

// ReadControl reads the control file at path. A missing file is an os.ErrNotExist error.
func ReadControl(path string) (Control, error) {
	var c Control
	if err := readContract(path, &c); err != nil {
		return Control{}, err
	}
	if c.V != FileVersion {
		return Control{}, fmt.Errorf("logs: %s has version %d, not %d", path, c.V, FileVersion)
	}
	return c, nil
}

// WriteStatus replaces the status file at path; a reader never sees half of it. V is set.
func WriteStatus(path string, s Status) error {
	s.V = FileVersion
	return fsutil.WriteJSON(path, s, contractMode, fsutil.Options{})
}

// ReadStatus reads the status file at path. A missing file is an os.ErrNotExist error.
func ReadStatus(path string) (Status, error) {
	var s Status
	if err := readContract(path, &s); err != nil {
		return Status{}, err
	}
	if s.V != FileVersion {
		return Status{}, fmt.Errorf("logs: %s has version %d, not %d", path, s.V, FileVersion)
	}
	return s, nil
}

// readContract reads a file of the contract. The other process owns the directory it is in, so
// only a regular file is read: not what a link points at, not a pipe or a device.
func readContract(path string, v any) error {
	f, err := openContract(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return err
	} else if !fi.Mode().IsRegular() {
		return fmt.Errorf("logs: %s is not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxContractFile+1))
	if err != nil {
		return err
	}
	if len(b) > maxContractFile {
		return fmt.Errorf("logs: %s is larger than %d bytes", path, maxContractFile)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("logs: %s: %w", path, err)
	}
	return nil
}
