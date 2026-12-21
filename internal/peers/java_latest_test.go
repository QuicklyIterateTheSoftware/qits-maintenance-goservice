package peers

// Scenario parity with the retired Java LatestResolverTest's Go module path cases
// (qits-4321): escaping, validation, printable refusals and the base-path guard.

import (
	"strings"
	"testing"
)

// anUpperCaseModulePathIsEscaped
func TestJavaLatestResolver_AnUpperCaseModulePathIsEscaped(t *testing.T) {
	if got := EscapeModulePath("github.com/BurntSushi/toml"); got != "github.com/!burnt!sushi/toml" {
		t.Fatalf("EscapeModulePath = %q", got)
	}
	p := newPeer(t, map[string]reply{
		"GET /golang/github.com/!burnt!sushi/toml/@v/list": {body: "v1.2.0\nv1.3.2\n"},
	})
	got, src, err := p.client().LookupLatest(ctx, "go", "EXTERNAL", "github.com/BurntSushi/toml", "")
	if err != nil || got != "v1.3.2" || src != p.srv.URL+"/golang/github.com/!burnt!sushi/toml/@v/list" {
		t.Fatalf("LookupLatest = %q %q %v", got, src, err)
	}
	if uri := p.last(t).uri; uri != "/golang/github.com/!burnt!sushi/toml/@v/list" {
		t.Errorf("asked %s", uri)
	}
}

// anInvalidGoModulePathIsNeverAsked
func TestJavaLatestResolver_AnInvalidGoModulePathIsNeverAsked(t *testing.T) {
	p := newPeer(t, map[string]reply{})
	c := p.client()
	for _, name := range []string{
		"qits.example.org/../../x",
		"qits.example.org/./x",
		"qits.example.org/x?y",
		"qits.example.org/x#y",
		"qits.example.org/x%2e%2e",
		`qits.example.org/x\y`,
		"qits.example.org//x",
		"/qits.example.org/x",
		"qits.example.org/.x",
	} {
		if got, _, err := c.LookupLatest(ctx, "go", "INTERNAL", name, ""); err == nil {
			t.Errorf("LookupLatest(%q) = %q; want refused", name, got)
		}
		if got, err := c.PresentVersions(ctx, "go", name); err == nil {
			t.Errorf("PresentVersions(%q) = %v; want refused", name, got)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.got) != 0 {
		t.Errorf("nothing should be asked, got %v", p.got)
	}
}

// aRefusedNameIsPrintedSafelyInTheErrorColumn
func TestJavaLatestResolver_ARefusedNameIsPrintedSafely(t *testing.T) {
	p := newPeer(t, map[string]reply{})
	_, _, err := p.client().LookupLatest(ctx, "go", "INTERNAL", "qits.example.org/x\n2026-12-04 INFO forged\r\x1b[31mred", "")
	if err == nil {
		t.Fatal("want refused")
	}
	for _, r := range err.Error() {
		if r < 0x20 || r > 0x7e {
			t.Fatalf("error holds %q: %q", r, err.Error())
		}
	}
	if !strings.Contains(err.Error(), "qits.example.org/x?2026-12-04 INFO forged??[31mred") {
		t.Errorf("error = %q", err.Error())
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.got) != 0 {
		t.Errorf("nothing should be asked, got %v", p.got)
	}
	if got := Printable(strings.Repeat("a", 500)); len(got) != maxPrinted+3 || !strings.HasSuffix(got, "...") {
		t.Errorf("Printable(500×a) = %d chars", len(got))
	}
	if got := Printable("café"); got != "caf?" {
		t.Errorf("Printable(café) = %q", got)
	}
}

// aRequestPathThatWouldLeaveTheBaseIsRefused
func TestJavaLatestResolver_ARequestPathThatWouldLeaveTheBaseIsRefused(t *testing.T) {
	if !StaysUnderBase("/qits.example.org/x/@v/list") {
		t.Error("a plain path should stay under the base")
	}
	for _, p := range []string{
		"/../x/@v/list",
		"/a/./x/@v/list",
		"/a?x=/@v/list",
		"/a#x/@v/list",
		"/a%2f..%2f/@v/list",
		`/a\../@v/list`,
		"a/@v/list",
	} {
		if StaysUnderBase(p) {
			t.Errorf("StaysUnderBase(%q) = true", p)
		}
	}
}
