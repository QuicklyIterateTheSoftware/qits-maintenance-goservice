package sbom_test

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
)

const realisticBOM = `{
  "bomFormat": "CycloneDX",
  "specVersion": "1.5",
  "metadata": {"component": {"bom-ref": " root ", "type": "application", "name": "svc"}},
  "components": [
    {"bom-ref": "a", "type": "library", "name": "commons-lang3", "version": "ignored-for-purl-with-version",
     "purl": "pkg:maven/org.apache.commons/commons-lang3@3.14.0"},
    {"bom-ref": "b", "type": "library", "name": "b-lib", "version": "2.0.0",
     "purl": "pkg:maven/g/b-lib"},
    {"bom-ref": "c", "type": "library", "name": "unknown-purl", "version": "9",
     "purl": "pkg:pypi/requests@1"},
    {"type": "library", "name": "no-ref", "version": " 1.0 "},
    {"bom-ref": "d", "name": "   "},
    {"bom-ref": "e"},
    "not-an-object",
    {"bom-ref": "a", "name": "duplicate-ref", "version": "1"}
  ],
  "dependencies": [
    {"ref": "root", "dependsOn": ["a", "b", "ghost", 7, ""]},
    {"ref": "a", "dependsOn": ["b", "b", "c"]},
    {"ref": "unknown-parent", "dependsOn": ["a"]},
    {"dependsOn": ["a"]},
    "not-an-object",
    {"ref": "c"}
  ]
}`

func str(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

func TestParseCycloneDXRealistic(t *testing.T) {
	p := sbom.ParseCycloneDX([]byte(realisticBOM))
	if str(p.RootRef) != "root" {
		t.Fatalf("root = %s", str(p.RootRef))
	}
	if len(p.Components) != 5 {
		t.Fatalf("components = %+v", p.Components)
	}
	type row struct {
		eco, name, ver, ref string
		direct              bool
	}
	want := []row{
		{"maven", "org.apache.commons:commons-lang3", "3.14.0", "a", true},
		{"maven", "g:b-lib", "2.0.0", "b", true}, // purl carries no version: the component's own is used
		{"<nil>", "unknown-purl", "9", "c", false},
		{"<nil>", "no-ref", "1.0", "<nil>", false},
		{"<nil>", "duplicate-ref", "1", "a", true},
	}
	for i, w := range want {
		c := p.Components[i]
		got := row{str(c.Ecosystem), c.Name, str(c.Version), str(c.BomRef), c.Direct}
		if got != w {
			t.Errorf("component %d = %+v, want %+v", i, got, w)
		}
	}
	// "a" and "b" are listed under the root, so they are direct; the duplicate
	// "a" is flagged direct too, because direct-ness is by bom-ref.
	if !p.Components[0].Direct || !p.Components[1].Direct || p.Components[2].Direct || !p.Components[4].Direct {
		t.Errorf("direct flags: %+v", p.Components)
	}
	wantEdges := []sbom.Edge{{Parent: -1, Child: 0}, {Parent: -1, Child: 1}, {Parent: 0, Child: 1}, {Parent: 0, Child: 2}}
	if len(p.Edges) != len(wantEdges) {
		t.Fatalf("edges = %+v", p.Edges)
	}
	for i, e := range wantEdges {
		if p.Edges[i] != e {
			t.Errorf("edge %d = %+v, want %+v", i, p.Edges[i], e)
		}
	}
	joined := strings.Join(p.Problems, "\n")
	for _, frag := range []string{
		"a components[] entry is not an object and was skipped",
		"carries neither a readable purl nor a name",
		"2 dependencies[] entries name a ref no component declares",
		"1 dependsOn refs name no component and were skipped",
	} {
		if !strings.Contains(joined, frag) {
			t.Errorf("problems lack %q: %v", frag, p.Problems)
		}
	}
	if strings.Contains(joined, "metadata.component") {
		t.Errorf("unexpected root problem: %v", p.Problems)
	}
}

func TestParseCycloneDXStructuralProblems(t *testing.T) {
	for _, tc := range []struct {
		name       string
		in         string
		wantRoot   bool
		components int
		problems   []string
	}{
		{"not json", "nope", false, 0, []string{"is not a json object"}},
		{"json null", "null", false, 0, []string{"is not a json object"}},
		{"json array", "[]", false, 0, []string{"is not a json object"}},
		{"empty object", "{}", false, 0, []string{"names no metadata.component bom-ref", "lists no components array"}},
		{"metadata without component", `{"metadata":{}, "components":[]}`, false, 0, []string{"names no metadata.component bom-ref"}},
		{"component without ref", `{"metadata":{"component":{"name":"x"}}, "components":[]}`, false, 0, []string{"names no metadata.component bom-ref"}},
		{"root but no components", `{"metadata":{"component":{"bom-ref":"r"}}}`, true, 0, []string{"lists no components array"}},
		{"components wrong type", `{"metadata":{"component":{"bom-ref":"r"}}, "components":{}}`, true, 0, []string{"lists no components array"}},
		{"no dependencies is fine", `{"metadata":{"component":{"bom-ref":"r"}}, "components":[{"name":"x"}]}`, true, 1, nil},
		{"dependencies wrong type", `{"metadata":{"component":{"bom-ref":"r"}}, "components":[{"name":"x"}], "dependencies":{}}`, true, 1, nil},
		{"dependsOn wrong type", `{"metadata":{"component":{"bom-ref":"r"}}, "components":[{"bom-ref":"x","name":"x"}], "dependencies":[{"ref":"r","dependsOn":"x"}]}`, true, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := sbom.ParseCycloneDX([]byte(tc.in))
			if (p.RootRef != nil) != tc.wantRoot {
				t.Errorf("root = %v", p.RootRef)
			}
			if len(p.Components) != tc.components {
				t.Errorf("components = %+v", p.Components)
			}
			if len(p.Edges) != 0 {
				t.Errorf("edges = %+v", p.Edges)
			}
			joined := strings.Join(p.Problems, "\n")
			if len(tc.problems) == 0 && joined != "" {
				t.Errorf("problems = %v", p.Problems)
			}
			for _, frag := range tc.problems {
				if !strings.Contains(joined, frag) {
					t.Errorf("problems lack %q: %v", frag, p.Problems)
				}
			}
		})
	}
}

func TestParseCycloneDXNoRootMarksNothingDirect(t *testing.T) {
	p := sbom.ParseCycloneDX([]byte(`{"components":[{"bom-ref":"a","name":"a"},{"bom-ref":"b","name":"b"}],
		"dependencies":[{"ref":"a","dependsOn":["b"]}]}`))
	for _, c := range p.Components {
		if c.Direct {
			t.Errorf("%s marked direct without a root", c.Name)
		}
	}
	if len(p.Edges) != 1 || p.Edges[0] != (sbom.Edge{Parent: 0, Child: 1}) {
		t.Errorf("edges = %+v", p.Edges)
	}
}
