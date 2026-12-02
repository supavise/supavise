package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/nodeupgrade"
	"github.com/supavise/supavise/internal/units"
)

// stubBinary writes a shell script that stands for the supavise binary: it records its arguments in
// the file it returns, and exits with status 1 when they contain failOn.
func stubBinary(t *testing.T, failOn string) (path, record string) {
	t.Helper()
	dir := t.TempDir()
	record = filepath.Join(dir, "calls")
	path = filepath.Join(dir, "supavise")
	script := "#!/bin/sh\necho \"$@\" >>" + record + "\n"
	if failOn != "" {
		script += "case \"$*\" in *'" + failOn + "'*) exit 1 ;; esac\n"
	}
	script += "exit 0\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, record
}

// stubHost is a nodeHost on the stub binary whose daemon restart is counted instead of done.
func stubHost(bin string) (h *nodeHost, out *bytes.Buffer, restarts *int) {
	out, restarts = &bytes.Buffer{}, new(int)
	h = &nodeHost{cfg: config.Default(), out: out, errw: out, binPath: bin,
		restart: func(context.Context) error { *restarts++; return nil }}
	return h, out, restarts
}

func calls(t *testing.T, record string) string {
	t.Helper()
	b, _ := os.ReadFile(record)
	return strings.TrimSpace(string(b))
}

