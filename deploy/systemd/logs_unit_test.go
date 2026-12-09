package systemd_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/supavise/supavise/deploy/systemd"
	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/hostsetup"
	"github.com/supavise/supavise/internal/logs"
)

const logsUnit = "supavise-logs.service"

// directives returns the values of every "key=value" line of a unit, by key, comments left out.
func directives(t *testing.T, name string) map[string][]string {
	t.Helper()
	b, err := systemd.Read(name)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "#") || strings.HasPrefix(l, "[") {
			continue
		}
		if k, v, ok := strings.Cut(l, "="); ok {
			out[k] = append(out[k], v)
		}
	}
	return out
}

// The collector is the one unit that reads the journal: its own user, in systemd-journal, with no
// network, no capability and a view of the state directory that holds only the two directories of
// its contract with the daemon.
func TestLogCollectorUnit(t *testing.T) {
	d := directives(t, logsUnit)
	state := config.Default().StateDir
	for key, want := range map[string]string{
		"User":                    hostsetup.LogsUser,
		"Group":                   "supavise",
		"SupplementaryGroups":     "systemd-journal",
		"Slice":                   "supavise.slice",
		"PartOf":                  "supavise.service",
		"StartLimitIntervalSec":   "0",
		"ExecCondition":           config.DefaultBinPath + " logs-collect --check",
		"ExecStart":               config.DefaultBinPath + " logs-collect",
		"Restart":                 "always",
		"PrivateNetwork":          "yes",
		"RestrictAddressFamilies": "AF_UNIX",
		"CapabilityBoundingSet":   "",
		"AmbientCapabilities":     "",
		"NoNewPrivileges":         "yes",
		"ProtectSystem":           "strict",
		"InaccessiblePaths":       "-/etc/supavise -/run/dbus -/run/systemd/resolve/io.systemd.Resolve -/run/nscd/socket",
		"TemporaryFileSystem":     state + ":ro",
		"BindReadOnlyPaths":       logs.ControlDir(state),
		"BindPaths":               logs.JournalDir(state),
		"UMask":                   "0027",
		"MemoryMax":               "256M",
		"CPUQuota":                "50%",
	} {
		if got := d[key]; len(got) != 1 || got[0] != want {
			t.Errorf("%s=%q, want %q", key, got, want)
		}
	}
	// It reads no environment file (so no secret), writes nowhere else and nothing but the daemon
	// starts it.
	for _, key := range []string{"EnvironmentFile", "Environment", "ReadWritePaths", "WantedBy", "RequiredBy"} {
		if v, ok := d[key]; ok {
			t.Errorf("%s has %s=%q", logsUnit, key, v)
		}
	}
}

// What supavise.service restricts the daemon with, the collector has too.
func TestLogCollectorUnitIsAtLeastAsHardenedAsTheDaemon(t *testing.T) {
	daemon, collector := directives(t, "supavise.service"), directives(t, logsUnit)
	for key, v := range daemon {
		protects := strings.HasPrefix(key, "Protect") || strings.HasPrefix(key, "Restrict") || strings.HasPrefix(key, "Private") ||
			slices.Contains([]string{"LockPersonality", "MemoryDenyWriteExecute", "SystemCallArchitectures", "NoNewPrivileges"}, key)
		if !protects || key == "RestrictAddressFamilies" { // the collector's is narrower
			continue
		}
		if !slices.Equal(collector[key], v) {
			t.Errorf("%s: the daemon has %q, %s has %q", key, v, logsUnit, collector[key])
		}
	}
}

// The daemon wants the collector and gets no journal group itself, and neither does any other unit.
func TestOnlyTheLogCollectorReadsTheJournal(t *testing.T) {
	var wanted bool
	for _, v := range directives(t, "supavise.service")["Wants"] {
		wanted = wanted || slices.Contains(strings.Fields(v), logsUnit)
	}
	if !wanted {
		t.Errorf("supavise.service does not want %s, so nothing starts it", logsUnit)
	}
	for _, name := range systemd.Names() {
		if name == logsUnit || !strings.HasSuffix(name, ".service") {
			continue
		}
		d := directives(t, name)
		for _, key := range []string{"Group", "SupplementaryGroups"} {
			for _, v := range d[key] {
				if slices.Contains(strings.Fields(v), "systemd-journal") {
					t.Errorf("%s has %s=%s", name, key, v)
				}
			}
		}
		if slices.Contains(d["User"], hostsetup.LogsUser) {
			t.Errorf("%s runs as the log collector's user", name)
		}
	}
}
