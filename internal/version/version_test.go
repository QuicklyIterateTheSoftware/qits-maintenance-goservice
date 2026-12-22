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

func TestDockerVariant(t *testing.T) {
	for tag, want := range map[string]string{
		"v0.33.0":                       "3|",
		" 0.33.0 ":                      "3|",
		"3.22":                          "2|",
		"3.20":                          "2|",
		"16":                            "1|",
		"24-alpine":                     "1|-alpine",
		"26.15.1-alpine":                "3|-alpine",
		"v0.33.0-rootless":              "3|-rootless",
		"3.9-eclipse-temurin-25":        "2|-eclipse-temurin-25",
		"3.9-eclipse-temurin-25-alpine": "2|-eclipse-temurin-25-alpine",
		"3.9-Eclipse-Temurin-25":        "2|-eclipse-temurin-25",
		"21-jre":                        "1|-jre",
		"v1.0.0-rc1":                    "3|-rc1",
		"latest":                        "0|latest",
		"Edge":                          "0|edge",
		"20261128":                      "date|",
		"20261128-foo":                  "date|-foo",
		"20261301":                      "1|", // month 13 is no date
		"20261128.1":                    "2|",
		"1234567":                       "1|",
	} {
		if got := version.DockerVariant(tag); got != want {
			t.Errorf("DockerVariant(%q) = %q, want %q", tag, got, want)
		}
	}
}

func TestHighestInVariant(t *testing.T) {
	buildkit := []string{"v0.32.0", "v0.33.0", "v0.33.0-rootless", "v0.32.0-rootless"}
	maven := []string{"3.9-eclipse-temurin-25", "3.9-eclipse-temurin-25-alpine", "3.9.12-eclipse-temurin-25", "3.9-eclipse-temurin-21"}
	alpine := []string{"3", "4", "3.21", "3.22", "3.22.2", "3.23", "20261128", "20250101", "edge", "latest"}
	node := []string{"24-alpine", "26-alpine", "26.15.1-alpine", "24.11-alpine", "26-alpine3.22"}
	temurin := []string{"25-jre", "27-jre", "27.0.1.0-jre", "25.0.1_8-jre"}
	for _, tc := range []struct {
		name      string
		published []string
		pin       string
		want      string
		ok        bool
	}{
		{"buildkit plain", buildkit, "v0.30.0", "v0.33.0", true},
		{"buildkit rootless", buildkit, "v0.30.0-rootless", "v0.33.0-rootless", true},
		{"maven temurin 25", maven, "3.9-eclipse-temurin-25", "3.9-eclipse-temurin-25", true},
		{"maven temurin 25 alpine", maven, "3.9-eclipse-temurin-25-alpine", "3.9-eclipse-temurin-25-alpine", true},
		{"alpine 2-component", alpine, "3.22", "3.23", true},
		{"alpine 1-component never a date", alpine, "3", "4", true},
		{"alpine date", alpine, "20250101", "20261128", true},
		{"node alpine", node, "24-alpine", "26-alpine", true},
		{"temurin jre", temurin, "25-jre", "27-jre", true},
		{"no tag of the shape", maven, "3.9", "", false},
		{"no tag of the shape either", buildkit, "1-alpine", "", false},
	} {
		got, ok := version.HighestInVariant(version.EcosystemDocker, tc.published, version.DockerVariant(tc.pin))
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s: HighestInVariant = (%q, %v), want (%q, %v)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
	// Other ecosystems have no shapes: the variant is ignored.
	for _, eco := range []string{version.EcosystemMaven, version.EcosystemNPM, version.EcosystemGo} {
		pub := []string{"1.0.0", "1.2.0", "1.10.0"}
		if eco == version.EcosystemGo {
			pub = []string{"v1.0.0", "v1.2.0", "v1.10.0"}
		}
		want, _ := version.Highest(eco, pub)
		if got, ok := version.HighestInVariant(eco, pub, "1|-alpine"); got != want || !ok {
			t.Errorf("%s: HighestInVariant = (%q, %v), want Highest's %q", eco, got, ok, want)
		}
	}
}

func TestMajorityDockerVariant(t *testing.T) {
	for _, tc := range []struct {
		pinned []string
		want   string
	}{
		{nil, ""},
		{[]string{"v0.33.0"}, "3|"},
		{[]string{"3.9-eclipse-temurin-25", "3.9-eclipse-temurin-25-alpine", "3.10-eclipse-temurin-25"}, "2|-eclipse-temurin-25"},
		{[]string{"v0.33.0-rootless", "v0.33.0", "v0.32.0-rootless"}, "3|-rootless"},
		{[]string{"3.22", "3.21", "20261128"}, "2|"},
		// A tie goes to the lexicographically smallest shape, whatever the order.
		{[]string{"21-jre", "21-jdk"}, "1|-jdk"},
		{[]string{"21-jdk", "21-jre"}, "1|-jdk"},
		{[]string{"v0.33.0-rootless", "v0.33.0"}, "3|"},
	} {
		if got := version.MajorityDockerVariant(tc.pinned); got != tc.want {
			t.Errorf("MajorityDockerVariant(%v) = %q, want %q", tc.pinned, got, tc.want)
		}
	}
}
