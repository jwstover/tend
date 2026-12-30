package cli

import (
	"github.com/spf13/cobra"

	"github.com/jwstover/tend/internal/holder"
)

// newHoldCmd is the hidden `tend hold <dir>`, the process that keeps one
// agent alive (internal/holder). The daemon starts it; it opens no database.
func newHoldCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "hold <dir>",
		Short:  "Keep one agent alive for the tend daemon",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			return holder.Run(args[0])
		},
	}
}
