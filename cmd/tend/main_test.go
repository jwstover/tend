package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jwstover/tend/internal/wire"
)

// The built binary, end to end: task commands leave no trace of a daemon,
// and `tend daemon` starts, reports and stops one.
func TestDaemonStartsOnlyWhenAsked(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "tend")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	data := t.TempDir()
	db := filepath.Join(data, "tend.db")
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, append([]string{"--db", db}, args...)...)
		cmd.Env = append(os.Environ(), "TEND_DB="+db, "XDG_DATA_HOME="+data)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tend %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	paths, err := wire.PathsFor(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = exec.Command(bin, "--db", db, "daemon", "stop").Run()
		os.Remove(paths.Lock)
	})

	run("add", "a task")
	run("ls")
	run("show", "1")
	run("state", "1", "todo")
	run("workflow", "ls")
	run("schedule", "tick")
	if out := run("daemon", "status"); !strings.Contains(out, "not running") {
		t.Fatalf("status = %q", out)
	}
	for _, path := range []string{paths.Socket, paths.Lock, paths.Log} {
		if _, err := os.Stat(path); err == nil {
			t.Errorf("%s exists after task commands", path)
		}
	}

	run("daemon", "restart")
	if out := run("daemon", "status"); !strings.Contains(out, "instance") {
		t.Fatalf("status = %q", out)
	}
	run("daemon", "stop")
	if out := run("daemon", "status"); !strings.Contains(out, "not running") {
		t.Fatalf("status after stop = %q", out)
	}
}
