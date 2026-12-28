package agent

import "strconv"

// runnerSessionPrefix namespaces the tmux sessions hosting workflow
// runners started before the daemon, apart from the "tend-<uuid>" sessions wrapping interactive
// claude sessions, so the two are told apart at a glance in
// `tmux -L tend ls`.
const runnerSessionPrefix = "tend-wf-"

// RunnerSessionName is the tmux session that hosted a workflow run's
// runner before the daemon drove runs, keyed by run id, so that tend can
// ask tmux whether one left over from then is still alive.
func RunnerSessionName(runID int64) string {
	return runnerSessionPrefix + strconv.FormatInt(runID, 10)
}
