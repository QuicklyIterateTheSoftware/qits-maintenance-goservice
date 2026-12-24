package peers

import (
	"testing"
)

// bJListOne lists one request row, wrapped the way qits-release answers
// GET …/release-requests ({"requests": [...]}).
func bJListOne(t *testing.T, row string) (open, inFlight, placed bool) {
	t.Helper()
	got := newPeer(t, map[string]reply{
		"GET /release/api/repositories/repo-1/release-requests": {body: `{"requests":[` + row + `]}`},
	}).client().ListRequests(ctx, "repo-1")
	if !got.Readable || len(got.Requests) != 1 {
		t.Fatalf("listing = %+v", got)
	}
	r := got.Requests[0]
	return r.Open, r.InFlight, r.Placed
}

// TestJavaReleaseRequestClient ports the Java ReleaseRequestClientTest
// scenarios on what holds a repository: every open state of qits-release
// holds, and a RELEASED request is in flight until its publish (the PUBLISH
// phase of its pipeline or its publish gate) or its deployment gate failed,
// read off qits-release's pipeline and qualityGates.
func TestJavaReleaseRequestClient(t *testing.T) {
	const failedPublishPhase = `"pipeline":{"phases":[{"phase":"QA","state":"SUCCESS"},{"phase":"PUBLISH","state":"FAILED"}],"gates":[]}`
	cases := []struct {
		name           string
		row            string
		open, inFlight bool
	}{
		// Every open state, of any kind, holds its repository.
		{"queued is open", `{"qualifiedId":"r","state":"QUEUED"}`, true, false},
		{"pending is open", `{"qualifiedId":"r","state":"PENDING"}`, true, false},
		{"a folded request is open and on its way", `{"qualifiedId":"r","state":"FOLDED"}`, true, false},
		{"conflicted is open", `{"qualifiedId":"r","state":"CONFLICTED"}`, true, false},
		{"source missing is open", `{"qualifiedId":"r","state":"SOURCE_MISSING"}`, true, false},
		{"rejected is open", `{"qualifiedId":"r","state":"REJECTED"}`, true, false},
		{"ready is open", `{"qualifiedId":"r","state":"READY"}`, true, false},
		{"a failed release is open, the next fold re-arms it", `{"qualifiedId":"r","state":"FAILED"}`, true, false},
		// Only closed requests do not hold.
		{"withdrawn is closed", `{"qualifiedId":"r","state":"WITHDRAWN"}`, false, false},
		{"finalized is closed", `{"qualifiedId":"r","state":"FINALIZED"}`, false, false},
		{"obsolete is closed", `{"qualifiedId":"r","state":"OBSOLETE"}`, false, false},
		// A RELEASED request.
		{"released with no pipeline at all is in flight", `{"qualifiedId":"r","state":"RELEASED","pipeline":null,"qualityGates":[]}`, false, true},
		{"released with a pending publish is in flight",
			`{"qualifiedId":"r","state":"RELEASED","pipeline":{"phases":[{"phase":"PUBLISH","state":"RUNNING"}]},"qualityGates":[{"kind":"publish","state":"PENDING"}]}`, false, true},
		{"released with a passed publish is in flight",
			`{"qualifiedId":"r","state":"RELEASED","pipeline":{"phases":[{"phase":"PUBLISH","state":"SUCCESS"}]},"qualityGates":[{"kind":"publish","state":"PASSED"}]}`, false, true},
		{"released with a failed publish phase is not in flight", `{"qualifiedId":"r","state":"RELEASED",` + failedPublishPhase + `}`, false, false},
		{"released with a failed publish gate is not in flight",
			`{"qualifiedId":"r","state":"RELEASED","qualityGates":[{"kind":"publish","state":"FAILED"}]}`, false, false},
		{"released with a failed deployment gate is not in flight",
			`{"qualifiedId":"r","state":"RELEASED","pipeline":{"phases":[{"phase":"PUBLISH","state":"SUCCESS"},{"phase":"DEPLOY","state":"FAILED"}]},"qualityGates":[{"kind":"publish","state":"PASSED"},{"kind":"deployment","state":"FAILED"}]}`,
			false, false},
		{"released with a passing deployment gate is in flight",
			`{"qualifiedId":"r","state":"RELEASED","qualityGates":[{"kind":"publish","state":"PASSED"},{"kind":"deployment","state":"PASSED"}]}`, false, true},
		{"a failed build gate does not end a release",
			`{"qualifiedId":"r","state":"RELEASED","qualityGates":[{"kind":"build","state":"FAILED"}]}`, false, true},
		// A non-released state is never in flight, whatever the publish and the gate say.
		{"finalized with a passing publish is not in flight",
			`{"qualifiedId":"r","state":"FINALIZED","qualityGates":[{"kind":"publish","state":"PASSED"},{"kind":"deployment","state":"PENDING"}]}`, false, false},
		{"ready with a pending publish is open, not in flight",
			`{"qualifiedId":"r","state":"READY","pipeline":{"phases":[{"phase":"PUBLISH","state":"PENDING"}]}}`, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			open, inFlight, _ := bJListOne(t, c.row)
			if open != c.open || inFlight != c.inFlight {
				t.Fatalf("open %v inFlight %v, want open %v inFlight %v", open, inFlight, c.open, c.inFlight)
			}
		})
	}
}

// TestJavaReleaseRequestClient_PlacedIsReadOffThePlacement: a request is
// placed once a target holds it (placement.node), so only a bump request
// no node holds yet counts against the room.
func TestJavaReleaseRequestClient_PlacedIsReadOffThePlacement(t *testing.T) {
	for _, c := range []struct {
		name, row string
		placed    bool
	}{
		{"a target holds it", `{"qualifiedId":"r","state":"PENDING","placement":{"targetId":"t-1","node":"workstation"}}`, true},
		{"no target holds it yet", `{"qualifiedId":"r","state":"PENDING","placement":{"targetId":null,"node":null}}`, false},
		{"a target whose name qits-release does not know counts as none", `{"qualifiedId":"r","state":"PENDING","placement":{"targetId":"t-1","node":null}}`, false},
		{"a blank name is none", `{"qualifiedId":"r","state":"PENDING","placement":{"node":" "}}`, false},
		{"no placement", `{"qualifiedId":"r","state":"PENDING"}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, _, placed := bJListOne(t, c.row); placed != c.placed {
				t.Fatalf("placed = %v, want %v", placed, c.placed)
			}
		})
	}
}
