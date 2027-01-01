package manifest

import (
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
)

var allRules = OwnershipRules{
	MavenGroups:   []string{"eu.wohlben.qits"},
	NPMScopes:     []string{"@qits"},
	ImagePrefixes: []string{"qits/"},
	GoPrefixes:    []string{"qits.wohlben.eu"},
}

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		eco, name, want string
	}{
		{"gitlink", "anything", pending.KindInternal},
		{"MAVEN", "eu.wohlben.qits:lib", pending.KindInternal},
		{"maven", "eu.wohlben.qits.sub:lib", pending.KindInternal},
		{"maven", "eu.wohlben.qits", pending.KindInternal},
		{"maven", "eu.wohlben.qitsx:lib", pending.KindExternal},
		{"maven", "org.apache:x", pending.KindExternal},
		{"npm", "@qits/ui", pending.KindInternal},
		{"npm", "@qitsx/ui", pending.KindExternal},
		{"npm", "left-pad", pending.KindExternal},
		{"docker", "qits/base", pending.KindInternal},
		{"docker", "library/alpine", pending.KindExternal},
		{"go", "qits.wohlben.eu", pending.KindInternal},
		{"go", "qits.wohlben.eu/qits-system-golib", pending.KindInternal},
		{"go", "qits.wohlben.eu.evil/x", pending.KindExternal},
		{"go", "github.com/x/y", pending.KindExternal},
		{"cargo", "serde", pending.KindUnresolved},
	} {
		if got := allRules.Classify(tc.eco, tc.name); got != tc.want {
			t.Errorf("Classify(%q,%q) = %q, want %q", tc.eco, tc.name, got, tc.want)
		}
	}
}

func TestParseReleasePacts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		raw       string
		providers []string
		problem   string
	}{
		{"blank", "  \n", nil, ""},
		{"invalid yaml", "a: [1", nil, "not valid yaml"},
		{"null document", "~", nil, ""},
		{"not a mapping", "- a\n- b", nil, "is not a mapping"},
		{"no contracts", "other: 1", nil, ""},
		{"null contracts", "contracts:", nil, ""},
		{"contracts scalar", "contracts: 3", nil, "`contracts` in"},
		{"no pacts", "contracts: {x: 1}", nil, ""},
		{"null pacts", "contracts:\n  pacts:", nil, ""},
		{"pacts list", "contracts:\n  pacts: [a]", nil, "`contracts.pacts` in"},
		{"sorted", "contracts:\n  pacts:\n    zeta: {}\n    ' alpha ': {}\n    '': {}\n", []string{"alpha", "zeta"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseReleasePacts(tc.raw)
			if !reflect.DeepEqual(got.Providers, tc.providers) {
				t.Errorf("providers = %v, want %v", got.Providers, tc.providers)
			}
			if tc.problem == "" && got.Problem != "" || !strings.Contains(got.Problem, tc.problem) {
				t.Errorf("problem = %q, want containing %q", got.Problem, tc.problem)
			}
		})
	}
}

func TestParseReleaseProvidersTable(t *testing.T) {
	for _, tc := range []struct {
		name     string
		raw      string
		provider string
		former   []string
		problem  string
	}{
		{"blank", "", "self", nil, ""},
		{"invalid yaml", "a: [1", "self", nil, "not valid yaml"},
		{"null doc", "~", "self", nil, ""},
		{"not a mapping", "- a", "self", nil, "is not a mapping"},
		{"no contracts", "x: 1", "self", nil, ""},
		{"contracts scalar", "contracts: 1", "self", nil, "`contracts` in"},
		{"provider string", "contracts:\n  provider: ' other '", "other", nil, ""},
		{"provider blank", "contracts:\n  provider: '  '", "self", nil, ""},
		{"provider non-string", "contracts:\n  provider: [a]", "self", nil, "`contracts.provider`"},
		{"former string", "contracts:\n  former-providers: old", "self", []string{"old"}, ""},
		{"former blank string", "contracts:\n  former-providers: ' '", "self", nil, ""},
		{"former list", "contracts:\n  former-providers: [b, a, b, ' ']", "self", []string{"a", "b"}, ""},
		{"former non-string entry", "contracts:\n  former-providers: [a, 3]", "self", []string{"a"}, "non-string entry"},
		{"former not list", "contracts:\n  former-providers: {a: 1}", "self", nil, "is not a list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseReleaseProviders(tc.raw, " self ")
			if got.Provider != tc.provider {
				t.Errorf("provider = %q, want %q", got.Provider, tc.provider)
			}
			if !reflect.DeepEqual(got.FormerProviders, tc.former) {
				t.Errorf("former = %v, want %v", got.FormerProviders, tc.former)
			}
			if tc.problem == "" && got.Problem != "" || !strings.Contains(got.Problem, tc.problem) {
				t.Errorf("problem = %q, want containing %q", got.Problem, tc.problem)
			}
		})
	}
}

