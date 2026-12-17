package cli

import (
	"errors"
	"fmt"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/jwstover/tend/internal/daemonclient"
	"github.com/jwstover/tend/internal/version"
)

// newDaemonCmd is the hidden `tend daemon`, which clients start themselves.
// Its subcommands are for looking into one; none of them starts a daemon
// that was not running.
func newDaemonCmd(run DaemonRunner, dbPath func() string) *cobra.Command {
	cmd := &cobra.Command{
		Use:    "daemon",
		Short:  "Serve the tend daemon for this database",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return run(ctx, dbPath())
		},
	}
	// running connects to the daemon if there is one; with restart, it may
	// be asked to make way, and one is started.
	running := func(cmd *cobra.Command, start bool) (*daemonclient.Client, error) {
		return daemonclient.Dial(cmd.Context(), daemonclient.Options{
			DBPath: dbPath(), Version: version.String(), NoStart: !start,
		})
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Describe the running daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := running(cmd, false)
			if errors.Is(err, daemonclient.ErrNotRunning) {
				fmt.Fprintln(cmd.OutOrStdout(), "not running")
				return nil
			}
			if err != nil {
				return err
			}
			defer c.Close()
			st, err := c.Status(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "running\nversion   %s\napi       %v\ninstance  %s\nstarted   %s\nlive runs %d\n",
				st.DaemonVersion, st.APIVersions, st.InstanceID,
				st.StartedAt.Local().Format(time.DateTime), st.LiveRuns)
			return nil
		},
	}, &cobra.Command{
		Use:   "stop",
		Short: "Stop the running daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := running(cmd, false)
			if errors.Is(err, daemonclient.ErrNotRunning) {
				return nil
			}
			if err != nil {
				return err
			}
			defer c.Close()
			return c.Stop(cmd.Context())
		},
	}, &cobra.Command{
		Use:   "restart",
		Short: "Replace the daemon with one from this program, starting one if none runs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := running(cmd, true)
			if err != nil {
				return err
			}
			defer c.Close()
			return c.Restart(cmd.Context())
		},
	})
	return cmd
}
