package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jwstover/tend/internal/acpagent"
)

// newAgentCmd is `tend agent`, for the agents the daemon runs over ACP.
// They reach tend through the daemon; this group only sets them up.
func newAgentCmd(m acpagent.Machine) *cobra.Command {
	names := func() []string {
		var out []string
		for name := range acpagent.All(m) {
			out = append(out, name)
		}
		slices.Sort(out)
		return out
	}
	list := func(cmd *cobra.Command, _ []string) error {
		agents := acpagent.All(m)
		for _, name := range names() {
			p, _ := acpagent.AdapterOf(name)
			state := "ready"
			if _, err := agents[name].Command(cmd.Context()); err != nil {
				state = err.Error()
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%-8s%s %s: %s\n", name, p.Name, p.Version, state)
		}
		return nil
	}

	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Set up the agents tend's daemon runs",
		Args:  cobra.NoArgs,
		RunE:  list,
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "ls",
		Short: "List the agents and whether each can be run",
		Args:  cobra.NoArgs,
		RunE:  list,
	})
	var yes bool
	install := &cobra.Command{
		Use:   "install <agent>",
		Short: "Install an agent's ACP adapter into tend's data folder, with npm",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, ok := acpagent.AdapterOf(args[0])
			if !ok {
				return fmt.Errorf("unknown agent %q: tend runs %s", args[0], strings.Join(names(), " and "))
			}
			out := cmd.OutOrStdout()
			if m.Installed(p) {
				fmt.Fprintf(out, "%s %s is installed already\n", p.Name, p.Version)
				return nil
			}
			if !yes && !confirm(cmd.InOrStdin(), out,
				fmt.Sprintf("Install %s %s with npm? [y/N] ", p.Name, p.Version)) {
				return fmt.Errorf("not installed")
			}
			dir, err := m.Install(cmd.Context(), p, os.Stderr)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "installed %s %s in %s\n", p.Name, p.Version, dir)
			return nil
		},
	}
	install.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask first")
	cmd.AddCommand(install)
	return cmd
}

// confirm asks a yes-or-no question; anything but yes, no answer included,
// is no.
func confirm(in io.Reader, out io.Writer, question string) bool {
	fmt.Fprint(out, question)
	line, _ := bufio.NewReader(in).ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}
