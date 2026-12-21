package version_test

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// Ported from the retired Java SemVerTest and VersionOrderTest (qits-4301).

func TestJavaSemVer_BuildMetadataDoesNotChangeTheVersion(t *testing.T) {
	for _, pair := range [][2]string{
		{"1.0.0+a", "1.0.0+b"},
		{"1.0.0", "1.0.0+build.7"},
		{"1.0.0-rc.1+x", "1.0.0-rc.1"},
	} {
		if got := version.CompareSemVer(pair[0], pair[1]); got != 0 {
			t.Errorf("CompareSemVer(%q, %q) = %d, want 0", pair[0], pair[1], got)
		}
	}
}

func TestJavaSemVer_ALongVersionStringIsStillCompared(t *testing.T) {
	big := "123456789012345678901234567890"
	longPre := strings.Repeat("alpha.", 200) + "1"
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{big + ".0.0", big + ".0.1", -1},
		{"1." + big + ".0", "1." + big + "1.0", -1},
		{"1.0.0-" + big, "1.0.0-" + big + "1", -1},
		{"1.0.0-" + longPre, "1.0.0-" + strings.Repeat("alpha.", 200) + "2", -1},
		{"1.0.0-" + longPre, "1.0.0-" + longPre, 0},
	} {
		if got := version.CompareSemVer(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareSemVer(%.40q…, %.40q…) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestJavaVersionOrder_AGoPseudoVersionIsAPrereleaseAndALeadingZeroIsNoVersion(t *testing.T) {
	pseudo := "v0.0.0-20240101120000-abcdef123456"
	if !version.Readable(version.EcosystemGo, pseudo) {
		t.Fatalf("%s should be readable", pseudo)
	}
	if !version.Prerelease(version.EcosystemGo, pseudo) {
		t.Errorf("%s should be a prerelease", pseudo)
	}
	if got, _ := version.Highest(version.EcosystemGo, []string{pseudo, "v0.0.1"}); got != "v0.0.1" {
		t.Errorf("Highest = %q, want the release over the pseudo-version", got)
	}
	for _, bad := range []string{"v01.2.3", "v1.02.3", "v1.2.03"} {
		if version.Readable(version.EcosystemGo, bad) {
			t.Errorf("%s has a leading zero and must not be readable", bad)
		}
	}
}
