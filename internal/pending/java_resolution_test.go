package pending

import (
	"reflect"
	"testing"
)

// Ported from the retired Java PendingChangesTest and GlobsTest (qits-4301).

func dJDockerPin(name, ver, loc string) Pin {
	return Pin{Repository: "qits-build-images-oci", ManifestPath: "release-tools.Dockerfile", Ecosystem: "docker", Name: name, Version: ver, Kind: KindInternal, Location: loc}
}

func TestJavaPendingChanges_TheReleaseToolsArgPin(t *testing.T) {
	const img = "qits/qits-release"
	latest := latestOf(Latest{Ecosystem: "docker", Name: img, Latest: "2026.1220.201858"})

	t.Run("a qits-release release moves the release-tools ARG pin forward", func(t *testing.T) {
		pin := dJDockerPin(img, "2026.1214.4808", "arg:QITS_RELEASE_IMAGE")
		res := Resolve([]Pin{pin}, latest, nil, nil)
		want := Change{Ecosystem: "docker", ManifestPath: "release-tools.Dockerfile", Name: img, From: strp("2026.1214.4808"), To: "2026.1220.201858", Location: strp("arg:QITS_RELEASE_IMAGE")}
		if len(res.Planned) != 1 || !reflect.DeepEqual(res.Planned[0].Change, want) {
			t.Fatalf("planned = %+v, want %+v", res.Planned, want)
		}
	})
	t.Run("an ARG pin ahead of the latest is never moved back", func(t *testing.T) {
		pin := dJDockerPin(img, "2026.1221.10000", "arg:QITS_RELEASE_IMAGE")
		if v, ok := NewerVersion(pin, latest); ok {
			t.Fatalf("pending at %q, want nothing", v)
		}
	})
}

func TestJavaPendingChanges_ALatestThatCouldNotBeReadOffersNothing(t *testing.T) {
	pin := mavenPin("g:a", "1.0.0", "pom.xml", "")
	latest := latestOf(Latest{Ecosystem: "maven", Name: "g:a", Error: "maven metadata HTTP 502"})
	if v, ok := NewerVersion(pin, latest); ok {
		t.Fatalf("pending at %q, want nothing", v)
	}
	if res := Resolve([]Pin{pin}, latest, nil, nil); len(res.Planned) != 0 {
		t.Fatalf("planned = %+v", res.Planned)
	}
}

func TestJavaPendingChanges_AKindThisBuildDoesNotKnowIsReadAsUnresolved(t *testing.T) {
	pin := Pin{Ecosystem: "maven", Name: "g:a", Version: "1.0.0", Kind: "SOMETHING_NEWER"}
	latest := latestOf(Latest{Ecosystem: "maven", Name: "g:a", Latest: "2.0.0"})
	if _, ok := NewerVersion(pin, latest); ok {
		t.Error("an unknown kind must not be pending")
	}
	groups := []Group{{Name: "dependencies", Kind: KindInternal}, {Name: "external", Kind: KindExternal}}
	if g, ok := GroupOf(pin, groups); ok {
		t.Errorf("an unknown kind was claimed by %q", g)
	}
	if got := CountByGroup([]Pin{pin}, latest, groups, nil, nil); !reflect.DeepEqual(got, map[string]int{"dependencies": 0, "external": 0}) {
		t.Errorf("counts = %v", got)
	}
}

