package peers

// Scenario parity with the retired Java ArtifactPresenceTest, TicketClientTest and the
// fetch half of SbomIngestServiceTest (qits-4301).

import (
	"encoding/json"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
)

func TestJavaArtifactPresence_ReadsEachEcosystemsListing(t *testing.T) {
	p := newPeer(t, map[string]reply{
		// mavenReadsTheDerivedMetadataNotThePom
		"GET /maven/eu/wohlben/qits/qits-x-javalib/maven-metadata.xml": {body: `<metadata><versioning><versions><version>2026.1201.1</version><version>2026.1202.1</version></versions></versioning></metadata>`},
		// npmReadsThePackumentsVersionsWithTheScopeSlashEncoded
		"GET /npm/@qits%2Fui": {body: `{"name":"@qits/ui","versions":{"2026.1201.1":{},"2026.1202.1":{}}}`},
		// dockerReadsTheTagListingNotAManifest
		"GET /v2/qits/qits-x/tags/list": {body: `{"name":"qits/qits-x","tags":["2026.1201.1","2026.1202.1"]}`},
	})
	c := p.client()
	for _, tc := range []struct{ eco, name string }{
		{"maven", "eu.wohlben.qits:qits-x-javalib"},
		{"npm", "@qits/ui"},
		{"docker", "qits/qits-x"},
	} {
		got, err := c.PresentVersions(ctx, tc.eco, tc.name)
		if err != nil || len(got) != 2 || !got["2026.1201.1"] || !got["2026.1202.1"] {
			t.Errorf("PresentVersions(%s %s) = %v, %v", tc.eco, tc.name, got, err)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.got {
		if s.method != "GET" {
			t.Errorf("unexpected %s %s", s.method, s.uri)
		}
	}
}

// aFourOhFourIsNothingLeftAndAnythingElseFailsTheRun, and the go form
// aGoModuleThatIsGoneIsEmptyAndABadPathFailsTheRun. An invalid module path (Bad.Path's
// first element is upper case, ../escape leaves the base) fails the run before any
// request (qits-4321); a valid one the registry refuses fails it after.
func TestJavaArtifactPresence_AFourOhFourIsNothingLeftAndAnythingElseFails(t *testing.T) {
	p := newPeer(t, map[string]reply{
		"GET /maven/g/gone/maven-metadata.xml": {status: 404},
		"GET /npm/gone":                        {status: 404},
		"GET /v2/gone/tags/list":               {status: 404},
		"GET /go/qits.wohlben.eu/gone/@v/list": {status: 404},
		"GET /maven/g/down/maven-metadata.xml": {status: 500},
		"GET /npm/down":                        {status: 502},
		"GET /v2/down/tags/list":               {status: 401},
		"GET /go/qits.wohlben.eu/bad/@v/list":  {status: 400, body: "bad module path"},
	})
	c := p.client()
	for _, q := range [][2]string{{"maven", "g:gone"}, {"npm", "gone"}, {"docker", "gone"}, {"go", "qits.wohlben.eu/gone"}} {
		got, err := c.PresentVersions(ctx, q[0], q[1])
		if err != nil || len(got) != 0 {
			t.Errorf("PresentVersions(%v) = %v, %v; want nothing left", q, got, err)
		}
	}
	for _, q := range [][2]string{{"maven", "g:down"}, {"npm", "down"}, {"docker", "down"}, {"go", "qits.wohlben.eu/bad"}, {"go", "Bad.Path"}, {"go", "qits.wohlben.eu/../escape"}} {
		if got, err := c.PresentVersions(ctx, q[0], q[1]); err == nil {
			t.Errorf("PresentVersions(%v) = %v; want the run to fail", q, got)
		}
	}
}

// aDaemonReadsTheBrowseListingNotTheBinary (qits-4321): one GET of the qits-artifacts
// browse listing, never the per-version binary, whose read would keep it alive.
func TestJavaArtifactPresence_ADaemonReadsTheBrowseListingNotTheBinary(t *testing.T) {
	p := newPeer(t, map[string]reply{
		"GET /artifacts/api/repositories/daemons/daemons/qits-platform-access-cli/versions": {body: `{"versions":[{"version":"2026.1001.1","digest":"abc"}]}`},
	})
	c := p.client()
	c.Cfg.DaemonRepository = "daemons"
	got, err := c.PresentVersions(ctx, "daemon", "qits-platform-access-cli")
	if err != nil || len(got) != 1 || !got["2026.1001.1"] {
		t.Fatalf("PresentVersions = %v, %v", got, err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.got) != 1 || p.got[0].method != "GET" || p.got[0].uri != "/artifacts/api/repositories/daemons/daemons/qits-platform-access-cli/versions" {
		t.Fatalf("asked %v; want exactly one GET of the listing", p.got)
	}
	if strings.HasPrefix(p.got[0].uri, "/artifacts/daemons/") {
		t.Error("the binary was fetched")
	}
}

// A daemon listing that answers 404 is nothing left; anything else that is not a
// versions array fails the run; an empty array is empty; a name that cannot be
// addressed is refused without a request (qits-4321).
func TestJavaArtifactPresence_ADaemonListingFourOhFourIsNothingLeftAndAnythingElseFails(t *testing.T) {
	const base = "GET /artifacts/api/repositories/bins/daemons/"
	p := newPeer(t, map[string]reply{
		base + "gone/versions":  {status: 404},
		base + "empty/versions": {body: `{"versions":[]}`},
		base + "down/versions":  {status: 500},
		base + "bare/versions":  {body: `{}`},
		base + "null/versions":  {body: `{"versions":null}`},
		base + "html/versions":  {body: `<html/>`},
	})
	c := p.client()
	c.Cfg.DaemonRepository = "bins"
	for _, name := range []string{"gone", "empty"} {
		if got, err := c.PresentVersions(ctx, "daemon", name); err != nil || len(got) != 0 {
			t.Errorf("PresentVersions(%s) = %v, %v; want nothing left", name, got, err)
		}
	}
	for _, name := range []string{"down", "bare", "null", "html"} {
		if got, err := c.PresentVersions(ctx, "daemon", name); err == nil {
			t.Errorf("PresentVersions(%s) = %v; want the run to fail", name, got)
		}
	}
	p.mu.Lock()
	asked := len(p.got)
	p.mu.Unlock()
	for _, name := range []string{"", "a/../b", `a\b`, "a?b", "a#b", "a%2f", "a\nb"} {
		_, err := c.PresentVersions(ctx, "daemon", name)
		if err == nil {
			t.Errorf("PresentVersions(%q): want refused", name)
			continue
		}
		for _, r := range err.Error() {
			if r < 0x20 || r > 0x7e {
				t.Errorf("error holds %q: %q", r, err.Error())
			}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.got) != asked {
		t.Errorf("a refused name was asked: %v", p.got[asked:])
	}
	unconfigured := &Client{HTTP: p.srv.Client()}
	if _, err := unconfigured.PresentVersions(ctx, "daemon", "x"); err == nil {
		t.Error("no qits-artifacts URL: want an error")
	}
}

func TestJavaSbomIngestService_FetchSbom(t *testing.T) {
	for _, tc := range []struct {
		name, typ, art string
		route          string
		rep            reply
		want           sbom.Outcome
		reason         string
	}{
		// theNameGoesIntoThePathLiterallyWithItsSeparators
		{"maven colon literal", "maven", "eu.wohlben.qits:qits-x", "GET /artifacts/sboms/maven/eu.wohlben.qits:qits-x/-/1", reply{body: `{}`}, sbom.OutcomeFound, ""},
		{"npm scope slash literal", "npm", "@qits/ui", "GET /artifacts/sboms/npm/@qits/ui/-/1", reply{body: `{}`}, sbom.OutcomeFound, ""},
		{"image slash literal", "docker", "qits/qits-x", "GET /artifacts/sboms/docker/qits/qits-x/-/1", reply{body: `{}`}, sbom.OutcomeFound, ""},
		// aGoNameWithoutThePrefixIsAskedAsItStands
		{"bare go name", "go", "qits-x-golib", "GET /artifacts/sboms/go/qits-x-golib/-/1", reply{body: `{}`}, sbom.OutcomeFound, ""},
		// aNonJsonAnswerIsFailedRatherThanAnEmptyGraph
		{"html answer", "maven", "g:a", "GET /artifacts/sboms/maven/g:a/-/1", reply{body: `<html>oops</html>`}, sbom.OutcomeFailed, "the sbom answer did not parse as json"},
		// aFiveHundredIsFailedAndTheStatusIsInTheSentence
		{"server error", "maven", "g:a", "GET /artifacts/sboms/maven/g:a/-/1", reply{status: 500}, sbom.OutcomeUnreachable, "HTTP 500"},
		// aFourOhFourIsMissingAndNothingAsksAgain
		{"missing", "maven", "g:a", "GET /artifacts/sboms/maven/g:a/-/1", reply{status: 404}, sbom.OutcomeMissing, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPeer(t, map[string]reply{tc.route: tc.rep})
			c := p.client()
			c.Cfg.InternalGoPrefixes = []string{"qits.wohlben.eu"}
			a := c.FetchSbom(ctx, tc.typ, tc.art, "1")
			if a.Outcome != tc.want || a.Reason != tc.reason {
				t.Fatalf("answer = %+v, want outcome %v reason %q", a, tc.want, tc.reason)
			}
			if got := p.last(t).uri; "GET "+got != tc.route {
				t.Errorf("asked %s, want %s", got, tc.route)
			}
		})
	}
}

// readCommentAndDropAlsoWorkByBareUuid: a row from before qits-4933 keeps the ticket's
// uuid, and the sbom check reads, comments on and drops it by that id.
func TestJavaTicketClient_ReadCommentAndDropAlsoWorkByBareUuid(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000002"
	p := newPeer(t, map[string]reply{
		"GET /projects/api/work/" + id:                {body: `{"qualifiedId":"qits-7","status":"REPORTED","ticketType":"MAINTENANCE"}`},
		"POST /projects/api/work/" + id + "/comments": {},
		"POST /projects/api/work/" + id + "/status":   {},
	})
	c := p.client()
	got, err := c.Get(ctx, id)
	if err != nil || !got.Exists || got.Status != "REPORTED" || got.TicketType != "MAINTENANCE" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	if err := c.Comment(ctx, id, "note"); err != nil {
		t.Fatal(err)
	}
	if b := string(p.last(t).body); b != `{"body":"note"}` {
		t.Errorf("comment body = %s", b)
	}
	if err := c.Drop(ctx, id); err != nil {
		t.Fatal(err)
	}
	var drop map[string]string
	_ = json.Unmarshal(p.last(t).body, &drop)
	if drop["target"] != "DROPPED" {
		t.Errorf("drop body = %v", drop)
	}
}