func TestReleaseProvidersNames(t *testing.T) {
	r := ReleaseProviders{Provider: "b", FormerProviders: []string{"a", "b", ""}}
	if got := r.Names(); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("got %v", got)
	}
	if got := (ReleaseProviders{}).Names(); got != nil {
		t.Fatalf("got %v", got)
	}
}

func TestMemoryLimitFloorFor(t *testing.T) {
	m := MemoryLimitConfig{Floor: " 256m ", Floors: map[string]string{"app": " 512m ", "blank": " "}}
	for app, want := range map[string]string{"app": "512m", "blank": "256m", "other": "256m"} {
		if got := m.FloorFor(app); got != want {
			t.Errorf("FloorFor(%q) = %q, want %q", app, got, want)
		}
	}
	if got := (MemoryLimitConfig{}).FloorFor("x"); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestParseMaintenanceConfig(t *testing.T) {
	t.Run("blank", func(t *testing.T) {
		got, err := ParseMaintenanceConfig("  ")
		if err != nil || !reflect.DeepEqual(got, MaintenanceFile{}) {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
	t.Run("invalid yaml", func(t *testing.T) {
		if _, err := ParseMaintenanceConfig("groups: [1"); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("full", func(t *testing.T) {
		got, err := ParseMaintenanceConfig(`
groups:
  - name: " spring "
    deps: ["org.springframework:*", " ", "x:y"]
  - name: ""
    deps: [a]
  - name: empty
hold: [" foo ", ""]
dependency-bumps: false
dependency-bumps-reason: " frozen "
memory-limit:
  floor: 256m
  floors: { app: 512m, " ": 1g, nul: null }
  enabled: false
  reason: " by hand "
`)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Holds, []string{"foo"}) {
			t.Errorf("holds = %v", got.Holds)
		}
		if got.DependencyBumps == nil || *got.DependencyBumps || got.BumpsReason != "frozen" {
			t.Errorf("bumps = %v %q", got.DependencyBumps, got.BumpsReason)
		}
		ml := got.MemoryLimit
		if ml.Enabled == nil || *ml.Enabled || ml.Reason != "by hand" || ml.Floor != "256m" || ml.Problem != "" {
			t.Errorf("memory limit = %+v", ml)
		}
		if !reflect.DeepEqual(ml.Floors, map[string]string{"app": "512m"}) {
			t.Errorf("floors = %v", ml.Floors)
		}
	})
	t.Run("memory-limit short opt-out", func(t *testing.T) {
		got, _ := ParseMaintenanceConfig("memory-limit: false")
		if got.MemoryLimit.Enabled == nil || *got.MemoryLimit.Enabled {
			t.Fatalf("got %+v", got.MemoryLimit)
		}
	})
	t.Run("memory-limit absent or null", func(t *testing.T) {
		for _, raw := range []string{"hold: [a]", "memory-limit:", "memory-limit: ~"} {
			got, err := ParseMaintenanceConfig(raw)
			if err != nil || !reflect.DeepEqual(got.MemoryLimit, MemoryLimitConfig{}) {
				t.Errorf("%q: %+v %v", raw, got.MemoryLimit, err)
			}
		}
	})
	t.Run("memory-limit bad scalar", func(t *testing.T) {
		got, _ := ParseMaintenanceConfig("memory-limit: lots")
		if !strings.Contains(got.MemoryLimit.Problem, "neither a mapping nor true/false") {
			t.Fatalf("got %+v", got.MemoryLimit)
		}
	})
	t.Run("memory-limit sequence", func(t *testing.T) {
		got, _ := ParseMaintenanceConfig("memory-limit: [a]")
		if !strings.Contains(got.MemoryLimit.Problem, "neither a mapping nor true/false") {
			t.Fatalf("got %+v", got.MemoryLimit)
		}
	})
	t.Run("memory-limit mapping that does not decode", func(t *testing.T) {
		got, _ := ParseMaintenanceConfig("memory-limit:\n  enabled: [a]")
		if !strings.Contains(got.MemoryLimit.Problem, "does not parse") {
			t.Fatalf("got %+v", got.MemoryLimit)
		}
	})
}

const richPom = `<project>
  <parent>
    <groupId>org.springframework.boot</groupId>
    <artifactId>spring-boot-parent</artifactId>
    <version>3.2.0</version>
  </parent>
  <artifactId>child</artifactId>
  <properties>
    <lib.version>1.2.3</lib.version>
    <nested.version>${lib.version}</nested.version>
    <empty.version> </empty.version>
  </properties>
  <dependencyManagement><dependencies>
    <dependency><groupId>eu.wohlben.qits</groupId><artifactId>managed</artifactId><version>${lib.version}</version></dependency>
  </dependencies></dependencyManagement>
  <dependencies>
    <dependency><groupId>org.x</groupId><artifactId>literal</artifactId><version>2.0</version></dependency>
    <dependency><groupId>org.x</groupId><artifactId>literal</artifactId><version>2.0</version></dependency>
    <dependency><groupId>org.x</groupId><artifactId>nested</artifactId><version>${nested.version}</version></dependency>
    <dependency><groupId>org.x</groupId><artifactId>missing</artifactId><version>${nope}</version></dependency>
    <dependency><groupId>org.x</groupId><artifactId>partial</artifactId><version>${lib.version}-x</version></dependency>
    <dependency><groupId>org.x</groupId><artifactId>reactor</artifactId><version>${project.version}</version></dependency>
    <dependency><groupId>org.x</groupId><artifactId>rev</artifactId><version>${revision}</version></dependency>
    <dependency><groupId>org.x</groupId><artifactId>noversion</artifactId></dependency>
    <dependency><groupId></groupId><artifactId>nogroup</artifactId><version>1</version></dependency>
  </dependencies>
</project>`

func TestParsePomRich(t *testing.T) {
	pins, props := ParsePom("pom.xml", richPom, allRules, map[string]PomProp{"inherited": {Value: "9", File: "root/pom.xml"}})
	if props["inherited"].Value != "9" || props["lib.version"].File != "pom.xml" {
		t.Errorf("props = %+v", props)
	}
	if _, ok := props["empty.version"]; ok {
		t.Error("blank property kept")
	}
	got := map[string]ParsedPin{}
	for _, p := range pins {
		got[p.Location] = p
	}
	want := []struct {
		loc, name, ver, path, kind string
	}{
		{"parent", "org.springframework.boot:spring-boot-parent", "3.2.0", "pom.xml", pending.KindExternal},
		{"property:lib.version", "eu.wohlben.qits:managed", "1.2.3", "pom.xml", pending.KindInternal},
		{"dependency:org.x:literal", "org.x:literal", "2.0", "pom.xml", pending.KindExternal},
		{"dependency:org.x:nested", "org.x:nested", "${nested.version}", "pom.xml", pending.KindUnresolved},
		{"dependency:org.x:missing", "org.x:missing", "${nope}", "pom.xml", pending.KindUnresolved},
		{"dependency:org.x:partial", "org.x:partial", "${lib.version}-x", "pom.xml", pending.KindUnresolved},
		{"dependency:org.x:reactor", "org.x:reactor", "${project.version}", "pom.xml", pending.KindReactor},
		{"dependency:org.x:rev", "org.x:rev", "${revision}", "pom.xml", pending.KindReactor},
	}
	if len(pins) != len(want) {
		t.Fatalf("got %d pins: %+v", len(pins), pins)
	}
	for _, w := range want {
		p, ok := got[w.loc]
		if !ok {
			t.Errorf("missing %s", w.loc)
			continue
		}
		if p.Name != w.name || p.Version != w.ver || p.ManifestPath != w.path || p.Kind != w.kind || p.Ecosystem != "maven" {
			t.Errorf("%s = %+v", w.loc, p)
		}
	}
}

func TestParsePomPropertyFromParentFile(t *testing.T) {
	child := `<project><dependencies><dependency><groupId>org.x</groupId><artifactId>a</artifactId><version>${v}</version></dependency></dependencies></project>`
	pins, _ := ParsePom("child/pom.xml", child, allRules, map[string]PomProp{"v": {Value: "4.5", File: "pom.xml"}})
	if len(pins) != 1 || pins[0].ManifestPath != "pom.xml" || pins[0].Version != "4.5" || pins[0].Location != "property:v" {
		t.Fatalf("got %+v", pins)
	}
}

func TestParsePomMalformed(t *testing.T) {
	parent := map[string]PomProp{"k": {Value: "v"}}
	pins, props := ParsePom("pom.xml", "<project><unclosed>", allRules, parent)
	if pins != nil || !reflect.DeepEqual(props, parent) {
		t.Fatalf("got %+v %+v", pins, props)
	}
}

func TestDedupePins(t *testing.T) {
	a := ParsedPin{ManifestPath: "pom.xml", Ecosystem: "maven", Name: "x:y", Location: "property:v", Version: "1"}
	b := a
	b.Version = "2"
	c := a
	c.ManifestPath = "other/pom.xml"
	got := DedupePins([]ParsedPin{a, b, c})
	if len(got) != 2 || got[0].Version != "1" || got[1].ManifestPath != "other/pom.xml" {
		t.Fatalf("got %+v", got)
	}
	if got := DedupePins(nil); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestParsePackageJSON(t *testing.T) {
	pkg := `{
  "dependencies": {"@qits/ui": "^1.2.0", "left-pad": "~1.3.0", "exact": "2.0.0", "blank": " ", "tagged": "latest", "locked": "^3.0.0"},
  "devDependencies": {"jest": ">=29.0.0"}
}`
	lock := `{
  "packages": {
    "": {"version": "0.0.1"},
    "node_modules/locked": {"version": "3.4.5"},
    "node_modules/@qits/ui": {"version": "1.2.9"},
    "node_modules/a/node_modules/locked": {"version": "0.0.1"},
    "src/other": {"version": "7.0.0"},
    "node_modules/noversion": {}
  },
  "dependencies": {"left-pad": {"version": "1.3.1"}, "locked": {"version": "ignored"}, "empty": {}}
}`
	pins := ParsePackageJSON("web/package.json", pkg, lock, allRules)
	byLoc := map[string]ParsedPin{}
	for _, p := range pins {
		byLoc[p.Location] = p
	}
	if len(pins) != 6 {
		t.Fatalf("got %d pins: %+v", len(pins), pins)
	}
	check := func(loc, ver, kind, rng string) {
		t.Helper()
		p, ok := byLoc[loc]
		if !ok {
			t.Fatalf("missing %s", loc)
		}
		if p.Version != ver || p.Kind != kind || p.Ecosystem != "npm" || p.ManifestPath != "web/package.json" {
			t.Errorf("%s = %+v", loc, p)
		}
		if rng == "" && p.Range != nil || rng != "" && (p.Range == nil || *p.Range != rng) {
			t.Errorf("%s range = %v, want %q", loc, p.Range, rng)
		}
	}
	check("dependencies:@qits/ui", "1.2.9", pending.KindInternal, "^1.2.0")
	check("dependencies:left-pad", "1.3.1", pending.KindExternal, "~1.3.0")
	check("dependencies:exact", "2.0.0", pending.KindExternal, "")
	check("dependencies:tagged", "latest", pending.KindUnresolved, "")
	check("dependencies:locked", "3.4.5", pending.KindExternal, "^3.0.0")
	check("devDependencies:jest", ">=29.0.0", pending.KindUnresolved, "")
	if pins[0].Location != "dependencies:@qits/ui" {
		t.Errorf("not sorted by name within a section: %v", pins[0].Location)
	}
}

// A range counts as what pnpm-lock.yaml installs (qits-5494).
func TestParsePackageJSONWithAPnpmLock(t *testing.T) {
	pkg := `{"dependencies":{"@qits/angular":"2026.1.1","vite":"^8.0.0","linked":"^1.0.0"},"devDependencies":{"@qits/x-golden-masters":"^2026.1226.1"}}`
	lock := `lockfileVersion: '9.0'

importers:

  .:
    dependencies:
      '@qits/angular':
        specifier: 2026.1.1
        version: 2026.1.1(@angular/core@22.2.2(rxjs@7.8.2))
      linked:
        specifier: ^1.0.0
        version: link:../linked
      vite:
        specifier: ^8.0.0
        version: 8.3.0
    devDependencies:
      '@qits/x-golden-masters':
        specifier: ^2026.1226.1
        version: 2026.1227.5
  other:
    dependencies:
      vite:
        specifier: ^7.0.0
        version: 7.0.0
`
	got := map[string]string{}
	for _, p := range ParsePackageJSON("package.json", pkg, lock, allRules) {
		got[p.Name] = p.Version
	}
	want := map[string]string{"@qits/angular": "2026.1.1", "vite": "8.3.0", "linked": "1.0.0", "@qits/x-golden-masters": "2026.1227.5"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestParsePackageJSONMalformed(t *testing.T) {
	if got := ParsePackageJSON("p.json", "{nope", "", allRules); got != nil {
		t.Fatalf("got %+v", got)
	}
	for _, lock := range []string{"", "  ", "{broken"} {
		pins := ParsePackageJSON("p.json", `{"dependencies":{"a":"^1.0.0"}}`, lock, allRules)
		if len(pins) != 1 || pins[0].Version != "1.0.0" {
			t.Errorf("lock %q: %+v", lock, pins)
		}
	}
}

func TestParseDockerfileMixed(t *testing.T) {
	df := `# comment
ARG BASE=registry.example.com:5000/qits/base:1.2.3
ARG A=reg.io/x/y:2.0 B="reg.io/p/q:3.0" C=plain NOEQ 1BAD=reg.io/a/b:1
ARG URL=https://host/path:1
ARG DIGEST=reg.io/a/b@sha256:abc
ARG TPL=reg.io/a/${NAME}:1
ARG TPL2=reg.io/a/b:${TAG}
ARG NOTAG=reg.io/a/b
ARG LATEST=reg.io/a/b:latest

FROM --platform=linux/amd64 golang:1.22 AS build
FROM build AS again
FROM scratch
FROM ${BASE}
FROM alpine@sha256:abcd
FROM registry.example.com/qits/runtime:2026.1.1
FROM untagged
FROM from-build
from LOCALHOST:5000/foo:9
`
	pins := ParseDockerfile("Dockerfile", df, allRules)
	type row struct{ loc, name, ver, kind string }
	var got []row
	for _, p := range pins {
		if p.Ecosystem != "docker" || p.ManifestPath != "Dockerfile" {
			t.Errorf("bad pin %+v", p)
		}
		got = append(got, row{p.Location, p.Name, p.Version, p.Kind})
	}
	want := []row{
		{"arg:BASE", "qits/base", "1.2.3", pending.KindInternal},
		{"arg:A", "x/y", "2.0", pending.KindExternal},
		{"arg:B", "p/q", "3.0", pending.KindExternal},
		{"arg:LATEST", "a/b", "latest", pending.KindUnresolved},
		{"FROM:golang", "golang", "1.22", pending.KindExternal},
		{"FROM:qits/runtime", "qits/runtime", "2026.1.1", pending.KindInternal},
		{"FROM:foo", "foo", "9", pending.KindExternal},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

func TestSplitDockerImage(t *testing.T) {
	for _, tc := range []struct {
		in, name, tag string
		ok            bool
	}{
		{"alpine:3", "alpine", "3", true},
		{"alpine", "", "", false},
		{"host:5000/img", "", "", false},
		{":tag", "", "", false},
		{"img:", "", "", false},
		{"ghcr.io/o/i:1", "o/i", "1", true},
		{"localhost:5000/i:1", "i", "1", true},
		{"localhost/i:1", "localhost/i", "1", true},
		{"o/i:1", "o/i", "1", true},
		{"$REG/i:1", "i", "1", true},
		{"${REG}/i:1", "i", "1", true},
		{"registry.qits.${QITS_DOMAIN}/qits/x:1", "qits/x", "1", true},
		{"${IMAGE:-registry.qits.wohlben.eu/qits/x:1.0}", "${IMAGE:-registry.qits.wohlben.eu/qits/x", "1.0}", true},
	} {
		name, tag, ok := splitDockerImage(tc.in)
		if name != tc.name || tag != tc.tag || ok != tc.ok {
			t.Errorf("splitDockerImage(%q) = (%q,%q,%v), want (%q,%q,%v)", tc.in, name, tag, ok, tc.name, tc.tag, tc.ok)
		}
	}
}

func TestParseGoMod(t *testing.T) {
	mod := `module example.com/m

go 1.22

// a comment
require github.com/single/dep v1.0.0
require github.com/ind/single v1.0.0 // indirect
require(
	ignored v0
)

require (
	qits.wohlben.eu/qits-system-golib v0.20261204.1 // pinned
	github.com/x/y v1.2.3
	github.com/x/ind v2.0.0 // indirect
	// only a comment
	lonely
	// trailing
)

replace github.com/x/y => ../y
`
	pins := ParseGoMod("go.mod", mod, allRules)
	type row struct{ name, ver, kind string }
	var got []row
	for _, p := range pins {
		if p.Ecosystem != "go" || p.ManifestPath != "go.mod" || p.Location != "require:"+p.Name {
			t.Errorf("bad pin %+v", p)
		}
		got = append(got, row{p.Name, p.Version, p.Kind})
	}
	want := []row{
		{"github.com/single/dep", "v1.0.0", pending.KindExternal},
		{"ignored", "v0", pending.KindExternal},
		{"qits.wohlben.eu/qits-system-golib", "v0.20261204.1", pending.KindInternal},
		{"github.com/x/y", "v1.2.3", pending.KindExternal},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestParseGoModShortRequire(t *testing.T) {
	if got := ParseGoMod("go.mod", "require lonely\n", allRules); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestParseGitmodules(t *testing.T) {
	content := `# header
; other comment
stray = ignored
[submodule "svc"]
	path = components/a/svc
	url = ../qits-svc.git
	branch = main
[submodule "no-path"]
	url = ../x.git
[submodule "named"]
	path = components/b/named
[submodule  "last" ]
	path = p/last
	url = https://host/org/last-repo
	=novalue
`
	got := ParseGitmodules(content)
	want := []GitmoduleEntry{
		{Name: "qits-svc", Path: "components/a/svc", URL: "../qits-svc.git"},
		{Name: "named", Path: "components/b/named"},
		{Name: "last-repo", Path: "p/last", URL: "https://host/org/last-repo"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	if got := ParseGitmodules(""); got != nil {
		t.Fatalf("got %+v", got)
	}
}

func TestRepoFromURL(t *testing.T) {
	for in, want := range map[string]string{
		" ../a-b.git ":      "a-b",
		"https://h/o/r.git": "r",
		"plain":             "plain",
		"":                  "",
	} {
		if got := repoFromURL(in); got != want {
			t.Errorf("repoFromURL(%q) = %q, want %q", in, got, want)
		}
	}
}
