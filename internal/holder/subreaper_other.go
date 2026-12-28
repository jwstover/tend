//go:build !linux

package holder

// subreaper is Linux only. Elsewhere the agent's processes are found by
// its process group and, while it lives, by their parents.
func subreaper() bool { return false }
