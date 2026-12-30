package tui

// The chat view's two edges: the daemon, which runs the sessions, and this
// machine, where the agents' adapters are installed. Both are interfaces
// behind vars so tests need neither.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jwstover/tend/internal/acpagent"
	"github.com/jwstover/tend/internal/daemonclient"
	"github.com/jwstover/tend/internal/transcript"
	"github.com/jwstover/tend/internal/version"
)

// SessionControl is what the TUI asks of the daemon about its sessions.
// *daemonclient.Sessions satisfies it.
type SessionControl interface {
	Start(ctx context.Context, taskID int64, agent, cwd string) (int64, error)
	Prompt(ctx context.Context, id int64, text string) error
	Resume(ctx context.Context, id int64) error
	Interrupt(ctx context.Context, id int64) error
	Stop(ctx context.Context, id int64) error
	StopBackground(ctx context.Context, id int64) error
	SetOptions(ctx context.Context, id int64, model, mode string) error
	Answer(ctx context.Context, permission int64, option string) error
	Follow(ctx context.Context, id int64, conv *transcript.Conversation, changed func()) error
	Close() error
}

// openSessions is openRuns for sessions.
var openSessions = func(dbPath string) SessionControl {
	return daemonclient.NewSessions(daemonclient.Options{DBPath: dbPath, Version: version.String()})
}

// agentChoice is one agent a chat session can be started with.
type agentChoice struct{ name, title string }

// agentSetup is what the TUI needs to know of the agents on this machine:
// which there are, and whether each one's adapter is there. The daemon
// cannot ask before installing, so the TUI does (tend task #334).
type agentSetup interface {
	Agents() []agentChoice
	// Check reports what stands in the way of running an agent. With
	// install non-empty it is only the adapter, named there; err is
	// anything the user has to see to.
	Check(ctx context.Context, name string) (install string, err error)
	// Install installs the adapter and returns the log npm wrote.
	Install(ctx context.Context, name string) (log string, err error)
}

var machineAgents agentSetup = localAgents{}

type localAgents struct{ m acpagent.Machine }

func (l localAgents) Agents() []agentChoice {
	var out []agentChoice
	for name, a := range acpagent.All(l.m) {
		out = append(out, agentChoice{name: name, title: a.Title()})
	}
	slices.SortFunc(out, func(a, b agentChoice) int { return strings.Compare(a.name, b.name) })
	return out
}

func (l localAgents) Check(ctx context.Context, name string) (string, error) {
	a, ok := acpagent.All(l.m)[name]
	p, known := acpagent.AdapterOf(name)
	if !ok || !known {
		return "", fmt.Errorf("unknown agent %q", name)
	}
	if !l.m.Installed(p) {
		// Node first: without it there is nothing to install with.
		if _, err := l.m.Node(ctx); err != nil {
			return "", err
		}
		return p.Name + " " + p.Version, nil
	}
	_, err := a.Command(ctx)
	return "", err
}

func (l localAgents) Install(ctx context.Context, name string) (string, error) {
	p, ok := acpagent.AdapterOf(name)
	if !ok {
		return "", fmt.Errorf("unknown agent %q", name)
	}
	dir, err := acpagent.DefaultDataDir()
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "adapters")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// npm writes to a file: the terminal is the TUI's.
	log, err := os.OpenFile(filepath.Join(dir, "install.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	defer log.Close()
	_, err = l.m.Install(ctx, p, log)
	return log.Name(), err
}
