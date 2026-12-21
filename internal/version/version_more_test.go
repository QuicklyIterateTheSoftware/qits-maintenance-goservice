package version_test

import (
	"math/big"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

func TestCalverToGoRejects(t *testing.T) {
	for _, in := range []string{"", "abc", "2026.1204", "26.1204.1", "2026.0.5", "2026.1300.5", "2026.1200.5", "2026.1232.5", "2026.1201.5.6"} {
		if got, ok := version.CalverToGo(in); ok {
			t.Errorf("CalverToGo(%q) = %q, want rejection", in, got)
		}
	}
}

func TestCalverToGoTrimsAndStripsLeadingZeros(t *testing.T) {
	got, ok := version.CalverToGo("  2026.1204.0081632 ")
	if !ok || got != "v0.20261204.81632" {
		t.Fatalf("got (%q, %v)", got, ok)
	}
	got, ok = version.CalverToGo("2026.1204.000")
	if !ok || got != "v0.20261204.0" {
		t.Fatalf("zero time: got (%q, %v)", got, ok)
	}
}

func TestCalverFromGoRejects(t *testing.T) {
	for _, in := range []string{"", "v1.0.0", "v0.20261304.1", "v0.20260004.1", "v0.20261200.1", "v0.20261232.1", "v0.20261204.01"} {
		if got, ok := version.CalverFromGo(in); ok {
			t.Errorf("CalverFromGo(%q) = %q, want rejection", in, got)
		}
	}
}

func TestGoSpelling(t *testing.T) {
	for in, want := range map[string]string{
		"2026.1204.81632":   "v0.20261204.81632",
		" v1.2.3 ":          "v1.2.3",
		"not-a-calver":      "not-a-calver",
		"2026.1300.1":       "2026.1300.1",
		"":                  "",
		"v0.20261204.81632": "v0.20261204.81632",
	} {
		if got := version.GoSpelling(in); got != want {
			t.Errorf("GoSpelling(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsCalver(t *testing.T) {
	for in, want := range map[string]bool{"2026.1.2": true, "1": true, "": false, "1.": false, "1.a": false, "v1.2": false} {
		if got := version.IsCalver(in); got != want {
			t.Errorf("IsCalver(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestCompareCalver(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"2026.1.2", "2026.1.2", 0},
		{"2026.1.2", "2026.1.10", -1},
		{"2026.2", "2026.1.9", 1},
		{"1.0", "1.0.0", 0},
		{"1", "1.0.1", -1},
		{"1.2.3", "1.2", 1},
		{"123456789012345678901234567890", "123456789012345678901234567891", -1},
		{"1.2", "abc", 1},
		{"abc", "1.2", -1},
		{"abc", "abd", -1},
		{"b", "a", 1},
		{"x", "x", 0},
	} {
		if got := version.CompareCalver(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareCalver(%q,%q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestParseSemVer(t *testing.T) {
	sv, ok := version.ParseSemVer(" v1.2.3-rc.1+build.5 ")
	if !ok {
		t.Fatal("not parsed")
	}
	if sv.Major.Cmp(big.NewInt(1)) != 0 || sv.Minor.Cmp(big.NewInt(2)) != 0 || sv.Patch.Cmp(big.NewInt(3)) != 0 || sv.Prerelease != "rc.1" {
		t.Fatalf("got %+v", sv)
	}
	if sv, ok := version.ParseSemVer("1.2.3"); !ok || sv.Prerelease != "" {
		t.Fatalf("plain: %+v %v", sv, ok)
	}
	for _, bad := range []string{"", "1.2", "01.2.3", "1.2.3-", "1.2.3-01", "a.b.c", "1.2.3.4"} {
		if _, ok := version.ParseSemVer(bad); ok {
			t.Errorf("ParseSemVer(%q) accepted", bad)
		}
	}
}

func TestCompareSemVer(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"2.0.0", "1.9.9", 1},
		{"1.2.0", "1.10.0", -1},
		{"1.0.5", "1.0.4", 1},
		{"1.0.0", "1.0.0-rc.1", 1},
		{"1.0.0-rc.1", "1.0.0", -1},
		{"1.0.0-alpha", "1.0.0-alpha.1", -1},
		{"1.0.0-alpha.1", "1.0.0-alpha", 1},
		{"1.0.0-alpha.2", "1.0.0-alpha.10", -1},
		{"1.0.0-alpha", "1.0.0-beta", -1},
		{"1.0.0-1", "1.0.0-alpha", -1},
		{"1.0.0-alpha", "1.0.0-1", 1},
		{"1.0.0-rc.1", "1.0.0-rc.1", 0},
		{"junk", "1.0.0", -1},
		{"1.0.0", "junk", 1},
		{"JUNK", "junk", 0},
		{" a ", "b", -1},
	} {
		if got := version.CompareSemVer(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareSemVer(%q,%q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestCompareMaven(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"1.0", "1.0", 0},
		{"v1.0", "1.0", 0},
		{"1.0", "1.0.0", 0},
		{"1.0.0", "1.0", 0},
		{"1.0", "1.0.1", -1},
		{"1.0.1", "1.0", 1},
		{"1.0", "1.0-alpha", 1},
		{"1.0-alpha", "1.0", -1},
		{"1.0", "1.0-ga", 0},
		{"1.0", "1.0-final", 0},
		{"1.0-ga", "1.0", 0},
		{"1.0", "1.0-sp1", -1},
		{"1.0-sp1", "1.0", 1},
		{"1.0", "1.0-foo", -1},
		{"1.0-foo", "1.0", 1},
		{"1.0-alpha", "1.0-beta", -1},
		{"1.0-rc", "1.0-cr", 1}, // same rank, spelling decides
		{"1.0-milestone", "1.0-rc", -1},
		{"1.0-snapshot", "1.0-rc", 1},
		{"1.0-foo", "1.0-bar", 1},
		{"1.0-bar", "1.0-foo", -1},
		{"1.0-a", "1.0-alpha", -1}, // same rank, spelling decides
		{"1.0.1", "1.0.alpha", 1},
		{"1.0.alpha", "1.0.1", -1},
		{"1.2", "1.10", -1},
		{"2026.1007.61854", "2026.1007.171656", -1},
		{"1.0.0-1", "1.0.0-sp", 1}, // a number outranks a qualifier
	} {
		if got := version.CompareMaven(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareMaven(%q,%q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestCompareDispatch(t *testing.T) {
	for _, tc := range []struct {
		eco, a, b string
		want      int
	}{
		{"NPM", "1.0.0-rc.1", "1.0.0", -1},
		{"go", "2026.1204.2", "v0.20261204.1", 1},
		{"docker", "1.0", "1.0.0", 0},
		{"gitlink", "1.0-alpha", "1.0", -1},
		{"", "1.1", "1.0", 1},
	} {
		if got := version.Compare(tc.eco, tc.a, tc.b); got != tc.want {
			t.Errorf("Compare(%q,%q,%q) = %d, want %d", tc.eco, tc.a, tc.b, got, tc.want)
		}
	}
}

func TestNewerEmptyIsNeverNewer(t *testing.T) {
	if version.Newer("maven", "", "1.0") || version.Newer("maven", "1.0", "") {
		t.Fatal("an empty side must never be newer")
	}
}

func TestPrerelease(t *testing.T) {
	for _, tc := range []struct {
		eco, v string
		want   bool
	}{
		{"maven", "", false},
		{"maven", "   ", false},
		{"maven", "1.0.0-SNAPSHOT", true},
		{"maven", "1.0.0.RC1", true},
		{"maven", "1.0.0-M3", true},
		{"maven", "1.0.0-preview", true},
		{"maven", "1.0.0", false},
		{"docker", "1.0.0-dev", true},
		{"npm", "1.0.0-beta.1", true},
		{"npm", "1.0.0", false},
		{"npm", "1.0-weird", true},
		{"npm", "weird", false},
		{"go", "v1.0.0-rc1", true},
		{"go", "v1.0.0", false},
		{"go", "2026.1204.1", false},
		{"go", "v1.0-x", true},
		{"go", "master", false},
	} {
		if got := version.Prerelease(tc.eco, tc.v); got != tc.want {
			t.Errorf("Prerelease(%q,%q) = %v, want %v", tc.eco, tc.v, got, tc.want)
		}
	}
}

func TestReadable(t *testing.T) {
	for _, tc := range []struct {
		eco, v string
		want   bool
	}{
		{"maven", "", false},
		{"maven", "anything", true},
		{"npm", "1.2.3", true},
		{"npm", "latest", false},
		{"go", "v1.2.3", true},
		{"go", "2026.1204.1", true},
		{"go", "main", false},
		{"docker", "1.2.3", true},
		{"docker", "v2026.1.1-alpine", true},
		{"docker", "latest", false},
		{"docker", "sha256:abc", false},
	} {
		if got := version.Readable(tc.eco, tc.v); got != tc.want {
			t.Errorf("Readable(%q,%q) = %v, want %v", tc.eco, tc.v, got, tc.want)
		}
	}
}

func TestHighest(t *testing.T) {
	for _, tc := range []struct {
		name      string
		eco       string
		published []string
		want      string
		ok        bool
	}{
		{"none", "npm", nil, "", false},
		{"nothing readable", "npm", []string{"latest", "next"}, "", false},
		{"release beats higher prerelease", "npm", []string{"1.0.0", "2.0.0-rc.1", "1.5.0"}, "1.5.0", true},
		{"only prereleases", "npm", []string{"1.0.0-alpha", "1.0.0-beta"}, "1.0.0-beta", true},
		{"trims", "maven", []string{" 1.0 ", "1.1-SNAPSHOT", "1.0.1"}, "1.0.1", true},
		{"unreadable skipped", "docker", []string{"latest", "1.2.3", "1.10.0"}, "1.10.0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := version.Highest(tc.eco, tc.published)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("Highest = (%q, %v), want (%q, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}
