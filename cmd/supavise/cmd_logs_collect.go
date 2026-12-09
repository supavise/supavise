package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"

	"github.com/spf13/cobra"

	"github.com/supavise/supavise/internal/config"
	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/logs/collect"
	"github.com/supavise/supavise/internal/svclog"
)

// `supavise logs-collect` is the process of supavise-logs.service. It loads no config file: it
// runs as a user that cannot read one, and takes what it needs from the daemon's control file.
func init() {
	var check bool
	var stateDir string
	cmd := &cobra.Command{
		Use:   "logs-collect",
		Short: "Collect the services' journal for the dashboard's log pages (supavise-logs.service)",
		Long: `Follows the journal of the Supavise services and keeps each project's lines for the dashboard's
Logs pages and the MCP log tools. systemd runs it as supavise-logs.service, which supavise.service
wants; there is no reason to start it by hand.

It runs as its own user, the only one of Supavise that may read the journal. It reads no config
file, registry or project secret: the daemon writes what it needs to <state_dir>/logstore/control,
and it writes below <state_dir>/logstore/journal.

--check only says that this release has the command: the unit's ExecCondition uses it, so that
the unit is skipped, not failed, after a rollback to a release without log collection.`,
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if check {
				return nil
			}
			if os.Geteuid() == 0 {
				return errors.New("logs-collect must not run as root: it would leave files its own user cannot write; start supavise-logs.service")
			}
			return runLogsCollect(cmd.Context(), stateDir, svclog.ExecJournal{}, cmd.ErrOrStderr())
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "exit 0 without doing anything: this release collects logs")
	cmd.Flags().StringVar(&stateDir, "state-dir", config.DefaultStateDir, "the state directory of this server")
	rootCmd.AddCommand(cmd)
}

// runLogsCollect collects until ctx ends.
func runLogsCollect(ctx context.Context, stateDir string, journal svclog.Journal, errOut io.Writer) error {
	log := slog.New(slog.NewTextHandler(errOut, nil))
	st := &collect.JournalStore{Root: logs.JournalDir(stateDir), Log: log}
	defer func() {
		if err := st.Close(); err != nil {
			log.Warn("logs collector: closing the log store", "err", err)
		}
	}()
	return collect.New(collect.Options{
		Sink: st.Sink, Journal: journal,
		ControlPath: logs.ControlPath(stateDir), StatusPath: logs.StatusPath(stateDir), CursorPath: logs.CursorPath(stateDir),
		Log: log,
	}).Run(ctx)
}
