package daemonclient

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
)

// shouldRestart reports whether this program should ask the daemon to make
// way for its own version. It never downgrades: with API versions in common
// only a strictly newer program does, and without any, only one that speaks
// a newer API.
func shouldRestart(client string, clientAPIs []int, daemon string, daemonAPIs []int) bool {
	if len(daemonAPIs) > 0 && sharesNone(clientAPIs, daemonAPIs) {
		return slices.Max(clientAPIs) > slices.Max(daemonAPIs)
	}
	c, cok := parseVersion(client)
	d, dok := parseVersion(daemon)
	return cok && dok && c.compare(d) > 0
}

type semver struct {
	core [3]int
	pre  []string
}

// parseVersion reads vX.Y.Z with an optional pre-release (Go's
// pseudo-versions are one) and build metadata. "(devel)" and "unknown" are
// not versions.
func parseVersion(s string) (semver, bool) {
	var v semver
	s, _, _ = strings.Cut(strings.TrimPrefix(s, "v"), "+")
	core, pre, hasPre := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return v, false
		}
		v.core[i] = n
	}
	if hasPre {
		v.pre = strings.Split(pre, ".")
	}
	return v, true
}

// compare orders versions by semver's precedence rules.
func (v semver) compare(o semver) int {
	if c := slices.Compare(v.core[:], o.core[:]); c != 0 {
		return c
	}
	if len(v.pre) == 0 || len(o.pre) == 0 {
		return cmp.Compare(len(o.pre), len(v.pre)) // a release beats a pre-release
	}
	return slices.CompareFunc(v.pre, o.pre, func(a, b string) int {
		x, errX := strconv.Atoi(a)
		y, errY := strconv.Atoi(b)
		switch {
		case errX == nil && errY == nil:
			return cmp.Compare(x, y)
		case errX == nil:
			return -1
		case errY == nil:
			return 1
		}
		return strings.Compare(a, b)
	})
}
