package manifest

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
)

func mavenCatalogPin(name, ver, kind, location string) ParsedPin {
	return ParsedPin{ManifestPath: "app/gradle/libs.versions.toml", Ecosystem: "maven", Name: name, Version: ver, Kind: kind, Location: location}
}

func TestIsGradleCatalog(t *testing.T) {
	for p, want := range map[string]bool{
		"gradle/libs.versions.toml":       true,
		"app/gradle/libs.versions.toml":   true,
		"libs.versions.toml":              false,
		"mygradle/libs.versions.toml":     false,
		"gradle/other.versions.toml":      false,
		"gradle/libs.versions.toml.orig":  false,
		"app/gradle/x/libs.versions.toml": false,
	} {
		if got := IsGradleCatalog(p); got != want {
			t.Errorf("IsGradleCatalog(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestParseGradleCatalogSpellings(t *testing.T) {
	const catalog = `
[versions]
lib = "1.2.3"
richref = { strictly = "[1.0, 2.0)", prefer = "1.5" }
short = "1.0!!"

[libraries]
a-string = "eu.wohlben.qits:a:1.0.0"
b-module = { module = "eu.wohlben.qits:b", version = "2.0.0" }
c-group = { group = "org.x", name = "c", version.ref = "lib" }
d-ref-table = { module = "org.x:d", version = { ref = "lib" } }
e-bom = { module = "org.x:e" }
f-bom-string = "org.x:f"
g-undefined = { module = "eu.wohlben.qits:g", version.ref = "nowhere" }
h-rich-ref = { module = "eu.wohlben.qits:h", version.ref = "richref" }
i-strictly = { module = "org.x:i", version = { strictly = "3.0", require = "2.0" } }
j-require = { module = "org.x:j", version = { require = "3.1" } }
k-prefer = { module = "org.x:k", version = { prefer = "3.2" } }
l-reject = { module = "org.x:l", version = { reject = ["3.3"] } }
m-reject-all = { module = "org.x:m", version = { rejectAll = true } }
n-short-ref = { module = "org.x:n", version.ref = "short" }
o-short = "org.x:o:1.0!!"

# malformed entries
x-number = 7
x-no-name = { group = "org.x", version = "1" }
x-module = { module = "org.x", version = "1" }
x-parts = "a:b:c:d"
x-version = { module = "org.x:v", version = 4 }
x-empty-version = { module = "org.x:w", version = {} }

[bundles]
all = ["a-string", "b-module"]

[plugins]
p = { id = "org.x.plugin", version.ref = "lib" }
q = "org.x.other:1.0"
`
	in, ex, un := pending.KindInternal, pending.KindExternal, pending.KindUnresolved
	want := []ParsedPin{
		mavenCatalogPin("eu.wohlben.qits:a", "1.0.0", in, "dependency:eu.wohlben.qits:a"),
		mavenCatalogPin("eu.wohlben.qits:b", "2.0.0", in, "dependency:eu.wohlben.qits:b"),
		mavenCatalogPin("org.x:c", "1.2.3", ex, "property:lib"),
		mavenCatalogPin("org.x:d", "1.2.3", ex, "property:lib"),
		mavenCatalogPin("eu.wohlben.qits:g", "${nowhere}", un, "property:nowhere"),
		mavenCatalogPin("eu.wohlben.qits:h", "${richref}", un, "property:richref"),
		mavenCatalogPin("org.x:i", "3.0", un, "dependency:org.x:i"),
		mavenCatalogPin("org.x:j", "3.1", un, "dependency:org.x:j"),
		mavenCatalogPin("org.x:k", "3.2", un, "dependency:org.x:k"),
		mavenCatalogPin("org.x:l", "rich version", un, "dependency:org.x:l"),
		mavenCatalogPin("org.x:m", "rich version", un, "dependency:org.x:m"),
		mavenCatalogPin("org.x:n", "${short}", un, "property:short"),
		mavenCatalogPin("org.x:o", "1.0!!", un, "dependency:org.x:o"),
	}
	got := ParseGradleCatalog("app/gradle/libs.versions.toml", catalog, allRules)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("pins =\n%+v\nwant\n%+v", got, want)
	}
}

func TestParseGradleCatalogOfTheLandingApp(t *testing.T) {
	content, err := os.ReadFile("testdata/qits-landing-kotlinapp.libs.versions.toml")
	if err != nil {
		t.Fatal(err)
	}
	pins := ParseGradleCatalog("app/gradle/libs.versions.toml", string(content), allRules)
	byName := map[string]ParsedPin{}
	for _, p := range pins {
		byName[p.Name] = p
	}
	const tunnel = "eu.wohlben.qits:qits-network-access-tunnel"
	if want := mavenCatalogPin(tunnel, "2026.1222.31043", pending.KindInternal, "property:qitsTunnel"); byName[tunnel] != want {
		t.Errorf("tunnel = %+v, want %+v", byName[tunnel], want)
	}
	for _, versionless := range []string{"androidx.compose.ui:ui", "org.junit.jupiter:junit-jupiter"} {
		if p, ok := byName[versionless]; ok {
			t.Errorf("a library without a version is pinned: %+v", p)
		}
	}
	// 27 libraries, 9 of them managed by a BOM; no plugin.
	if len(pins) != 18 {
		t.Errorf("%d pins: %+v", len(pins), pins)
	}
}

func TestParseGradleCatalogMalformed(t *testing.T) {
	if pins := ParseGradleCatalog("gradle/libs.versions.toml", "[libraries\n", allRules); pins != nil {
		t.Errorf("got %+v", pins)
	}
}

// The parser's memory grows with the square of the nesting, so a catalog
// nested deeper than any real one is not parsed.
func TestParseGradleCatalogBoundsWhatItParses(t *testing.T) {
	const good = "[libraries]\nx = \"eu.wohlben.qits:x:1.0\" # a.b.c.d.e.f.g.h.i.j.k\n"
	if pins := ParseGradleCatalog("gradle/libs.versions.toml", good, allRules); len(pins) != 1 {
		t.Fatalf("pins = %+v", pins)
	}
	for name, more := range map[string]string{
		"a long dotted key":   strings.Repeat("a.", 1<<17) + "a = 1\n",
		"deep tables":         "a = " + strings.Repeat("{\"a\"=", 1<<17),
		"a multi-line string": "y = \"\"\"eu.wohlben.qits:y:1.0\"\"\"\n",
		"an oversized file":   strings.Repeat(" ", maxCatalogBytes),
	} {
		if parsableCatalog(good + more) {
			t.Errorf("%s: parsed", name)
		}
		if pins := ParseGradleCatalog("gradle/libs.versions.toml", good+more, allRules); pins != nil {
			t.Errorf("%s: pins = %+v", name, pins)
		}
	}
}