// A binary of a release that has a host layer is converged after the swap.
func TestActivateConvergesTheHost(t *testing.T) {
	bin, record := stubBinary(t, "")
	h, _, restarts := stubHost(bin)
	if err := h.activate(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if got := calls(t, record); got != "system converge" || *restarts != 1 {
		t.Errorf("calls %q, restarts %d", got, *restarts)
	}
}

// A failure of the host layer is the upgrade's failure, and the daemon is not restarted onto a host
// that was not brought forward.
func TestActivateFailsWhenConvergeFails(t *testing.T) {
	bin, record := stubBinary(t, "system converge")
	h, _, restarts := stubHost(bin)
	err := h.activate(context.Background(), true)
	if err == nil || !strings.Contains(err.Error(), "supavise system converge") {
		t.Fatalf("err = %v", err)
	}
	if *restarts != 0 {
		t.Error("the daemon was restarted after a failed converge")
	}
	if got := calls(t, record); got != "system converge" {
		t.Errorf("calls %q", got)
	}
}

// A binary without a host layer (a rollback to an older release) renders its units the way it
// always did, and a failure of that is a warning.
func TestActivateWithoutAHostLayerWarns(t *testing.T) {
	bin, record := stubBinary(t, "system install-units")
	h, out, restarts := stubHost(bin)
	if err := h.activate(context.Background(), false); err != nil {
		t.Fatalf("a failing install-units failed the activation: %v", err)
	}
	if got := calls(t, record); got != "system install-units" || *restarts != 1 {
		t.Errorf("calls %q, restarts %d", got, *restarts)
	}
	if !strings.Contains(out.String(), "warning: supavise system install-units failed") {
		t.Errorf("output %q", out.String())
	}
}

// Without a swap the installed binary converges the host and nothing restarts.
func TestConvergeWithoutASwap(t *testing.T) {
	bin, record := stubBinary(t, "")
	h, _, restarts := stubHost(bin)
	if err := h.Converge(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := calls(t, record); got != "system converge" || *restarts != 0 {
		t.Errorf("calls %q, restarts %d", got, *restarts)
	}
	bin, _ = stubBinary(t, "system converge")
	h, _, _ = stubHost(bin)
	if err := h.Converge(context.Background()); err == nil || !strings.Contains(err.Error(), "supavise system converge") {
		t.Errorf("err = %v", err)
	}
}

// recSup records the order of what the handover does to the node.
type recSup struct {
	units.Supervisor
	events *[]string
}

func (r recSup) Stop(_ context.Context, unit string) error {
	*r.events = append(*r.events, "stop "+unit)
	return nil
}

// Before the old daemon starts, the system cluster's files name the Postgres release it expects and the
// cluster is stopped, with the daemon stopped first: the old daemon then finds nothing to restart.
func TestPutSystemClusterBackRewritesTheFilesAndStopsTheClusterAfterTheDaemon(t *testing.T) {
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	files := units.FilesFor(cfg, units.Spec{Service: config.SvcPostgres, Ref: config.SystemRef})
	art := cfg.Paths().Artifacts()
	write := func(tag string) {
		if err := os.MkdirAll(filepath.Dir(files.Run), 0o750); err != nil {
			t.Fatal(err)
		}
		run := "#!/bin/sh\nexec " + art + "/postgres/" + tag + "/bin/postgres -D /d\n"
		env := "LD_LIBRARY_PATH=\"" + art + "/postgres/" + tag + "/lib\"\nPGDATA=\"/d\"\n"
		if err := os.WriteFile(files.Run, []byte(run), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(files.Env, []byte(env), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var events []string
	h := &nodeHost{cfg: cfg, out: &bytes.Buffer{}, errw: &bytes.Buffer{},
		supervisor: recSup{events: &events},
		stopDaemon: func(context.Context) error { events = append(events, "stop daemon"); return nil }}

	write("17.12.0.006-r0")
	if err := h.putSystemClusterBack(context.Background(), "17.11.0.004-r1"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(events, ", "); got != "stop daemon, stop supavise-postgres@system.service" {
		t.Fatalf("events: %s", got)
	}
	for _, f := range []string{files.Run, files.Env} {
		b, _ := os.ReadFile(f)
		if !strings.Contains(string(b), "/postgres/17.11.0.004-r1/") || strings.Contains(string(b), "17.12.0.006") {
			t.Errorf("%s: %s", f, b)
		}
	}
	if fi, _ := os.Stat(files.Run); fi.Mode().Perm() != 0o700 {
		t.Errorf("the launcher's mode is %v", fi.Mode().Perm())
	}

	// Nothing to do when the cluster already runs the release, or the release is not known.
	events = nil
	if err := h.putSystemClusterBack(context.Background(), "17.11.0.004-r1"); err != nil || len(events) != 0 {
		t.Fatalf("the same release: %v, %v", err, events)
	}
	write("17.12.0.006-r0")
	if err := h.putSystemClusterBack(context.Background(), ""); err != nil || len(events) != 0 {
		t.Fatalf("an unknown release: %v, %v", err, events)
	}
	// No launcher (a held cluster): the daemon is not stopped.
	if err := os.Remove(files.Run); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(files.Env); err != nil {
		t.Fatal(err)
	}
	if err := h.putSystemClusterBack(context.Background(), "17.11.0.004-r1"); err != nil || len(events) != 0 {
		t.Fatalf("no launcher: %v, %v", err, events)
	}
}

// seqSup answers Status with the states in order, then the last one again.
type seqSup struct {
	units.Supervisor
	states []units.State
	n      int
}

func (s *seqSup) Status(context.Context, string) (units.Status, error) {
	st := s.states[min(s.n, len(s.states)-1)]
	s.n++
	return units.Status{State: st, Since: time.Now()}, nil
}

func waitSystemPostgres(t *testing.T, states ...units.State) (*seqSup, error) {
	t.Helper()
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	files := units.FilesFor(cfg, units.Spec{Service: config.SvcPostgres, Ref: config.SystemRef})
	if err := os.MkdirAll(filepath.Dir(files.Run), 0o750); err != nil {
		t.Fatal(err)
	}
	run := "#!/bin/sh\nexec " + cfg.Paths().Artifacts() + "/postgres/17.12.0.006-r0/bin/postgres\n"
	if err := os.WriteFile(files.Run, []byte(run), 0o700); err != nil {
		t.Fatal(err)
	}
	sup := &seqSup{states: states}
	h := &nodeHost{cfg: cfg, out: &bytes.Buffer{}, errw: &bytes.Buffer{}}
	err := h.waitService(context.Background(), sup, nil, nodeupgrade.ServiceMove{Service: config.SvcPostgres, From: "17.11.0.004-r1", To: "17.12.0.006-r0"})
	return sup, err
}

// A unit that is failed between its stop and its start (a service that exits nonzero on SIGTERM) is
// not a failed upgrade; one that stays failed is.
func TestWaitServiceToleratesTheFailedStateBetweenAStopAndAStart(t *testing.T) {
	if sup, err := waitSystemPostgres(t, units.StateFailed, units.StateActive); err != nil || sup.n != 2 {
		t.Fatalf("failed once: %v after %d looks", err, sup.n)
	}
	if _, err := waitSystemPostgres(t, units.StateFailed); err == nil || !strings.Contains(err.Error(), "failed on") {
		t.Fatalf("failed twice in a row: %v", err)
	}
}
