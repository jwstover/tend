package sessionhost_test

import (
	"testing"
	"time"

	"github.com/jwstover/tend/internal/api"
)

// A command left running after a turn can be stopped, and keeps its agent
// from being let go as idle.
func TestStopBackground(t *testing.T) {
	r := newRig(t, "300ms")
	s := r.start("one", "")
	if err := r.prompt(s.ID, "background"); err != nil {
		t.Fatal(err)
	}
	r.status(s.ID, api.StatusIdle)
	time.Sleep(time.Second)
	if r.holders() != 1 {
		t.Fatal("the agent was let go with a command running")
	}
	// The daemon that takes over learns of it from the log.
	r.kill()
	r.revive()
	r.flag("refuse-stop", true)
	if err := r.act(api.MethodSessionStopBackground, s.ID); err != nil {
		t.Fatal(err)
	}
	r.eventually("the first ask", func() bool { return len(r.did("stops.txt")) == 1 })
	r.flag("refuse-stop", false)
	// One refused can be asked again.
	if err := r.act(api.MethodSessionStopBackground, s.ID); err != nil {
		t.Fatal(err)
	}
	r.eventually("the second ask", func() bool { return len(r.did("stops.txt")) == 2 })
	// With nothing left running it is idle, and is let go.
	r.eventually("the idle close", func() bool { return r.holders() == 0 })
	// There is nothing to ask of a session with no agent, and none is started.
	if err := r.act(api.MethodSessionStopBackground, s.ID); err != nil {
		t.Fatal(err)
	}
	if r.holders() != 0 {
		t.Error("asking to stop started an agent")
	}
}

// An agent at work with no prompt open reads working, or blocked when it
// asks.
func TestWorkingUnprompted(t *testing.T) {
	r := newRig(t, "")
	s := r.start("one", "")
	if err := r.prompt(s.ID, "autonomous"); err != nil {
		t.Fatal(err)
	}
	r.status(s.ID, api.StatusBlocked)
	a := r.approval(s.ID)
	if a.Title != "by itself" {
		t.Fatalf("asked %q", a.Title)
	}
	if err := r.answer(a, "allow"); err != nil {
		t.Fatal(err)
	}
	r.status(s.ID, api.StatusWorking)
	r.flag("done", true)
	r.status(s.ID, api.StatusIdle)
}

// Ending a session stops what it left running, before the recap.
func TestStopEndsBackground(t *testing.T) {
	r := newRig(t, "")
	s := r.start("one", "")
	if err := r.prompt(s.ID, "background"); err != nil {
		t.Fatal(err)
	}
	r.status(s.ID, api.StatusIdle)
	if err := r.act(api.MethodSessionStop, s.ID); err != nil {
		t.Fatal(err)
	}
	r.status(s.ID, api.StatusEnded)
	want(t, "stopped", r.did("stops.txt"), "bg-1")
}
