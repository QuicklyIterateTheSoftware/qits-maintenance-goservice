package version_test

import (
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

func TestCalverGoRoundTrip(t *testing.T) {
	cases := []struct {
		calver string
		goVer  string
	}{
		{"2026.1204.81632", "v0.20261204.81632"},
		{"2026.919.40352", "v0.20260919.40352"},
		{"2026.101.0", "v0.20260101.0"},
	}
	for _, tc := range cases {
		got, ok := version.CalverToGo(tc.calver)
		if !ok || got != tc.goVer {
			t.Errorf("CalverToGo(%q) = (%q, %v), want (%q, true)", tc.calver, got, ok, tc.goVer)
		}
		back, ok := version.CalverFromGo(tc.goVer)
		if !ok || back != tc.calver {
			t.Errorf("CalverFromGo(%q) = (%q, %v), want (%q, true)", tc.goVer, back, ok, tc.calver)
		}
	}
}

func TestVersionOrdering(t *testing.T) {
	cases := []struct {
		eco  string
		cur  string
		cand string
		want bool
	}{
		// Maven / Calver
		{"maven", "2026.919.40352", "2026.1006.10000", true},
		{"maven", "2026.1007.61854", "2026.1007.171656", true},
		{"maven", "2026.1101.2", "2026.1101.2", false},
		{"maven", "2026.1101.2", "2026.1101.1", false},
		{"maven", "1.0.0-SNAPSHOT", "1.0.0", true},
		{"maven", "1.0.0-alpha", "1.0.0-beta", true},
		{"maven", "v1.2.3", "1.2.3", false},
		// NPM SemVer
		{"npm", "1.0.0-alpha", "1.0.0-alpha.1", true},
		{"npm", "1.0.0-1", "1.0.0-alpha", true},
		{"npm", "1.0.0-rc.1", "1.0.0", true},
		{"npm", "1.0.0+a", "1.0.0+b", false},
		// Go (mixing calver and Go spelling)
		{"go", "v0.20261204.81632", "2026.1204.90000", true},
		{"go", "v0.20261204.81632", "2026.1204.81632", false},
		{"go", "v0.20260919.40352", "v0.20261006.100", true},
		// Docker
		{"docker", "2026.1101.1", "2026.1101.2", true},
	}
	for _, tc := range cases {
		if got := version.Newer(tc.eco, tc.cur, tc.cand); got != tc.want {
			t.Errorf("Newer(%q, %q, %q) = %v, want %v", tc.eco, tc.cur, tc.cand, got, tc.want)
		}
	}
}