func TestJavaPendingChanges_Groups(t *testing.T) {
	kindPair := []Group{{Name: "dependencies", Kind: KindInternal}, {Name: "external", Kind: KindExternal}}
	for _, tc := range []struct {
		name   string
		groups []Group
		pin    Pin
		want   string
		ok     bool
	}{
		// theFallbackSplitsPinsByKindWhateverTheirEcosystem
		{"internal npm", kindPair, Pin{Ecosystem: "npm", Name: "@qits/ui", Kind: KindInternal}, "dependencies", true},
		{"external npm", kindPair, Pin{Ecosystem: "npm", Name: "react", Kind: KindExternal}, "external", true},
		{"internal docker", kindPair, Pin{Ecosystem: "docker", Name: "qits/base", Kind: KindInternal}, "dependencies", true},
		{"external docker", kindPair, Pin{Ecosystem: "docker", Name: "alpine", Kind: KindExternal}, "external", true},
		{"internal go", kindPair, Pin{Ecosystem: "go", Name: "qits.wohlben.eu/x", Kind: KindInternal}, "dependencies", true},
		{"external go", kindPair, Pin{Ecosystem: "go", Name: "github.com/x/y", Kind: KindExternal}, "external", true},
		{"internal gitlink", kindPair, Pin{Ecosystem: "gitlink", Name: "qits-sub", Kind: KindInternal}, "dependencies", true},
		// aKindGroupClaimsNothingByItsPatternsBecauseItHasNone: a kind group
		// claims by its kind only, whatever patterns it carries.
		{"kind group ignores patterns", []Group{{Name: "dependencies", Kind: KindInternal, Patterns: []string{"*"}}},
			Pin{Ecosystem: "maven", Name: "org.x:y", Kind: KindExternal}, "", false},
		// aGroupKindThisBuildDoesNotKnowClaimsNothingRatherThanEverything
		{"unknown group kind", []Group{{Name: "mystery", Kind: "MYSTERY"}},
			Pin{Ecosystem: "maven", Name: "org.x:y", Kind: KindExternal}, "", false},
		{"unknown group kind beside the pair", append([]Group{{Name: "mystery", Kind: "MYSTERY"}}, kindPair...),
			Pin{Ecosystem: "maven", Name: "org.x:y", Kind: KindExternal}, "external", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := GroupOf(tc.pin, tc.groups)
			if got != tc.want || ok != tc.ok {
				t.Errorf("GroupOf = (%q, %v), want (%q, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestJavaPendingChanges_TheShaComparisonIsADifferenceAndNotAnOrder(t *testing.T) {
	low := "0123456789abcdef0123456789abcdef01234567"
	high := "fedcba9876543210fedcba9876543210fedcba98"
	for _, tc := range []struct{ pinned, released string }{{low, high}, {high, low}} {
		pin := Pin{Ecosystem: "gitlink", Name: "qits-sub", Version: tc.pinned, Kind: KindInternal}
		latest := latestOf(Latest{Ecosystem: "gitlink", Name: "qits-sub", Latest: "2026.1201.1", SourceURL: FormatGitlinkSha(tc.released)})
		if v, ok := NewerVersion(pin, latest); !ok || v != "2026.1201.1" {
			t.Errorf("pinned %s, released %s: (%q, %v), want pending at the release", tc.pinned[:7], tc.released[:7], v, ok)
		}
	}
}

func TestJavaPendingChanges_SharedProperties(t *testing.T) {
	const loc = "property:qits.eventstream.version"
	a := mavenPin("eu.wohlben.qits:eventstream-api", "2026.811.1", "pom.xml", loc)
	b := mavenPin("eu.wohlben.qits:eventstream-client", "2026.811.1", "pom.xml", loc)

	t.Run("a shared property no reader is behind on asks nothing", func(t *testing.T) {
		pub := &fakePublished{}
		cur := latestOf(
			Latest{Ecosystem: "maven", Name: a.Name, Latest: "2026.811.1"},
			Latest{Ecosystem: "maven", Name: b.Name, Latest: "2026.811.1"},
		)
		res := Resolve([]Pin{a, b}, cur, nil, pub)
		if len(pub.calls) != 0 {
			t.Errorf("asked the registry %v", pub.calls)
		}
		if len(res.Planned)+len(res.Held)+len(res.Blocked) != 0 {
			t.Errorf("res = %+v", res)
		}
	})

	t.Run("the same property in two manifests is not shared", func(t *testing.T) {
		other := mavenPin(b.Name, "2026.811.1", "svc/pom.xml", loc)
		latest := latestOf(
			Latest{Ecosystem: "maven", Name: a.Name, Latest: "2026.821.3"},
			Latest{Ecosystem: "maven", Name: b.Name, Latest: "2026.815.1"},
		)
		pub := &fakePublished{}
		res := Resolve([]Pin{a, other}, latest, nil, pub)
		if len(pub.calls) != 0 {
			t.Errorf("asked the registry %v: each manifest's property is its own", pub.calls)
		}
		got := map[string]string{}
		for _, p := range res.Planned {
			got[p.Change.ManifestPath+" "+p.Change.Name] = p.Change.To
		}
		want := map[string]string{"pom.xml " + a.Name: "2026.821.3", "svc/pom.xml " + b.Name: "2026.815.1"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("planned = %v, want %v", got, want)
		}
	})
}

func TestJavaPendingChanges_AnAlreadyPinnedPactIsMovedNotAdopted(t *testing.T) {
	const prov = "qits-ci"
	name := PactCoordinate("qits-landing-app", prov)
	pinned := mavenPin(name, "2026.1101.1", "contracts/pom.xml", "dependency:eu.wohlben.qits:qits-landing-app-pacts-qits-ci")
	pins := WithPactAdoptions(prov, []Pin{pinned}, []string{"qits-landing-app"})
	if len(pins) != 1 {
		t.Fatalf("pins = %+v, want no adoption beside the pinned jar", pins)
	}
	latest := latestOf(Latest{Ecosystem: "maven", Name: name, Latest: "2026.1201.1"})
	res := Resolve(pins, latest, nil, nil)
	if len(res.Planned) != 1 {
		t.Fatalf("planned = %+v", res.Planned)
	}
	c := res.Planned[0].Change
	if IsPactAdoptionChange(c) || c.From == nil || *c.From != "2026.1101.1" || c.To != "2026.1201.1" || c.ManifestPath != "contracts/pom.xml" {
		t.Errorf("change = %+v, want a move of the pinned jar", c)
	}
}

func TestJavaGlobs_AScopeGlobMatchesAcrossTheSlash(t *testing.T) {
	for _, v := range []string{"@qits/ui", "@qits/ui-kit", "@qits/a/b"} {
		if !GlobMatch("@qits/*", v) {
			t.Errorf("@qits/* should match %q", v)
		}
	}
	if GlobMatch("@qits/*", "@other/ui") {
		t.Error("@qits/* must not match another scope")
	}
}
