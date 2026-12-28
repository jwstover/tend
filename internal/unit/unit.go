// Package unit puts a process in a systemd scope of its own (tend task
// #329): its own cgroup, so it outlives the daemon that started it and can
// be stopped, tree and all, by name. A scope is a unit systemd-run makes
// around a process it execs, so the process keeps its caller's
// environment, directory and file descriptors, and its pid.
//
// Where there is none (macOS until tend task #330, a machine without a
// systemd user manager) Available is false and callers run the process as
// an ordinary child. TEND_NO_SYSTEMD=1 forces that.
package unit

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"sync"
	"time"
)

// stopTimeout is how long a stopped scope has between SIGTERM and SIGKILL.
const stopTimeout = "5s"

// callTimeout bounds one systemctl or systemd-run call.
const callTimeout = 15 * time.Second

var probe = sync.OnceValue(func() bool {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	// Running a trivial scope is the only check that counts: a user manager
	// that reports "degraded" works, and one that answers may not start
	// anything.
	args := append(scopeArgs(Name("probe")), "true")
	return exec.CommandContext(ctx, "systemd-run", args...).Run() == nil
})

// Available reports whether scopes can be started here. The first answer is
// kept for the life of the process.
func Available() bool {
	return os.Getenv("TEND_NO_SYSTEMD") == "" && probe()
}

// Name makes a scope name no other call makes: tend-<what>-<random>.scope.
func Name(what string) string {
	var b [6]byte
	_, _ = rand.Read(b[:]) // never fails
	return "tend-" + what + "-" + hex.EncodeToString(b[:]) + ".scope"
}

// Key is a short stable stand-in for a path, so that unit names differ
// between databases.
func Key(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:5])
}

func scopeArgs(name string) []string {
	// --expand-environment=no: systemd-run otherwise substitutes ${VAR} in
	// the command's arguments, and a prompt is one of them.
	return []string{"--user", "--scope", "--collect", "--quiet", "--expand-environment=no",
		"--property=TimeoutStopSec=" + stopTimeout, "--unit=" + name, "--"}
}

// Wrap returns c run inside the scope called name: the same directory,
// environment, files and process attributes. c must not have been started,
// and its Cancel and WaitDelay are not carried over.
func Wrap(c *exec.Cmd, name string) (*exec.Cmd, error) {
	if c.Err != nil {
		return nil, c.Err
	}
	args := append(scopeArgs(name), c.Path)
	args = append(args, c.Args[1:]...)
	out := exec.Command("systemd-run", args...)
	if out.Err != nil {
		return nil, out.Err
	}
	out.Dir, out.Env = c.Dir, c.Env
	out.Stdin, out.Stdout, out.Stderr = c.Stdin, c.Stdout, c.Stderr
	out.SysProcAttr = c.SysProcAttr
	return out, nil
}

// Active reports whether the scope is running.
func Active(name string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	return exec.CommandContext(ctx, "systemctl", "--user", "is-active", "--quiet", name).Run() == nil
}

// Stop stops the scope and everything in it. A scope that is already gone
// is not an error.
func Stop(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	err := exec.CommandContext(ctx, "systemctl", "--user", "stop", name).Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 5 { // no such unit
		return nil
	}
	return err
}
