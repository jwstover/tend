package cli

import (
	"context"

	"github.com/spf13/cobra"

	"github.com/jwstover/tend/internal/mcpserver"
	"github.com/jwstover/tend/internal/notify"
)

// MCPStoreFactory opens the mcpserver.Store slice of the persistence
// layer at the given database path — kept separate from StoreFactory
// because `tend mcp` needs a different method set than the rest of the
// command tree (internal/mcpserver.Store, not cli.Store).
type MCPStoreFactory func(ctx context.Context, dbPath string) (mcpserver.Store, error)

// newMcpCmd wires the `tend mcp` command: one process per Claude
// Code session, spawned by `claude` itself via --mcp-config (see
// internal/agent.WriteMCPConfig), serving the task-scoped MCP tool
// surface over stdio until stdin closes -- plus the workflow authoring
// tools every session gets, so a session can draft a workflow. A
// workflow step's session is spawned with --step-run-id as well, which
// adds the step tools (get_workflow_step, finish_step) for that one step
// run. Hidden because
// it's internal plumbing a launched session's --mcp-config points at,
// not something a user is meant to run by hand.
func newMcpCmd(open func(ctx context.Context) (mcpserver.Store, error)) *cobra.Command {
	var taskID, stepRunID int64
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run tend's MCP server over stdio",
		Long: `Run tend's MCP server over stdio.

Without --task-id the server is unbound: it serves the workflow, step, edge,
schedule, project and run tools, plus task tools that name their task by id.
Tools that default to "the current task" ask for one. tend launches bound
sessions itself (--task-id, --step-run-id); this form is for any other Claude
session, e.g. to let it edit workflows:

  claude mcp add --scope user tend -- tend mcp

or an entry in an MCP config file such as devhub's
~/.config/devhub/agent/mcp.json:

  {"mcpServers": {"tend": {"command": "tend", "args": ["mcp"]}}}

A step prompt changed this way applies to the next step run of a live
workflow run: the runner reads the step when it starts it.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := open(cmd.Context())
			if err != nil {
				return err
			}
			defer s.Close()
			mcpserver.SetNotifier(func(ctx context.Context, n mcpserver.Notification) error {
				return notify.Send(ctx, notify.Message{Title: n.Title, Body: n.Body, URL: n.URL, Activate: n.Activate})
			})
			return mcpserver.New(s, taskID, stepRunID).Run(cmd.Context())
		},
	}
	cmd.Flags().Int64Var(&taskID, "task-id", 0, "task this session is bound to (omit for an unbound server)")
	cmd.Flags().Int64Var(&stepRunID, "step-run-id", 0, "workflow step run this session is executing, if any")
	return cmd
}
