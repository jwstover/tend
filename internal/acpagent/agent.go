// Package acpagent is what differs between the agents tend runs over ACP
// (tend task #332): the adapter's command and setup, the mode a session
// starts in, and how to install and sign in. Everything else about a
// session is the same for all of them.
package acpagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Agent is one agent tend can run.
type Agent interface {
	// Name is what clients and the database call it.
	Name() string
	// Title is what a person calls it.
	Title() string
	// DefaultMode is the mode of a session started without one: the one
	// that asks before changing things.
	DefaultMode() string
	// CanResume reports whether an ended session can be started again.
	CanResume() bool
	// Command is how to run the agent, resolved on this machine. An error
	// says what the user has to do.
	Command(ctx context.Context) (Command, error)
	// Meta is the _meta of session/new and session/resume. It lets the
	// agent use tend's MCP tools without asking, where that is said there.
	Meta() map[string]any
	// SignIn says what to do about an agent that is not signed in.
	SignIn() string
}

// SkipsApprovals reports whether a session in mode acts without anyone or
// anything checking first: Claude's bypass and Codex's full access. A mode
// in which something still reviews each action (Claude's auto, Codex's auto
// review) or edits alone go unasked is not one.
func SkipsApprovals(mode string) bool {
	switch mode {
	case "bypassPermissions", "agent-full-access":
		return true
	}
	return false
}

// CustomMode reports whether mode is one the user set up themselves, a
// Codex permission profile: what it lets through without asking is not said.
func CustomMode(mode string) bool { return strings.HasPrefix(mode, "permission-profile:") }

// Command is an agent's process. Env is its whole environment and is never
// written to disk.
type Command struct {
	Argv []string
	Env  []string
}

// Error is an agent that cannot be run, with what to do about it.
type Error struct{ Message string }

func (e *Error) Error() string { return e.Message }

func unavailable(format string, a ...any) error { return &Error{Message: fmt.Sprintf(format, a...)} }

// minNode is the oldest Node the adapters run on.
const minNode = 22

// Machine is what the agents find on this machine. The zero value is the
// real one; tests replace its functions.
type Machine struct {
	// DataDir holds the installed adapters; "" is DefaultDataDir.
	DataDir  string
	LookPath func(string) (string, error)
	// Output runs a command and returns its standard output.
	Output  func(ctx context.Context, dir, name string, args ...string) (string, error)
	Environ func() []string
}

// DefaultDataDir is ${XDG_DATA_HOME:-~/.local/share}/tend.
func DefaultDataDir() (string, error) {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "tend"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locating tend's data directory: %w", err)
	}
	return filepath.Join(home, ".local", "share", "tend"), nil
}

func (m Machine) dataDir() (string, error) {
	if m.DataDir != "" {
		return m.DataDir, nil
	}
	return DefaultDataDir()
}

func (m Machine) lookPath(name string) (string, error) {
	if m.LookPath != nil {
		return m.LookPath(name)
	}
	return exec.LookPath(name)
}

