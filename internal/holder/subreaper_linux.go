package holder

import "golang.org/x/sys/unix"

// subreaper makes orphans among this process's descendants its own
// children, so that what an agent leaves running stays findable after the
// agent has gone, with or without systemd.
func subreaper() bool {
	return unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) == nil
}
