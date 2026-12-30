package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jwstover/tend/internal/task"
)

// runRoot runs the whole command tree over s and reports what the TUI was
// started with and how often the CLI opened the store.
func runRoot(s *fakeStore, args ...string) (started []*int64, opens int, err error) {
	open := func(context.Context, string) (Store, error) {
		opens++
		return s, nil
	}
	runTUI := func(_ context.Context, _ string, projectID *int64) error {
		started = append(started, projectID)
		return nil
	}
	_, err = runOn(newRootCmd(open, runTUI, nil, nil, nil, nil, nil), args)
	return started, opens, err
}

func TestRootProjectOpensTheTUIOnIt(t *testing.T) {
	s := newFakeStore("tend", "customer onboarding")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--project", "tend"}, "tend"},
		{[]string{"-p", "TEND"}, "tend"},
		{[]string{"--project", "customer onboarding"}, "customer onboarding"},
		{[]string{"--project", "Unsorted"}, "Unsorted"},
	} {
		want, _ := s.find(tc.want)
		started, _, err := runRoot(s, tc.args...)
		if err != nil {
			t.Errorf("%q: %v", tc.args, err)
			continue
		}
		if len(started) != 1 || started[0] == nil || *started[0] != want.ID {
			t.Errorf("%q started the TUI with %v, want project #%d once", tc.args, started, want.ID)
		}
	}
	if s.active != 0 {
		t.Errorf("stored project changed to #%d", s.active)
	}
}

func TestRootUnknownProjectErrors(t *testing.T) {
	s := newFakeStore("tend")
	started, _, err := runRoot(s, "--project", "tned")
	if err == nil || !strings.Contains(err.Error(), `no project named "tned"`) {
		t.Errorf("err = %v, want the unknown-project error", err)
	}
	if _, _, err := runRoot(s, "--project", ""); !errors.Is(err, task.ErrEmptyProjectName) {
		t.Errorf("blank name: err = %v, want ErrEmptyProjectName", err)
	}
	if len(started) != 0 {
		t.Error("the TUI started anyway")
	}
	if len(s.projects) != 2 {
		t.Errorf("%d projects, want none created", len(s.projects))
	}
}

func TestRootWithoutProjectRestoresTheStoredOne(t *testing.T) {
	started, opens, err := runRoot(newFakeStore("tend"))
	if err != nil {
		t.Fatal(err)
	}
	if len(started) != 1 || started[0] != nil {
		t.Errorf("TUI started with %v, want once with no project", started)
	}
	if opens != 0 {
		t.Errorf("store opened %d times, want 0", opens)
	}
}

func TestRootProjectLeavesSubcommandsAlone(t *testing.T) {
	s := newFakeStore("tend")
	tend, _ := s.find("tend")
	for _, args := range [][]string{
		{"add", "--project", "tend", "one"},
		{"add", "two"},
		{"ls", "-p", "tend"},
		{"projects"},
	} {
		started, _, err := runRoot(s, args...)
		if err != nil {
			t.Errorf("%q: %v", args, err)
		}
		if len(started) != 0 {
			t.Errorf("%q started the TUI", args)
		}
	}
	if len(s.tasks) != 2 || s.tasks[0].ProjectID != tend.ID || s.tasks[1].ProjectID != task.DefaultProjectID {
		t.Errorf("captured %+v, want one in tend and one in the default project", s.tasks)
	}
	if _, _, err := runRoot(s, "projects", "--project", "tend"); err == nil {
		t.Error("projects accepted --project")
	}
}