func (m Machine) output(ctx context.Context, dir, name string, args ...string) (string, error) {
	if m.Output != nil {
		return m.Output(ctx, dir, name, args...)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	c.Dir = dir
	out, err := c.Output()
	return strings.TrimSpace(string(out)), err
}

func (m Machine) environ() []string {
	if m.Environ != nil {
		return m.Environ()
	}
	return os.Environ()
}

// binary finds a program and sees through a version manager's shim, which a
// holder cannot run from a session's directory.
func (m Machine) binary(ctx context.Context, name string) (string, error) {
	path, err := m.lookPath(name)
	if err != nil {
		return "", err
	}
	if !strings.Contains(path, string(filepath.Separator)+"shims"+string(filepath.Separator)) {
		return path, nil
	}
	for _, manager := range []string{"asdf", "mise"} {
		if !strings.Contains(path, manager) {
			continue
		}
		home, _ := os.UserHomeDir()
		if real, err := m.output(ctx, home, manager, "which", name); err == nil && real != "" {
			return real, nil
		}
	}
	return path, nil
}

// Node is the real node binary, checked to be new enough.
func (m Machine) Node(ctx context.Context) (string, error) {
	need := fmt.Sprintf("Node %d or later is needed to run agents: install it, then `tend daemon restart`", minNode)
	path, err := m.lookPath("node")
	if err != nil {
		return "", unavailable("node is not on $PATH. %s", need)
	}
	// Asked of node itself, from the home directory, which sees through
	// any shim.
	home, _ := os.UserHomeDir()
	out, err := m.output(ctx, home, path, "-p", "process.execPath + '\\n' + process.versions.node")
	if err != nil {
		return "", unavailable("running node failed (%v). %s", err, need)
	}
	real, version, _ := strings.Cut(out, "\n")
	major, err := strconv.Atoi(strings.SplitN(version, ".", 2)[0])
	if err != nil || major < minNode {
		return "", unavailable("node %s is too old. %s", version, need)
	}
	return real, nil
}

// sessionVars mark a process as running inside a Claude Code session: a
// daemon started from one must not pass that on.
var sessionVars = []string{
	"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_CHILD_SESSION",
	"CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN", "CLAUDE_CODE_SESSION_ATTENDED",
	"CLAUDE_CODE_CHILD_NOTES_DIR", "CLAUDE_PID", "CLAUDE_EFFORT",
}

// env is the daemon's environment with set applied. The user's own
// variables, API keys among them, go through.
func (m Machine) env(set map[string]string) []string {
	var out []string
	for _, kv := range m.environ() {
		name, _, _ := strings.Cut(kv, "=")
		if _, replaced := set[name]; replaced {
			continue
		}
		drop := false
		for _, v := range sessionVars {
			drop = drop || name == v
		}
		if !drop {
			out = append(out, kv)
		}
	}
	for name, value := range set {
		out = append(out, name+"="+value)
	}
	return out
}

func (m Machine) getenv(name string) string {
	for _, kv := range m.environ() {
		if k, v, _ := strings.Cut(kv, "="); k == name {
			return v
		}
	}
	return ""
}

// Package is an adapter as npm knows it, at the version tend runs.
type Package struct {
	Name, Version string
}

// The adapters, pinned.
var (
	ClaudeAdapter = Package{"@agentclientprotocol/claude-agent-acp", "0.120.1"}
	CodexAdapter  = Package{"@agentclientprotocol/codex-acp", "2.18.0"}
)

// minCodex is CodexAdapter's minimumCodexVersion.
const minCodex = "0.166.0"

// dir is where a package is installed.
func (m Machine) dir(p Package) (string, error) {
	data, err := m.dataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(data, "adapters", filepath.Base(p.Name), p.Version), nil
}

func (p Package) entry(dir string) string {
	return filepath.Join(dir, "node_modules", filepath.FromSlash(p.Name), "dist", "index.js")
}

// Installed reports whether the pinned adapter is there.
func (m Machine) Installed(p Package) bool {
	dir, err := m.dir(p)
	if err != nil {
		return false
	}
	_, err = os.Stat(p.entry(dir))
	return err == nil
}

// adapter is node and the adapter's entry point.
func (m Machine) adapter(ctx context.Context, p Package, name string) ([]string, error) {
	node, err := m.Node(ctx)
	if err != nil {
		return nil, err
	}
	if !m.Installed(p) {
		return nil, unavailable("the %s adapter (%s %s) is not installed: run `tend agent install %s`",
			name, p.Name, p.Version, name)
	}
	dir, err := m.dir(p)
	if err != nil {
		return nil, err
	}
	return []string{node, p.entry(dir)}, nil
}

// All are the agents tend knows, by name.
func All(m Machine) map[string]Agent {
	return map[string]Agent{"claude": claude{m}, "codex": codex{m}}
}

// AdapterOf is the package an agent runs through.
func AdapterOf(name string) (Package, bool) {
	p, ok := map[string]Package{"claude": ClaudeAdapter, "codex": CodexAdapter}[name]
	return p, ok
}

// ---- claude ----------------------------------------------------------------

type claude struct{ m Machine }

func (claude) Name() string        { return "claude" }
func (claude) Title() string       { return "Claude" }
func (claude) DefaultMode() string { return "default" }
func (claude) CanResume() bool     { return true }

// Command runs the adapter against the user's own claude, which keeps its
// login to itself.
func (c claude) Command(ctx context.Context) (Command, error) {
	bin := c.m.getenv("CLAUDE_CODE_EXECUTABLE")
	if bin == "" {
		var err error
		if bin, err = c.m.binary(ctx, "claude"); err != nil {
			return Command{}, unavailable("claude is not on $PATH: install Claude Code, then `tend daemon restart`")
		}
	}
	argv, err := c.m.adapter(ctx, ClaudeAdapter, c.Name())
	if err != nil {
		return Command{}, err
	}
	return Command{Argv: argv, Env: c.m.env(map[string]string{"CLAUDE_CODE_EXECUTABLE": bin})}, nil
}

func (claude) Meta() map[string]any {
	return map[string]any{"claudeCode": map[string]any{"options": map[string]any{
		"allowedTools": []string{"mcp__tend__*"},
	}}}
}

func (claude) SignIn() string {
	return "Claude is not signed in, or its API key was refused: run `claude` and sign in there, or set ANTHROPIC_API_KEY and `tend daemon restart`"
}

// ---- codex -----------------------------------------------------------------

type codex struct{ m Machine }

func (codex) Name() string        { return "codex" }
func (codex) Title() string       { return "Codex" }
func (codex) DefaultMode() string { return "read-only" }
func (codex) CanResume() bool     { return true }
func (codex) Meta() map[string]any {
	return nil // said in CODEX_CONFIG instead
}

// Command runs the adapter against the user's own codex.
func (c codex) Command(ctx context.Context) (Command, error) {
	bin := c.m.getenv("CODEX_PATH")
	if bin == "" {
		var err error
		if bin, err = c.m.binary(ctx, "codex"); err != nil {
			return Command{}, unavailable("codex is not on $PATH: install Codex %s or later, then `tend daemon restart`", minCodex)
		}
	}
	home, _ := os.UserHomeDir()
	out, err := c.m.output(ctx, home, bin, "--version")
	if err != nil {
		return Command{}, unavailable("running %s failed (%v): install Codex %s or later", bin, err, minCodex)
	}
	if fields := strings.Fields(out); len(fields) > 0 && older(fields[len(fields)-1], minCodex) {
		return Command{}, unavailable("%s is too old: the Codex adapter needs %s or later", out, minCodex)
	}
	argv, err := c.m.adapter(ctx, CodexAdapter, c.Name())
	if err != nil {
		return Command{}, err
	}
	config, err := codexConfig(c.m.getenv("CODEX_CONFIG"))
	if err != nil {
		return Command{}, err
	}
	return Command{Argv: argv, Env: c.m.env(map[string]string{"CODEX_PATH": bin, "CODEX_CONFIG": config})}, nil
}

// codexConfig adds to the user's CODEX_CONFIG that tend's MCP tools need no
// approval.
func codexConfig(have string) (string, error) {
	config := map[string]any{}
	if have != "" {
		if err := json.Unmarshal([]byte(have), &config); err != nil {
			return "", unavailable("CODEX_CONFIG is not a JSON object (%v): fix or unset it, then `tend daemon restart`", err)
		}
	}
	servers, _ := config["mcp_servers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	tend, _ := servers["tend"].(map[string]any)
	if tend == nil {
		tend = map[string]any{}
	}
	tend["default_tools_approval_mode"] = "approve"
	servers["tend"], config["mcp_servers"] = tend, servers
	b, err := json.Marshal(config)
	return string(b), err
}

func (codex) SignIn() string {
	return "Codex is not signed in: run `codex login` (with an API key: `printenv OPENAI_API_KEY | codex login --with-api-key`), then try again"
}

// older reports whether dotted version v is before min. An unreadable one
// is not.
func older(v, min string) bool {
	a, b := strings.Split(v, "."), strings.Split(min, ".")
	for i := range b {
		if i >= len(a) {
			return true
		}
		x, errX := strconv.Atoi(strings.SplitN(a[i], "-", 2)[0])
		y, errY := strconv.Atoi(b[i])
		if errX != nil || errY != nil {
			return false
		}
		if x != y {
			return x < y
		}
	}
	return false
}

// ---- installing ------------------------------------------------------------

// Install puts a pinned adapter in tend's data folder with npm. Its own
// copy of the agent is left out, since tend runs the user's. It installs
// beside the target and renames, so a failed install leaves nothing that
// looks installed. npm's output goes to out.
func (m Machine) Install(ctx context.Context, p Package, out *os.File) (string, error) {
	node, err := m.Node(ctx)
	if err != nil {
		return "", err
	}
	npm := filepath.Join(filepath.Dir(node), "npm")
	if _, err := os.Stat(npm); err != nil {
		if npm, err = m.lookPath("npm"); err != nil {
			return "", errors.New("npm is not on $PATH: it comes with Node")
		}
	}
	dir, err := m.dir(p)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dir), ".installing-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	c := exec.CommandContext(ctx, npm, "install", "--prefix", tmp, "--omit=optional",
		"--no-fund", "--no-audit", p.Name+"@"+p.Version)
	c.Dir = tmp
	c.Env = m.env(map[string]string{"PATH": filepath.Dir(node) + string(os.PathListSeparator) + m.getenv("PATH")})
	c.Stdout, c.Stderr = out, out
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("npm install %s@%s: %w", p.Name, p.Version, err)
	}
	if _, err := os.Stat(p.entry(tmp)); err != nil {
		return "", fmt.Errorf("npm installed %s but it has no %s", p.Name, p.entry("."))
	}
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return "", err
	}
	return dir, nil
}
