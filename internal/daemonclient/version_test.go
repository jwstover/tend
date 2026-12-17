package daemonclient

import "testing"

func TestShouldRestart(t *testing.T) {
	one, two := []int{1}, []int{2}
	tests := []struct {
		client, daemon         string
		clientAPIs, daemonAPIs []int
		want                   bool
	}{
		{"v1.1.0", "v1.0.0", one, one, true},
		{"v1.0.10", "v1.0.9", one, one, true},
		{"v1.0.0", "v1.0.0", one, one, false},
		{"v1.0.0", "v1.1.0", one, one, false},
		{"v1.0.0", "v1.0.0-rc.1", one, one, true},
		{"v1.0.0-rc.1", "v1.0.0", one, one, false},
		{"v0.5.1-0.20261217120000-abc+dirty", "v0.5.1-0.20261216120000-def", one, one, true},
		{"v0.5.1-0.20261217120000-abc+dirty", "v0.5.1-0.20261217120000-abc", one, one, false},
		{"(devel)", "v1.0.0", one, one, false},
		{"v1.0.0", "unknown", one, one, false},
		// With no API version in common, only the newer API decides.
		{"v1.0.0", "v2.0.0", two, one, true},
		{"v2.0.0", "v1.0.0", one, two, false},
	}
	for _, tt := range tests {
		if got := shouldRestart(tt.client, tt.clientAPIs, tt.daemon, tt.daemonAPIs); got != tt.want {
			t.Errorf("shouldRestart(%s %v, %s %v) = %v, want %v",
				tt.client, tt.clientAPIs, tt.daemon, tt.daemonAPIs, got, tt.want)
		}
	}
}
