package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jwstover/tend/internal/acpagent"
)

func TestAgentCommands(t *testing.T) {
	m := acpagent.Machine{
		DataDir:  t.TempDir(),
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		Environ:  func() []string { return nil },
		Output:   func(context.Context, string, string, ...string) (string, error) { return "", nil },
	}
	run := func(input string, args ...string) (string, error) {
		cmd := newAgentCmd(m)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetIn(strings.NewReader(input))
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}

	out, err := run("")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"claude is not on $PATH", "codex is not on $PATH"} {
		if !strings.Contains(out, want) {
			t.Errorf("ls = %q, want it to say %q", out, want)
		}
	}
	for _, answer := range []string{"", "n\n"} {
		out, err = run(answer, "install", "claude")
		if err == nil || !strings.Contains(out, "claude-agent-acp "+acpagent.ClaudeAdapter.Version) {
			t.Errorf("install answered %q: out %q, err %v", answer, out, err)
		}
	}
	// Agreed to, but there is no Node here: it says so.
	if _, err = run("y\n", "install", "codex"); err == nil || !strings.Contains(err.Error(), "Node") {
		t.Errorf("install without node: %v", err)
	}
	if _, err = run("", "install", "gemini", "-y"); err == nil || !strings.Contains(err.Error(), "claude and codex") {
		t.Errorf("unknown agent: %v", err)
	}
}
