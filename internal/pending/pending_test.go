package pending

import (
	"reflect"
	"sort"
	"testing"
)

func strp(s string) *string { return &s }

func TestActionable(t *testing.T) {
	cases := map[string]bool{
		KindInternal:   true,
		KindExternal:   true,
		KindReactor:    false,
		KindUnresolved: false,
		"":             false,
		"internal":     false,
	}
	for kind, want := range cases {
		if got := Actionable(kind); got != want {
			t.Errorf("Actionable(%q) = %v, want %v", kind, got, want)
		}
	}
}

func TestKnownEcosystem(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"maven", "maven", true},
		{" MAVEN ", "maven", true},
		{"npm", "npm", true},
		{"Docker", "docker", true},
		{"gitlink", "gitlink", true},
		{"go", "go", true},
		{"pypi", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := KnownEcosystem(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("KnownEcosystem(%q) = (%q, %v), want (%q, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestGlobToRegex(t *testing.T) {
	cases := map[string]string{
		"":                    "^$",
		"*":                   "^.*$",
		"a?c":                 "^a.c$",
		"eu.wohlben.qits:*":   `^eu\.wohlben\.qits:.*$`,
		"org.(x)+[y]{z}|^$\\": `^org\.\(x\)\+\[y\]\{z\}\|\^\$\\$`,
	}
	for glob, want := range cases {
		if got := GlobToRegex(glob); got != want {
			t.Errorf("GlobToRegex(%q) = %q, want %q", glob, got, want)
		}
	}
}

func TestGlobMatch(t *testing.T) {
	cases := []struct {
		glob, value string
		want        bool
	}{
		{"", "", true},
		{"", "x", false},
		{"*", "", true},
		{"*", "anything", true},
		{"eu.wohlben.qits:*", "eu.wohlben.qits:qits-eventstream", true},
		{"eu.wohlben.qits:*", "euXwohlben.qits:qits-eventstream", false},
		{"org.springframework*", "org.springframework.boot:spring-boot", true},
		{"a?c", "abc", true},
		{"a?c", "ac", false},
		{"a?c", "abbc", false},
		{"Foo", "foo", false},
		{"a+b", "a+b", true},
		{"a+b", "aab", false},
		{"(x)", "(x)", true},
		{"[ab]", "a", false},
		{"[ab]", "[ab]", true},
		{"*-pacts-*", "eu.wohlben.qits:a-pacts-b", true},
	}
	for _, c := range cases {
		if got := GlobMatch(c.glob, c.value); got != c.want {
			t.Errorf("GlobMatch(%q, %q) = %v, want %v", c.glob, c.value, got, c.want)
		}
	}
}

func TestGlobMatchAny(t *testing.T) {
	pats := []string{"org.junit*", "eu.wohlben.qits:*"}
	if !GlobMatchAny(pats, "eu.wohlben.qits:x") {
		t.Error("expected match on second pattern")
	}
	if !GlobMatchAny(pats, "org.junit.jupiter:junit-jupiter") {
		t.Error("expected match on first pattern")
	}
	if GlobMatchAny(pats, "com.fasterxml:jackson") {
		t.Error("unexpected match")
	}
	if GlobMatchAny(nil, "x") {
		t.Error("nil patterns never match")
	}
}

func TestFormatGitlinkSha(t *testing.T) {
	if got := FormatGitlinkSha("  ABCDEF1234  "); got != "sha:abcdef1234" {
		t.Errorf("got %q", got)
	}
	if got := FormatGitlinkSha(""); got != "sha:" {
		t.Errorf("got %q", got)
	}
}

func TestReadGitlinkSha(t *testing.T) {
	full := "0123456789abcdef0123456789abcdef01234567"
	long64 := full + "0123456789abcdef01234567"
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"sha:" + full, full, true},
		{"  sha: ABCDEF1  ", "abcdef1", true},
		{"sha:abcdef", "", false},          // 6 hex: too short
		{"sha:" + long64, long64, true},    // 64 hex: sha256
		{"sha:" + long64 + "0", "", false}, // 65 hex: too long
		{"sha:xyz1234", "", false},
		{"sha:", "", false},
		{"https://example/repo", "", false},
		{"", "", false},
		{FormatGitlinkSha("DEADBEEF"), "deadbeef", true},
	}
	for _, c := range cases {
		got, ok := ReadGitlinkSha(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("ReadGitlinkSha(%q) = (%q, %v), want (%q, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestSameGitlinkSha(t *testing.T) {
	full := "0123456789abcdef0123456789abcdef01234567"
	cases := []struct {
		a, b string
		want bool
	}{
		{full, full, true},
		{"0123456", full, true},
		{full, "0123456", true},
		{" 0123456 ", strUpper(full), true},
		{"0123457", full, false},
		{"", full, false},
		{full, "", false},
		{"", "", false},
		{"abc", "abd", false},
	}
	for _, c := range cases {
		if got := SameGitlinkSha(c.a, c.b); got != c.want {
			t.Errorf("SameGitlinkSha(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func strUpper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 32
		}
	}
	return string(b)
}

func TestParsePatterns(t *testing.T) {
	cases := []struct {
		raw  string
		want []string
	}{
		{"", nil},
		{"   ", nil},
		{`["a*","b?"]`, []string{"a*", "b?"}},
		{`[]`, []string{}},
		{`not json`, nil},
	}
	for _, c := range cases {
		got := ParsePatterns(c.raw)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("ParsePatterns(%q) = %#v, want %#v", c.raw, got, c.want)
		}
	}
}

func TestKey(t *testing.T) {
	if got := Key("MAVEN", "Org:Art"); got != "maven Org:Art" {
		t.Errorf("got %q", got)
	}
}

func TestResolutionChanges(t *testing.T) {
	r := Resolution{}
	if got := r.Changes(); got == nil || len(got) != 0 {
		t.Errorf("empty resolution: got %#v", got)
	}
	r.Planned = []Planned{
		{Change: Change{Name: "a", To: "2"}},
		{Change: Change{Name: "b", To: "3"}},
	}
	got := r.Changes()
	if len(got) != 2 || got[0].Name != "a" || got[1].To != "3" {
		t.Errorf("got %#v", got)
	}
}

func TestPactCoordinateAndAdoptionPredicates(t *testing.T) {
	if got := PactCoordinate("qits-landing-app", "qits-ci"); got != "eu.wohlben.qits:qits-landing-app-pacts-qits-ci" {
		t.Errorf("got %q", got)
	}
	if !IsPactAdoption(Pin{Location: "pact-adopt:x"}) {
		t.Error("pact-adopt location is an adoption")
	}
	if IsPactAdoption(Pin{Location: "property:x"}) {
		t.Error("property location is not an adoption")
	}
	if !IsPactAdoptionChange(Change{Location: strp("pact-adopt:x")}) {
		t.Error("change with pact-adopt location is an adoption")
	}
	if IsPactAdoptionChange(Change{}) || IsPactAdoptionChange(Change{Location: strp("dependencies")}) {
		t.Error("non adoption change")
	}
}

func mavenPin(name, ver, manifest, loc string) Pin {
	return Pin{Repository: "prov", ManifestPath: manifest, Ecosystem: "maven", Name: name, Version: ver, Kind: KindInternal, Location: loc}
}

func TestPactAdoptions(t *testing.T) {
	const prov = "qits-ci"
	sibling := mavenPin(PactCoordinate("a-consumer", prov), "2026.1.1", "contracts/pom.xml", "")
	sibling2 := mavenPin(PactCoordinate("b-consumer", prov), "2026.1.1", "api/pom.xml", "")
	rootSibling := mavenPin(PactCoordinate("c-consumer", prov), "2026.1.1", "pom.xml", "")
	unrelated := mavenPin("org.junit:junit", "5", "pom.xml", "")
	npmPin := Pin{Ecosystem: "npm", Name: PactCoordinate("z", prov), Version: "1"}

	t.Run("no provider or no consumers", func(t *testing.T) {
		if got := PactAdoptions("", []Pin{sibling}, []string{"x"}); got != nil {
			t.Errorf("got %#v", got)
		}
		if got := PactAdoptions(prov, []Pin{sibling}, nil); got != nil {
			t.Errorf("got %#v", got)
		}
	})

	t.Run("no sibling pact pins means nothing owed", func(t *testing.T) {
		if got := PactAdoptions(prov, []Pin{unrelated, npmPin}, []string{"x"}); got != nil {
			t.Errorf("got %#v", got)
		}
	})

	t.Run("owed consumers sorted, deduped, self and pinned skipped, lowest manifest", func(t *testing.T) {
		pins := []Pin{sibling, sibling2, unrelated, {Ecosystem: "maven", Name: ""}, {Ecosystem: "maven", Name: PactCoordinate("y", prov), Location: "pact-adopt:old"}}
		got := PactAdoptions(prov, pins, []string{" z-consumer ", "a-consumer", prov, "", "m-consumer", "z-consumer"})
		if len(got) != 2 {
			t.Fatalf("got %d adoptions: %#v", len(got), got)
		}
		want0 := Pin{
			Repository: prov, ManifestPath: "api/pom.xml", Ecosystem: "maven",
			Name: PactCoordinate("m-consumer", prov), Kind: KindInternal,
			Location: "pact-adopt:" + PactCoordinate("m-consumer", prov),
		}
		if !reflect.DeepEqual(got[0], want0) {
			t.Errorf("got[0] = %#v, want %#v", got[0], want0)
		}
		if got[1].Name != PactCoordinate("z-consumer", prov) {
			t.Errorf("got[1] = %#v", got[1])
		}
	})

	t.Run("root pom wins", func(t *testing.T) {
		got := PactAdoptions(prov, []Pin{sibling, rootSibling}, []string{"new"})
		if len(got) != 1 || got[0].ManifestPath != "pom.xml" {
			t.Errorf("got %#v", got)
		}
	})

	t.Run("siblings without manifest default to pom.xml", func(t *testing.T) {
		s := sibling
		s.ManifestPath = ""
		got := PactAdoptions(prov, []Pin{s}, []string{"new"})
		if len(got) != 1 || got[0].ManifestPath != "pom.xml" {
			t.Errorf("got %#v", got)
		}
	})

	t.Run("all pinned", func(t *testing.T) {
		if got := PactAdoptions(prov, []Pin{sibling}, []string{"a-consumer"}); len(got) != 0 {
			t.Errorf("got %#v", got)
		}
	})

	t.Run("WithPactAdoptions", func(t *testing.T) {
		pins := []Pin{sibling}
		same := WithPactAdoptions(prov, pins, []string{"a-consumer"})
		if len(same) != 1 || &same[0] != &pins[0] {
			t.Errorf("expected original slice back, got %#v", same)
		}
		all := WithPactAdoptions(prov, pins, []string{"new"})
		if len(all) != 2 || all[0].Name != sibling.Name || !IsPactAdoption(all[1]) {
			t.Errorf("got %#v", all)
		}
	})
}

func latestOf(rows ...Latest) map[string]Latest {
	m := make(map[string]Latest)
	for _, r := range rows {
		m[Key(r.Ecosystem, r.Name)] = r
	}
	return m
}

func TestNewerVersion(t *testing.T) {
	full := "0123456789abcdef0123456789abcdef01234567"
	other := "fedcba9876543210fedcba9876543210fedcba98"
	cases := []struct {
		name   string
		pin    Pin
		row    *Latest
		want   string
		wantOK bool
	}{
		{"maven newer", mavenPin("g:a", "1.0.0", "pom.xml", ""), &Latest{Ecosystem: "maven", Name: "g:a", Latest: "1.1.0"}, "1.1.0", true},
		{"maven same", mavenPin("g:a", "1.1.0", "pom.xml", ""), &Latest{Ecosystem: "maven", Name: "g:a", Latest: "1.1.0"}, "", false},
		{"maven older", mavenPin("g:a", "2.0.0", "pom.xml", ""), &Latest{Ecosystem: "maven", Name: "g:a", Latest: "1.1.0"}, "", false},
		{"maven prerelease latest on release pin", mavenPin("g:a", "1.0.0", "pom.xml", ""), &Latest{Ecosystem: "maven", Name: "g:a", Latest: "2.0.0-RC1"}, "", false},
		{"maven prerelease pin may move to prerelease", mavenPin("g:a", "1.0.0-M1", "pom.xml", ""), &Latest{Ecosystem: "maven", Name: "g:a", Latest: "1.0.0-RC1"}, "1.0.0-RC1", true},
		{"no latest row", mavenPin("g:a", "1.0.0", "pom.xml", ""), nil, "", false},
		{"blank latest", mavenPin("g:a", "1.0.0", "pom.xml", ""), &Latest{Ecosystem: "maven", Name: "g:a", Latest: "  "}, "", false},
		{"reactor not actionable", Pin{Ecosystem: "maven", Name: "g:a", Version: "1", Kind: KindReactor}, &Latest{Ecosystem: "maven", Name: "g:a", Latest: "2"}, "", false},
		{"unknown ecosystem", Pin{Ecosystem: "pypi", Name: "x", Version: "1", Kind: KindExternal}, &Latest{Ecosystem: "pypi", Name: "x", Latest: "2"}, "", false},
		{"npm newer", Pin{Ecosystem: "npm", Name: "react", Version: "18.2.0", Kind: KindExternal}, &Latest{Ecosystem: "npm", Name: "react", Latest: "18.3.1"}, "18.3.1", true},
		{"gitlink moved", Pin{Ecosystem: "gitlink", Name: "sub", Version: full[:7], Kind: KindInternal}, &Latest{Ecosystem: "gitlink", Name: "sub", Latest: "2026.1201.1", SourceURL: FormatGitlinkSha(other)}, "2026.1201.1", true},
		{"gitlink same sha abbreviated", Pin{Ecosystem: "gitlink", Name: "sub", Version: full[:7], Kind: KindInternal}, &Latest{Ecosystem: "gitlink", Name: "sub", Latest: "2026.1201.1", SourceURL: FormatGitlinkSha(full)}, "", false},
		{"gitlink unreadable source", Pin{Ecosystem: "gitlink", Name: "sub", Version: full, Kind: KindInternal}, &Latest{Ecosystem: "gitlink", Name: "sub", Latest: "2026.1201.1", SourceURL: "https://x"}, "", false},
		{"gitlink blank pin version", Pin{Ecosystem: "gitlink", Name: "sub", Version: " ", Kind: KindInternal}, &Latest{Ecosystem: "gitlink", Name: "sub", Latest: "2026.1201.1", SourceURL: FormatGitlinkSha(full)}, "", false},
		{"adoption takes release latest", mavenPin("eu.wohlben.qits:a-pacts-b", "", "pom.xml", "pact-adopt:x"), &Latest{Ecosystem: "maven", Name: "eu.wohlben.qits:a-pacts-b", Latest: " 2026.1201.1 "}, "2026.1201.1", true},
		{"adoption refuses prerelease", mavenPin("eu.wohlben.qits:a-pacts-b", "", "pom.xml", "pact-adopt:x"), &Latest{Ecosystem: "maven", Name: "eu.wohlben.qits:a-pacts-b", Latest: "1.0-SNAPSHOT"}, "", false},
		{"adoption refuses empty", mavenPin("eu.wohlben.qits:a-pacts-b", "", "pom.xml", "pact-adopt:x"), &Latest{Ecosystem: "maven", Name: "eu.wohlben.qits:a-pacts-b", Latest: ""}, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			latest := map[string]Latest{}
			if c.row != nil {
				latest = latestOf(*c.row)
			}
			got, ok := NewerVersion(c.pin, latest)
			if got != c.want || ok != c.wantOK {
				t.Errorf("NewerVersion = (%q, %v), want (%q, %v)", got, ok, c.want, c.wantOK)
			}
		})
	}
	if _, ok := NewerVersionFromRow(Pin{Kind: KindUnresolved}, Latest{Latest: "1"}); ok {
		t.Error("NewerVersionFromRow must refuse non-actionable kinds")
	}
	// The latest refresh's floating-tag note is a row with an error and no
	// latest: it makes no pin behind, floating or readable (qits-4345).
	floating := Latest{Ecosystem: "docker", Name: "debian", Error: "floating tag"}
	for _, pin := range []Pin{
		{Ecosystem: "docker", Name: "debian", Version: "bookworm-slim", Kind: KindUnresolved},
		{Ecosystem: "docker", Name: "debian", Version: "12.1-slim", Kind: KindExternal},
	} {
		if v, ok := NewerVersionFromRow(pin, floating); ok {
			t.Errorf("NewerVersionFromRow(%s) = %q behind a floating note", pin.Version, v)
		}
	}
}

func TestGroupOf(t *testing.T) {
	groups := []Group{
		{Name: "platform", Patterns: []string{"eu.wohlben.qits:*"}},
		{Name: "reactor-kind", Kind: KindReactor},
		{Name: "lowercase-kind", Kind: "external"}, // only the canonical upper-case kinds claim
		{Name: "externals", Kind: KindExternal},
		{Name: "internals", Kind: KindInternal},
	}
	cases := []struct {
		pin  Pin
		want string
		ok   bool
	}{
		{Pin{Name: "eu.wohlben.qits:x", Kind: KindExternal}, "platform", true},
		{Pin{Name: "org.junit:junit", Kind: KindExternal}, "externals", true},
		{Pin{Name: "org.junit:junit", Kind: KindInternal}, "internals", true},
		{Pin{Name: "org.junit:junit", Kind: KindReactor}, "", false},
	}
	for _, c := range cases {
		got, ok := GroupOf(c.pin, groups)
		if got != c.want || ok != c.ok {
			t.Errorf("GroupOf(%+v) = (%q, %v), want (%q, %v)", c.pin, got, ok, c.want, c.ok)
		}
	}
}

type fakePublished struct {
	answers map[string]PublishedLookup
	calls   []string
}

func (f *fakePublished) Lookup(eco, kind, name string) PublishedLookup {
	f.calls = append(f.calls, eco+"|"+kind+"|"+name)
	return f.answers[name]
}

func TestResolvePlainPins(t *testing.T) {
	pins := []Pin{
		mavenPin("g:a", "1.0.0", "pom.xml", "dependencies"),
		mavenPin("g:held", "1.0.0", "pom.xml", ""),
		mavenPin("g:current", "3.0.0", "pom.xml", ""),
	}
	latest := latestOf(
		Latest{Ecosystem: "maven", Name: "g:a", Latest: "1.2.0"},
		Latest{Ecosystem: "maven", Name: "g:held", Latest: "1.2.0"},
		Latest{Ecosystem: "maven", Name: "g:current", Latest: "3.0.0"},
	)
	res := Resolve(pins, latest, func(n string) bool { return n == "g:held" }, nil)
	if !reflect.DeepEqual(res.Held, []string{"g:held"}) {
		t.Errorf("Held = %#v", res.Held)
	}
	if len(res.Blocked) != 0 {
		t.Errorf("Blocked = %#v", res.Blocked)
	}
	if len(res.Planned) != 1 {
		t.Fatalf("Planned = %#v", res.Planned)
	}
	c := res.Planned[0].Change
	want := Change{Ecosystem: "maven", ManifestPath: "pom.xml", Name: "g:a", From: strp("1.0.0"), To: "1.2.0", Location: strp("dependencies")}
	if !reflect.DeepEqual(c, want) {
		t.Errorf("Change = %+v, want %+v", c, want)
	}

	// nil holds means nothing held; without a location the change has a nil location.
	res = Resolve([]Pin{mavenPin("g:held", "1.0.0", "pom.xml", "")}, latest, nil, nil)
	if len(res.Planned) != 1 || res.Planned[0].Change.Location != nil {
		t.Errorf("Planned = %#v", res.Planned)
	}
}

func TestResolvePactAdoption(t *testing.T) {
	name := PactCoordinate("cons", "prov")
	pin := mavenPin(name, "", "pom.xml", LocationPrefixPactAdopt+name)
	latest := latestOf(Latest{Ecosystem: "maven", Name: name, Latest: "2026.1201.1"})

	t.Run("without published lookup it is planned", func(t *testing.T) {
		res := Resolve([]Pin{pin}, latest, nil, nil)
		if len(res.Planned) != 1 || res.Planned[0].Change.From != nil || res.Planned[0].Change.To != "2026.1201.1" {
			t.Fatalf("got %#v", res)
		}
		if !IsPactAdoptionChange(res.Planned[0].Change) {
			t.Error("change should be a pact adoption")
		}
	})
	t.Run("present in registry", func(t *testing.T) {
		pub := &fakePublished{answers: map[string]PublishedLookup{name: {OK: true, Versions: []string{"2026.1101.1", " 2026.1201.1 "}}}}
		res := Resolve([]Pin{pin}, latest, nil, pub)
		if len(res.Planned) != 1 || len(res.Blocked) != 0 {
			t.Fatalf("got %#v", res)
		}
		if !reflect.DeepEqual(pub.calls, []string{"maven|INTERNAL|" + name}) {
			t.Errorf("calls = %#v", pub.calls)
		}
	})
	t.Run("absent from registry", func(t *testing.T) {
		pub := &fakePublished{answers: map[string]PublishedLookup{name: {OK: true, Versions: []string{"2026.1101.1"}}}}
		res := Resolve([]Pin{pin}, latest, nil, pub)
		want := []string{"pact adoption " + name + ": 2026.1201.1 is not present in the Maven registry"}
		if len(res.Planned) != 0 || !reflect.DeepEqual(res.Blocked, want) {
			t.Fatalf("got %#v", res)
		}
	})
	t.Run("registry unreadable with message", func(t *testing.T) {
		pub := &fakePublished{answers: map[string]PublishedLookup{name: {Error: "502"}}}
		res := Resolve([]Pin{pin}, latest, nil, pub)
		want := []string{"pact adoption " + name + ": the published versions could not be read: 502"}
		if !reflect.DeepEqual(res.Blocked, want) {
			t.Fatalf("got %#v", res.Blocked)
		}
	})
	t.Run("registry unreadable without message", func(t *testing.T) {
		pub := &fakePublished{answers: map[string]PublishedLookup{}}
		res := Resolve([]Pin{pin}, latest, nil, pub)
		want := []string{"pact adoption " + name + ": the published versions could not be read: no answer"}
		if !reflect.DeepEqual(res.Blocked, want) {
			t.Fatalf("got %#v", res.Blocked)
		}
	})
}

func TestResolveSharedProperty(t *testing.T) {
	const loc = "property:qits.eventstream.version"
	a := mavenPin("eu.wohlben.qits:eventstream-api", "2026.811.1", "pom.xml", loc)
	b := mavenPin("eu.wohlben.qits:eventstream-client", "2026.811.1", "pom.xml", loc)
	bDup := b
	bDup.ManifestPath = "pom.xml"
	other := mavenPin("g:plain", "1.0.0", "pom.xml", "")
	solo := mavenPin("g:solo", "1.0.0", "svc/pom.xml", "property:solo.version")
	pins := []Pin{b, a, bDup, other, solo}
	latest := latestOf(
		Latest{Ecosystem: "maven", Name: a.Name, Latest: "2026.821.3"},
		Latest{Ecosystem: "maven", Name: b.Name, Latest: "2026.811.1"},
		Latest{Ecosystem: "maven", Name: other.Name, Latest: "1.1.0"},
		Latest{Ecosystem: "maven", Name: solo.Name, Latest: "1.5.0"},
	)

	t.Run("highest common published version", func(t *testing.T) {
		pub := &fakePublished{answers: map[string]PublishedLookup{
			a.Name: {OK: true, Versions: []string{"2026.811.1", "2026.815.1", "2026.821.3", "2026.830.1-SNAPSHOT"}},
			b.Name: {OK: true, Versions: []string{"2026.811.1", "2026.815.1", "2026.830.1-SNAPSHOT", " 2026.801.1"}},
		}}
		res := Resolve(pins, latest, nil, pub)
		if len(res.Blocked) != 0 || len(res.Held) != 0 {
			t.Fatalf("got %#v", res)
		}
		var names []string
		for _, p := range res.Planned {
			names = append(names, p.Change.Name)
		}
		sort.Strings(names)
		if !reflect.DeepEqual(names, []string{a.Name, "g:plain", "g:solo"}) {
			t.Fatalf("planned names = %v", names)
		}
		for _, p := range res.Planned {
			if p.Change.Name == a.Name {
				want := Change{Ecosystem: "maven", ManifestPath: "pom.xml", Name: a.Name, From: strp("2026.811.1"), To: "2026.815.1", Location: strp(loc)}
				if !reflect.DeepEqual(p.Change, want) {
					t.Errorf("shared change = %+v, want %+v", p.Change, want)
				}
			}
		}
	})

	t.Run("any reader held holds all", func(t *testing.T) {
		pub := &fakePublished{answers: map[string]PublishedLookup{}}
		res := Resolve([]Pin{a, b}, latest, func(n string) bool { return n == b.Name }, pub)
		if !reflect.DeepEqual(res.Held, []string{a.Name, b.Name}) || len(res.Planned) != 0 {
			t.Fatalf("got %#v", res)
		}
		if len(pub.calls) != 0 {
			t.Errorf("no lookups expected when held, got %v", pub.calls)
		}
	})

	t.Run("nobody behind means nothing", func(t *testing.T) {
		pub := &fakePublished{}
		cur := latestOf(Latest{Ecosystem: "maven", Name: a.Name, Latest: "2026.811.1"})
		res := Resolve([]Pin{a, b}, cur, nil, pub)
		if len(res.Planned)+len(res.Held)+len(res.Blocked) != 0 {
			t.Fatalf("got %#v", res)
		}
	})

	t.Run("lookup failure blocks", func(t *testing.T) {
		pub := &fakePublished{answers: map[string]PublishedLookup{
			a.Name: {OK: true, Versions: []string{"2026.821.3"}},
		}}
		res := Resolve([]Pin{a, b}, latest, nil, pub)
		want := []string{"property qits.eventstream.version: the published versions of " + b.Name + " could not be read: no answer"}
		if !reflect.DeepEqual(res.Blocked, want) {
			t.Fatalf("Blocked = %#v", res.Blocked)
		}
		pub = &fakePublished{answers: map[string]PublishedLookup{a.Name: {Error: "timeout"}}}
		res = Resolve([]Pin{a, b}, latest, nil, pub)
		want = []string{"property qits.eventstream.version: the published versions of " + a.Name + " could not be read: timeout"}
		if !reflect.DeepEqual(res.Blocked, want) {
			t.Fatalf("Blocked = %#v", res.Blocked)
		}
	})

	t.Run("no common newer version blocks", func(t *testing.T) {
		pub := &fakePublished{answers: map[string]PublishedLookup{
			a.Name: {OK: true, Versions: []string{"2026.811.1", "2026.821.3"}},
			b.Name: {OK: true, Versions: []string{"2026.811.1", "2026.830.1-SNAPSHOT"}},
		}}
		res := Resolve([]Pin{a, b}, latest, nil, pub)
		want := []string{"property qits.eventstream.version: no version newer than 2026.811.1 is published for every artifact reading it (" + a.Name + ", " + b.Name + ")"}
		if !reflect.DeepEqual(res.Blocked, want) || len(res.Planned) != 0 {
			t.Fatalf("got %#v", res)
		}
	})

	t.Run("without lookup shared pins resolve individually", func(t *testing.T) {
		res := Resolve([]Pin{a, b}, latest, nil, nil)
		if len(res.Planned) != 1 || res.Planned[0].Change.To != "2026.821.3" {
			t.Fatalf("got %#v", res)
		}
	})
}

func TestOfAndCountByGroup(t *testing.T) {
	pins := []Pin{
		mavenPin("eu.wohlben.qits:x", "2026.1.1", "pom.xml", ""),
		{Ecosystem: "npm", Name: "react", Version: "18.2.0", Kind: KindExternal, ManifestPath: "package.json"},
		mavenPin("org.unclaimed:y", "1.0", "pom.xml", ""),
		mavenPin("eu.wohlben.qits:current", "2026.1.1", "pom.xml", ""),
	}
	pins[2].Kind = KindInternal
	latest := latestOf(
		Latest{Ecosystem: "maven", Name: "eu.wohlben.qits:x", Latest: "2026.2.1"},
		Latest{Ecosystem: "npm", Name: "react", Latest: "18.3.1"},
		Latest{Ecosystem: "maven", Name: "org.unclaimed:y", Latest: "2.0"},
		Latest{Ecosystem: "maven", Name: "eu.wohlben.qits:current", Latest: "2026.1.1"},
	)
	groups := []Group{
		{Name: "platform", Patterns: ParsePatterns(`["eu.wohlben.qits:*"]`)},
		{Name: "frontend", Patterns: []string{"react*"}},
		{Name: "empty", Patterns: []string{"nothing-matches"}},
	}
	got := Of(pins, latest, groups, nil, nil)
	want := []Pending{
		{Group: "platform", Change: Change{Ecosystem: "maven", ManifestPath: "pom.xml", Name: "eu.wohlben.qits:x", From: strp("2026.1.1"), To: "2026.2.1"}},
		{Group: "frontend", Change: Change{Ecosystem: "npm", ManifestPath: "package.json", Name: "react", From: strp("18.2.0"), To: "18.3.1"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Of = %+v, want %+v", got, want)
	}
	counts := CountByGroup(pins, latest, groups, nil, nil)
	if !reflect.DeepEqual(counts, map[string]int{"platform": 1, "frontend": 1, "empty": 0}) {
		t.Errorf("CountByGroup = %v", counts)
	}
}

func TestHoldsFrom(t *testing.T) {
	for _, tc := range []struct {
		name  string
		globs []string
		dep   string
		want  bool
	}{
		{"nil holds nothing", nil, "eu.wohlben.qits:x", false},
		{"empty holds nothing", []string{}, "eu.wohlben.qits:x", false},
		{"exact name", []string{"org.springframework:spring-core"}, "org.springframework:spring-core", true},
		{"star glob", []string{"org.springframework:*"}, "org.springframework:spring-web", true},
		{"star glob misses", []string{"org.springframework:*"}, "org.apache:commons", false},
		{"question mark", []string{"react-dom?"}, "react-doms", true},
		{"scope glob crosses the slash", []string{"@qits/*"}, "@qits/ui/kit", true},
		{"any of several", []string{"a:*", "b:c"}, "b:c", true},
		{"case-sensitive", []string{"React"}, "react", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := HoldsFrom(tc.globs)(tc.dep); got != tc.want {
				t.Errorf("HoldsFrom(%v)(%q) = %v, want %v", tc.globs, tc.dep, got, tc.want)
			}
		})
	}
	t.Run("the stored JSON", func(t *testing.T) {
		h := HoldsFromJSON(`["org.springframework:*"]`)
		if !h("org.springframework:spring-core") || h("g:a") {
			t.Error("the stored holds were not read")
		}
		for _, raw := range []string{"", "[]", "not json"} {
			if HoldsFromJSON(raw)("g:a") {
				t.Errorf("%q holds g:a", raw)
			}
		}
	})
}

func TestOfWithHolds(t *testing.T) {
	groups := []Group{{Name: "dependencies", Kind: KindInternal}}
	held := mavenPin("org.springframework:spring-core", "6.0.0", "pom.xml", "")
	free := mavenPin("eu.wohlben.qits:x", "2026.1.1", "pom.xml", "")
	held.Kind, free.Kind = KindInternal, KindInternal
	latest := latestOf(
		Latest{Ecosystem: "maven", Name: held.Name, Latest: "6.1.0"},
		Latest{Ecosystem: "maven", Name: free.Name, Latest: "2026.2.1"},
	)
	holds := HoldsFrom([]string{"org.springframework:*"})

	got := Of([]Pin{held, free}, latest, groups, holds, nil)
	if len(got) != 1 || got[0].Change.Name != free.Name {
		t.Fatalf("Of = %+v, want only %s", got, free.Name)
	}
	if c := CountByGroup([]Pin{held, free}, latest, groups, holds, nil); c["dependencies"] != 1 {
		t.Errorf("CountByGroup = %v", c)
	}
	if got := Of([]Pin{held}, latest, groups, holds, nil); len(got) != 0 {
		t.Errorf("everything held, Of = %+v", got)
	}
}

func TestOfHoldingOneReaderHoldsTheSharedProperty(t *testing.T) {
	const loc = "property:qits.eventstream.version"
	a := mavenPin("eu.wohlben.qits:eventstream-api", "2026.811.1", "pom.xml", loc)
	b := mavenPin("eu.wohlben.qits:eventstream-client", "2026.811.1", "pom.xml", loc)
	latest := latestOf(
		Latest{Ecosystem: "maven", Name: a.Name, Latest: "2026.821.3"},
		Latest{Ecosystem: "maven", Name: b.Name, Latest: "2026.821.3"},
	)
	groups := []Group{{Name: "platform", Patterns: []string{"eu.wohlben.qits:*"}}}
	pub := &fakePublished{answers: map[string]PublishedLookup{
		a.Name: {OK: true, Versions: []string{"2026.821.3"}},
		b.Name: {OK: true, Versions: []string{"2026.821.3"}},
	}}
	if got := Of([]Pin{a, b}, latest, groups, nil, pub); len(got) != 1 || got[0].Change.To != "2026.821.3" {
		t.Fatalf("unheld, Of = %+v, want one move of the property", got)
	}
	got := Of([]Pin{a, b}, latest, groups, HoldsFrom([]string{b.Name}), pub)
	if len(got) != 0 {
		t.Fatalf("Of = %+v, want the whole property held", got)
	}
}
