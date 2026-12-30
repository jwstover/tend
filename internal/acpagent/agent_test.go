package acpagent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// machine has the named programs, a node of that version and a codex of
// that one.
func machine(t *testing.T, node, codexVersion string, env []string, have ...string) Machine {
	t.Helper()
	return Machine{
		DataDir: t.TempDir(),
		LookPath: func(name string) (string, error) {
			if slices.Contains(have, name) {
				return "/bin/" + name, nil
			}
			return "", errors.New("not found")
		},
		Output: func(_ context.Context, _, name string, _ ...string) (string, error) {
			if name == "/bin/node" {
				return "/real/node\n" + node, nil
			}
			return "codex-cli " + codexVersion, nil
		},
		Environ: func() []string { return env },
	}
}

func install(t *testing.T, m Machine, p Package) string {
	t.Helper()
	dir, err := m.dir(p)
	if err != nil {
		t.Fatal(err)
	}
	entry := p.entry(dir)
	if err := os.MkdirAll(filepath.Dir(entry), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return entry
}

func TestWhatIsMissingSaysWhatToDo(t *testing.T) {
	all := []string{"node", "claude", "codex"}
	tests := []struct {
		name, agent, node, codex string
		have                     []string
		installed                bool
		want                     string
	}{
		{"no claude", "claude", "24.1.0", "", []string{"node"}, true, "install Claude Code"},
		{"no codex", "codex", "24.1.0", "", []string{"node"}, true, "install Codex"},
		{"old codex", "codex", "24.1.0", "0.100.0", all, true, "0.166.0 or later"},
		{"no node", "claude", "", "", []string{"claude"}, true, "Node 22 or later"},
		{"old node", "claude", "18.19.0", "", all, true, "node 18.19.0 is too old"},
		{"no claude adapter", "claude", "24.1.0", "", all, false, "tend agent install claude"},
		{"no codex adapter", "codex", "24.1.0", "0.180.0", all, false, "tend agent install codex"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := machine(t, tt.node, tt.codex, nil, tt.have...)
			if tt.installed {
				p, _ := AdapterOf(tt.agent)
				install(t, m, p)
			}
			_, err := All(m)[tt.agent].Command(context.Background())
			var what *Error
			if !errors.As(err, &what) || !strings.Contains(what.Message, tt.want) {
				t.Fatalf("err = %v, want it to say %q", err, tt.want)
			}
		})
	}
}

func TestCommand(t *testing.T) {
	env := []string{"HOME=/h", "ANTHROPIC_API_KEY=k", "CLAUDECODE=1", "CODEX_CONFIG={\"model\":\"m\"}"}
	m := machine(t, "24.1.0", "0.180.0", env, "node", "claude", "codex")
	for _, name := range []string{"claude", "codex"} {
		p, _ := AdapterOf(name)
		entry := install(t, m, p)
		cmd, err := All(m)[name].Command(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(cmd.Argv, []string{"/real/node", entry}) {
			t.Errorf("%s argv = %v", name, cmd.Argv)
		}
		// The user's own variables go through; being inside a session does not.
		if !slices.Contains(cmd.Env, "ANTHROPIC_API_KEY=k") || slices.Contains(cmd.Env, "CLAUDECODE=1") {
			t.Errorf("%s env = %v", name, cmd.Env)
		}
	}
	cmd, err := All(m)["claude"].Command(context.Background())
	if err != nil || !slices.Contains(cmd.Env, "CLAUDE_CODE_EXECUTABLE=/bin/claude") {
		t.Errorf("claude env = %v, %v", cmd.Env, err)
	}
}

func TestCodexConfigKeepsTheUsers(t *testing.T) {
	got, err := codexConfig(`{"model":"m","mcp_servers":{"other":{"command":"x"},"tend":{"enabled":true}}}`)
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Model      string
		MCPServers map[string]map[string]any `json:"mcp_servers"`
	}
	if err := json.Unmarshal([]byte(got), &c); err != nil {
		t.Fatal(err)
	}
	if c.Model != "m" || c.MCPServers["other"]["command"] != "x" || c.MCPServers["tend"]["enabled"] != true ||
		c.MCPServers["tend"]["default_tools_approval_mode"] != "approve" {
		t.Errorf("config = %s", got)
	}
	if _, err := codexConfig("not json"); err == nil {
		t.Error("a broken CODEX_CONFIG was accepted")
	}
}

func TestSkipsApprovals(t *testing.T) {
	for mode, want := range map[string]bool{
		"bypassPermissions": true, "agent-full-access": true,
		"default": false, "acceptEdits": false, "plan": false, "auto": false,
		"read-only": false, "workspace-write": false, "agent": false,
	} {
		if got := SkipsApprovals(mode); got != want {
			t.Errorf("SkipsApprovals(%q) = %v", mode, got)
		}
	}
}
