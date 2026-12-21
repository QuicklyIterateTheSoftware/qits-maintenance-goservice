package bus

// The release ledger's consumers (qits-4316), with the retired Java
// ScmEventListenerTest ledger scenarios and ReleaseLedgerBackfillTest mapped
// onto the event-log backfill. Every frame carries qits-release-service's
// SCMRelease payload: commitSha and projectId, never sha.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/manifest"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
)

// liveSCMRelease is one SCMRelease as qits-events served it on 2026-12-21
// (event 01a29870-8fbf-7c4a-a674-a823215b7371), verbatim.
const liveSCMRelease = `{"branch":"rel/qmags-rr-50/fold","commitSha":"fd98ae2087c3cc484df2f1cc6c1d0db060472ead","occurredAt":"2026-12-21T11:50:43.381905Z","priority":"MEDIUM","projectId":"qits","releaseRequestId":"01a2986d-c5f1-7783-9ed7-72e13bd0f722","releaseRequestQualifiedId":"qmags-rr-50","repository":"01a283cb-34e7-7636-b3c7-b2ca37120cae","repositoryName":"qits-maintenance-goservice","version":"2026.1221.115043"}`

var liveSCMReleaseAt = time.Date(2026, 12, 21, 11, 50, 43, 381905000, time.UTC)

// scmReleaseFrame builds an SCMRelease in the publisher's shape.
func scmReleaseFrame(project, repoID, repo, ver, sha string, at time.Time) eventstream.Frame {
	body, _ := json.Marshal(map[string]any{
		"branch":                    "rel/qx-rr-1/fold",
		"commitSha":                 sha,
		"occurredAt":                at.Format(time.RFC3339Nano),
		"priority":                  "MEDIUM",
		"projectId":                 project,
		"releaseRequestId":          ids.New().String(),
		"releaseRequestQualifiedId": "qx-rr-1",
		"repository":                repoID,
		"repositoryName":            repo,
		"version":                   ver,
	})
	return eventstream.Frame{ID: ids.New().String(), Name: "SCMRelease", OccurredAt: at, Payload: string(body)}
}

type ghTree struct {
	files    map[string]string
	gitlinks map[string]string // path -> sha
	blobErr  map[string]error
}

// fakeGitHost holds trees by commit and tags by repository; anything it does
// not hold answers scan.ErrNotHeld, as githost's 404 does, and down makes
// every call fail as an unreachable host does.
type fakeGitHost struct {
	mu    sync.Mutex
	tags  map[string]string // "<repo> <ref>" -> sha
	trees map[string]ghTree // sha -> tree
	down  error
	asked []string // "<project>/<repo> <ref>"
}

func newGitHost() *fakeGitHost {
	return &fakeGitHost{tags: map[string]string{}, trees: map[string]ghTree{}}
}

func (g *fakeGitHost) ask(project, repo, ref string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.asked = append(g.asked, project+"/"+repo+" "+ref)
	return g.down
}

func (g *fakeGitHost) HeadSha(_ context.Context, project, repo, ref string) (string, error) {
	if err := g.ask(project, repo, ref); err != nil {
		return "", err
	}
	if sha, ok := g.tags[repo+" "+ref]; ok {
		return sha, nil
	}
	return "", fmt.Errorf("githost tree of %s at %s answered 404: %w", repo, ref, scan.ErrNotHeld)
}

func (g *fakeGitHost) ListTree(_ context.Context, project, repo, ref string) ([]scan.TreeEntry, error) {
	if err := g.ask(project, repo, ref); err != nil {
		return nil, err
	}
	tree, ok := g.trees[ref]
	if !ok {
		return nil, fmt.Errorf("githost tree of %s at %s answered 404: %w", repo, ref, scan.ErrNotHeld)
	}
	var out []scan.TreeEntry
	for p := range tree.files {
		out = append(out, scan.TreeEntry{Path: p, Type: "blob"})
	}
	for p := range tree.blobErr {
		out = append(out, scan.TreeEntry{Path: p, Type: "blob"})
	}
	for p, sha := range tree.gitlinks {
		out = append(out, scan.TreeEntry{Path: p, Type: "commit", Sha: sha})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (g *fakeGitHost) ReadBlob(_ context.Context, _, _, ref, p string) (string, bool, error) {
	tree := g.trees[ref]
	if err := tree.blobErr[p]; err != nil {
		return "", false, err
	}
	c, ok := tree.files[p]
	return c, ok, nil
}

func (g *fakeGitHost) Contains(context.Context, string, string, string) (bool, error) {
	return false, errors.New("not asked here")
}

func (g *fakeGitHost) askedFor(repo string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, a := range g.asked {
		if strings.Contains(a, "/"+repo+" ") {
			out = append(out, a)
		}
	}
	return out
}

var ownedHere = manifest.OwnershipRules{
	MavenGroups:   []string{"eu.wohlben.qits"},
	NPMScopes:     []string{"@qits"},
	ImagePrefixes: []string{"qits/"},
	GoPrefixes:    []string{"qits.wohlben.eu"},
}

func ledgerDeps(t *testing.T) (Deps, *db.Pool, *fakeGitHost) {
	t.Helper()
	d, pool := releaseDeps(t)
	gh := newGitHost()
	d.Scan.GitHost = gh
	d.Scan.Ownership = ownedHere
	return d, pool, gh
}

// deliverTo runs one consumer's handler and returns its error, for the
// frames a test expects to stay owed.
func deliverTo(t *testing.T, d Deps, consumer string, f eventstream.Frame) error {
	t.Helper()
	for _, l := range Listeners(d) {
		if l.ConsumerID == consumer {
			return l.Handle(context.Background(), nil, f)
		}
	}
	t.Fatalf("no %s listener", consumer)
	return nil
}

type ledgerPin struct{ eco, name, version string }

// ledgerRow is a release row and its pins; found is false without a row.
func ledgerRow(t *testing.T, pool *db.Pool, repo, ver string) (sha string, at time.Time, pins []ledgerPin, found bool) {
	t.Helper()
	ctx := context.Background()
	err := pool.QueryRow(ctx, `SELECT sha, occurred_at FROM mt_release WHERE repository = $1 AND version = $2`, repo, ver).Scan(&sha, &at)
	if err != nil {
		return "", time.Time{}, nil, false
	}
	rows, err := pool.Query(ctx, `
		SELECT p.ecosystem, p.name, COALESCE(p.version, '') FROM mt_release_pin p JOIN mt_release r ON r.id = p.release_id
		 WHERE r.repository = $1 AND r.version = $2 ORDER BY 1, 2`, repo, ver)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var p ledgerPin
		if err := rows.Scan(&p.eco, &p.name, &p.version); err != nil {
			t.Fatal(err)
		}
		pins = append(pins, p)
	}
	return sha, at, pins, true
}

func countRows(t *testing.T, pool *db.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// serviceTree is a released tree with an internal Go module, an internal and
// an external base image, an external npm package and a gitlink.
func serviceTree() ghTree {
	return ghTree{
		files: map[string]string{
			"go.mod":       "module qits.wohlben.eu/qits-maintenance-goservice\n\ngo 1.27\n\nrequire qits.wohlben.eu/qits-eventstream-golib v0.20261220.202150\n\nrequire github.com/google/uuid v1.6.0\n",
			"Dockerfile":   "FROM qits/base:2026.1220.1\nFROM alpine:3.20\n",
			"package.json": `{"dependencies":{"left-pad":"1.3.0"}}`,
			".gitmodules":  "[submodule \"qits-x-frontend\"]\n\tpath = webui\n\turl = ../qits-x-frontend.git\n",
		},
		gitlinks: map[string]string{"webui": "f00dfeed"},
	}
}

var serviceTreePins = []ledgerPin{
	{"docker", "alpine", "3.20"},
	{"docker", "qits/base", "2026.1220.1"},
	{"gitlink", "qits-x-frontend", "f00dfeed"},
	{"go", "qits.wohlben.eu/qits-eventstream-golib", "v0.20261220.202150"},
}

// AC 1, 2, 10: the payload qits-release-service publishes records the release
// at its commit, at the event's time, with the pins its released tree declares.
func TestReleaseLedger_TheLivePayloadRecordsTheReleasedTreesPins(t *testing.T) {
	d, pool, gh := ledgerDeps(t)
	gh.trees["fd98ae2087c3cc484df2f1cc6c1d0db060472ead"] = serviceTree()
	before := generation(t, pool)

	handlerOf(t, d, ConsumerReleaseLedger)(eventstream.Frame{Name: "SCMRelease", OccurredAt: liveSCMReleaseAt, Payload: liveSCMRelease})

	sha, at, pins, found := ledgerRow(t, pool, "qits-maintenance-goservice", "2026.1221.115043")
	if !found || sha != "fd98ae2087c3cc484df2f1cc6c1d0db060472ead" {
		t.Fatalf("release row: found %v, sha %q", found, sha)
	}
	if !at.Equal(liveSCMReleaseAt) {
		t.Errorf("occurred_at = %v, want the event's %v", at, liveSCMReleaseAt)
	}
	if !reflect.DeepEqual(pins, serviceTreePins) {
		t.Errorf("pins =\n%v\nwant\n%v", pins, serviceTreePins)
	}
	if want := []string{"qits/qits-maintenance-goservice fd98ae2087c3cc484df2f1cc6c1d0db060472ead"}; !reflect.DeepEqual(gh.asked, want) {
		t.Errorf("githost asked %v, want only the released commit's tree under the payload's project", gh.asked)
	}
	if g := generation(t, pool); g != before+1 {
		t.Errorf("generation = %d, want %d", g, before+1)
	}
}

// ScmEventListenerTest.aReleaseRecordsTheLedgerAtItsTagsCommitAndMovesNoGitlinkLatest
// and anOlderReleaseArrivingLateStillGetsItsLedgerRow: each release gets its
// row and its pins, an older one arriving late included, and no gitlink
// latest or branch row moves.
func TestJavaScmEventListener_AReleaseRecordsTheLedgerAndMovesNoGitlinkLatest(t *testing.T) {
	d, pool, gh := ledgerDeps(t)
	gh.trees["bbbbbbb"] = ghTree{files: map[string]string{"go.mod": "module x\nrequire qits.wohlben.eu/qits-lib v2.0.0\n"}}
	gh.trees["aaaaaaa"] = ghTree{files: map[string]string{"go.mod": "module x\nrequire qits.wohlben.eu/qits-lib v1.0.0\n"}}
	h := handlerOf(t, d, ConsumerReleaseLedger)
	newer := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	h(scmReleaseFrame("qits", "cat-a", "qits-a", "2026.1220.1", "bbbbbbb", newer))
	h(scmReleaseFrame("qits", "cat-a", "qits-a", "2026.1101.1", "aaaaaaa", newer.Add(time.Minute))) // late

	for ver, want := range map[string]struct{ sha, lib string }{"2026.1220.1": {"bbbbbbb", "v2.0.0"}, "2026.1101.1": {"aaaaaaa", "v1.0.0"}} {
		sha, _, pins, found := ledgerRow(t, pool, "qits-a", ver)
		if !found || sha != want.sha || !reflect.DeepEqual(pins, []ledgerPin{{"go", "qits.wohlben.eu/qits-lib", want.lib}}) {
			t.Errorf("release %s: found %v sha %q pins %v", ver, found, sha, pins)
		}
	}
	if n := countRows(t, pool, `SELECT count(*) FROM mt_latest`); n != 0 {
		t.Errorf("mt_latest rows = %d, want no gitlink latest", n)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM mt_branch`); n != 0 {
		t.Errorf("mt_branch rows = %d, want none", n)
	}
}

// ReleaseLedgerTest.recordingTheSameReleaseAgainReplacesItsPinsRatherThanAddingToThem,
// through the bus: a redelivery replaces the release's pins.
func TestReleaseLedger_ARedeliveryReplacesThePins(t *testing.T) {
	d, pool, gh := ledgerDeps(t)
	gh.trees["c1"] = serviceTree()
	h := handlerOf(t, d, ConsumerReleaseLedger)
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	h(scmReleaseFrame("qits", "cat-a", "qits-a", "1.0.0", "c1", at))
	gh.trees["c1"] = ghTree{files: map[string]string{"go.mod": "module x\nrequire qits.wohlben.eu/qits-lib v1.0.0\n"}}
	h(scmReleaseFrame("qits", "cat-a", "qits-a", "1.0.0", "c1", at))
	if _, _, pins, _ := ledgerRow(t, pool, "qits-a", "1.0.0"); !reflect.DeepEqual(pins, []ledgerPin{{"go", "qits.wohlben.eu/qits-lib", "v1.0.0"}}) {
		t.Errorf("pins after redelivery = %v", pins)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM mt_release`); n != 1 {
		t.Errorf("rows = %d, want one", n)
	}
}

// ScmEventListenerTest.aGitHostThatWillNotAnswerIsLeftToThrowSoTheReleaseStaysOwed
// and aLedgerThatCannotReadTheReleasedTreeIsLeftToThrow: the handler returns
// the error (the frame stays owed), writes nothing, and the redelivery after
// the host is back records the release.
func TestJavaScmEventListener_AnUnreadableReleaseStaysOwed(t *testing.T) {
	for name, breakIt := range map[string]func(*fakeGitHost){
		"host down": func(g *fakeGitHost) { g.down = errors.New("dial tcp: connection refused") },
		"manifest not served": func(g *fakeGitHost) {
			g.trees["c1"] = ghTree{files: map[string]string{"go.mod": "module x\n"}, blobErr: map[string]error{"Dockerfile": errors.New("blob 500")}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, pool, gh := ledgerDeps(t)
			gh.trees["c1"] = serviceTree()
			breakIt(gh)
			before := generation(t, pool)
			f := scmReleaseFrame("qits", "cat-a", "qits-a", "1.0.0", "c1", time.Now())
			err := deliverTo(t, d, ConsumerReleaseLedger, f)
			if err == nil || errors.Is(err, scan.ErrNotHeld) {
				t.Fatalf("err = %v, want the frame to stay owed", err)
			}
			if _, _, _, found := ledgerRow(t, pool, "qits-a", "1.0.0"); found {
				t.Error("a row was written")
			}
			if generation(t, pool) != before {
				t.Error("the generation moved")
			}
			gh.down = nil
			gh.trees["c1"] = serviceTree()
			if err := deliverTo(t, d, ConsumerReleaseLedger, f); err != nil {
				t.Fatal(err)
			}
			if _, _, pins, _ := ledgerRow(t, pool, "qits-a", "1.0.0"); !reflect.DeepEqual(pins, serviceTreePins) {
				t.Errorf("pins after the retry = %v", pins)
			}
		})
	}
}

// ScmEventListenerTest.aReleaseWhoseTagTheGitHostDoesNotHoldRecordsNothingAndIsSettled:
// a commit the host does not hold is settled with nothing written.
func TestJavaScmEventListener_AReleaseTheGitHostDoesNotHoldIsSettled(t *testing.T) {
	d, pool, _ := ledgerDeps(t)
	before := generation(t, pool)
	if err := deliverTo(t, d, ConsumerReleaseLedger, scmReleaseFrame("qits", "cat-a", "qits-a", "1.0.0", "gone", time.Now())); err != nil {
		t.Fatalf("err = %v, want settled", err)
	}
	if _, _, _, found := ledgerRow(t, pool, "qits-a", "1.0.0"); found || generation(t, pool) != before {
		t.Error("a release the host does not hold wrote something")
	}
}

// AC 6, ScmEventListenerTest.aRepositoryTheInventoryDoesNotHoldIsAddressedByThePayloadsProject:
// the inventory's project first, the payload's for a repository no scan has
// reached yet, and no project at all settles with nothing written.
func TestJavaScmEventListener_TheProjectTheTreeIsReadUnder(t *testing.T) {
	d, pool, gh := ledgerDeps(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO mt_repository (name, project, catalog_id, archetype, status, dependency_bumps)
		VALUES ('qits-held', 'qits', 'cat-held', 'SERVICE', 'OK', true)`); err != nil {
		t.Fatal(err)
	}
	gh.trees["c1"] = ghTree{}
	h := handlerOf(t, d, ConsumerReleaseLedger)
	h(scmReleaseFrame("proj-other", "cat-held", "qits-held", "1.0.0", "c1", time.Now()))
	h(scmReleaseFrame("proj-new", "cat-new", "qits-new", "1.0.0", "c1", time.Now()))
	h(scmReleaseFrame("", "cat-none", "qits-none", "1.0.0", "c1", time.Now()))

	if got := gh.askedFor("qits-held"); !reflect.DeepEqual(got, []string{"qits/qits-held c1"}) {
		t.Errorf("held repository asked %v, want under the inventory's project", got)
	}
	if got := gh.askedFor("qits-new"); !reflect.DeepEqual(got, []string{"proj-new/qits-new c1"}) {
		t.Errorf("new repository asked %v, want under the payload's project", got)
	}
	for _, repo := range []string{"qits-held", "qits-new"} {
		if _, _, _, found := ledgerRow(t, pool, repo, "1.0.0"); !found {
			t.Errorf("%s: no row", repo)
		}
	}
	if _, _, _, found := ledgerRow(t, pool, "qits-none", "1.0.0"); found || len(gh.askedFor("qits-none")) != 0 {
		t.Error("a release under no project was read or recorded")
	}
}

// A payload without commitSha reads the tag; one without repositoryName is
// named by its catalog id; one without a version, or naming nothing, is settled.
func TestReleaseLedger_PayloadVariants(t *testing.T) {
	d, pool, gh := ledgerDeps(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO mt_repository (name, project, catalog_id, archetype, status, dependency_bumps)
		VALUES ('qits-c', 'qits', 'cat-c', 'SERVICE', 'OK', true)`); err != nil {
		t.Fatal(err)
	}
	gh.tags["qits-c refs/tags/1.0.0"] = "c-tag"
	gh.trees["c-tag"] = ghTree{}
	gh.trees["c-2"] = ghTree{}
	h := handlerOf(t, d, ConsumerReleaseLedger)
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	h(scmReleaseFrame("qits", "cat-c", "qits-c", "1.0.0", "", at))
	h(eventstream.Frame{Name: "SCMRelease", OccurredAt: at, Payload: `{"projectId":"qits","repository":"cat-c","version":"2.0.0","commitSha":"c-2"}`})
	h(eventstream.Frame{Name: "SCMRelease", Payload: `{"projectId":"qits","repository":"cat-unknown","version":"3.0.0","commitSha":"c-2"}`})
	h(eventstream.Frame{Name: "SCMRelease", Payload: `{"projectId":"qits","repositoryName":"qits-c","commitSha":"c-2"}`})

	if sha, rat, _, found := ledgerRow(t, pool, "qits-c", "1.0.0"); !found || sha != "c-tag" || !rat.Equal(at) {
		t.Errorf("blank commitSha: found %v sha %q at %v", found, sha, rat)
	}
	if sha, _, _, found := ledgerRow(t, pool, "qits-c", "2.0.0"); !found || sha != "c-2" {
		t.Errorf("catalog id: found %v sha %q", found, sha)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM mt_release`); n != 2 {
		t.Errorf("rows = %d, want two", n)
	}
}

// AC 5: the ledger is its own consumer, so a release that stays owed there
// never stops maintenance-branch-tracking: the same release still asks for its
// scan, and a later main push is still handled.
func TestReleaseLedger_AStuckReleaseDoesNotStopMainPushScans(t *testing.T) {
	d, pool, gh := ledgerDeps(t)
	gh.down = errors.New("githost unreachable")
	release := scmReleaseFrame("qits", "cat-a", "qits-a", "1.0.0", "c1", time.Now())
	if err := deliverTo(t, d, ConsumerReleaseLedger, release); err == nil {
		t.Fatal("the ledger settled a release it could not read")
	}
	track := handlerOf(t, d, ConsumerBranchTracking)
	track(release)
	track(eventstream.Frame{Name: "SCMPush", Payload: `{"projectId":"qits","repositoryName":"qits-b","branch":"main"}`})
	if scansRequested(t, pool, "qits-a") != 1 || scansRequested(t, pool, "qits-b") != 1 {
		t.Errorf("scans: qits-a %d, qits-b %d, want one each", scansRequested(t, pool, "qits-a"), scansRequested(t, pool, "qits-b"))
	}
	ledger, tracking := 0, 0
	for _, l := range Listeners(d) {
		for _, n := range l.Names {
			if n == "SCMRelease" && l.ConsumerID == ConsumerReleaseLedger {
				ledger++
			}
			if n == "SCMRelease" && l.ConsumerID == ConsumerBranchTracking {
				tracking++
			}
		}
	}
	if ledger != 1 || tracking != 1 {
		t.Errorf("SCMRelease consumers: ledger %d, branch tracking %d", ledger, tracking)
	}
}

// --- the backfill (ReleaseLedgerBackfillTest) ---------------------------------

func backfillDeps(t *testing.T) (Deps, *db.Pool, *fakeGitHost, *LedgerBackfill) {
	t.Helper()
	d, pool, gh := ledgerDeps(t)
	b := &LedgerBackfill{Q: d.Q, Scan: d.Scan, Since: BackfillSince, Log: d.Log}
	d.Backfill = b
	return d, pool, gh, b
}

func owedRows(t *testing.T, pool *db.Pool) map[string]int {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT repository || ' ' || version, attempts FROM mt_release_ledger_owed`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			t.Fatal(err)
		}
		out[k] = n
	}
	return out
}

func TestReleaseLedgerBackfill_IsDeclaredToReplayFromTheStart(t *testing.T) {
	d, _, _, _ := backfillDeps(t)
	var found bool
	for _, l := range Listeners(d) {
		if l.ConsumerID == ConsumerReleaseLedgerBackfill {
			found = true
			if !l.ReplayFromEpoch || !reflect.DeepEqual(l.Names, []string{"SCMRelease"}) {
				t.Errorf("backfill listener = %+v", l)
			}
		}
		if l.ConsumerID != ConsumerReleaseLedgerBackfill && l.ReplayFromEpoch {
			t.Errorf("%s replays from the start", l.ConsumerID)
		}
	}
	if !found {
		t.Fatal("no backfill listener")
	}
}

// ReleaseLedgerBackfillTest.itRecordsOnlyTheReleasesTheLedgerDoesNotAlreadyHold,
// and AC 7, 8: a held release is not read again, only moved back to its
// event's time; one not held is owed, then recorded once at its event's time.
func TestReleaseLedgerBackfill_RecordsOnlyWhatTheLedgerDoesNotHold(t *testing.T) {
	d, pool, gh, b := backfillDeps(t)
	ctx := context.Background()
	event := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	healed := time.Date(2026, 12, 20, 20, 52, 55, 0, time.UTC)
	if _, err := pool.Exec(ctx, `INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main)
		VALUES ($1, 'qits-healed', '1.0.0', 'h1', $2, false)`, ids.New(), healed); err != nil {
		t.Fatal(err)
	}
	gh.trees["m1"] = serviceTree()
	h := handlerOf(t, d, ConsumerReleaseLedgerBackfill)
	h(scmReleaseFrame("qits", "cat-h", "qits-healed", "1.0.0", "h1", event))
	h(scmReleaseFrame("qits", "cat-m", "qits-missing", "1.0.0", "m1", event))

	if len(gh.asked) != 0 {
		t.Errorf("the sweep read the git host: %v", gh.asked)
	}
	if _, at, _, _ := ledgerRow(t, pool, "qits-healed", "1.0.0"); !at.Equal(event) {
		t.Errorf("healed row's time = %v, want the event's %v", at, event)
	}
	if got := owedRows(t, pool); !reflect.DeepEqual(got, map[string]int{"qits-missing 1.0.0": 0}) {
		t.Fatalf("owed = %v", got)
	}

	if !b.RecordNext(ctx) {
		t.Fatal("nothing recorded")
	}
	if b.RecordNext(ctx) {
		t.Error("a second release was recorded")
	}
	sha, at, pins, found := ledgerRow(t, pool, "qits-missing", "1.0.0")
	if !found || sha != "m1" || !at.Equal(event) || !reflect.DeepEqual(pins, serviceTreePins) {
		t.Errorf("backfilled: found %v sha %q at %v pins %v", found, sha, at, pins)
	}
	if got := owedRows(t, pool); len(got) != 0 {
		t.Errorf("owed after the record = %v", got)
	}
	// A replay of the same events reads nothing more.
	h(scmReleaseFrame("qits", "cat-m", "qits-missing", "1.0.0", "m1", event))
	if got := owedRows(t, pool); len(got) != 0 || len(gh.askedFor("qits-missing")) != 1 {
		t.Errorf("a replay owed %v and asked %v", got, gh.askedFor("qits-missing"))
	}
}

// ReleaseLedgerBackfillTest.aRowWithNoShaAndOneWithNoRepositoryAreBothSkipped,
// mapped: a release before the cutover, and one under no project, are skipped.
func TestReleaseLedgerBackfill_SkipsWhatItCannotOrNeedNotRead(t *testing.T) {
	d, pool, _, _ := backfillDeps(t)
	h := handlerOf(t, d, ConsumerReleaseLedgerBackfill)
	h(scmReleaseFrame("qits", "cat-old", "qits-old", "1.0.0", "o1", BackfillSince.Add(-time.Hour)))
	h(scmReleaseFrame("", "cat-none", "qits-none", "1.0.0", "n1", BackfillSince.Add(time.Hour)))
	h(eventstream.Frame{Name: "SCMRelease", Payload: `not json`})
	if got := owedRows(t, pool); len(got) != 0 {
		t.Errorf("owed = %v, want nothing", got)
	}
}

// ReleaseLedgerBackfillTest.oneRepositoryThatCannotBeReadDoesNotStopTheRest: a
// release that fails is counted and left for the next boot, one the host does
// not hold is dropped, and the others are recorded regardless.
func TestReleaseLedgerBackfill_OneUnreadableRepositoryDoesNotStopTheRest(t *testing.T) {
	d, pool, gh, b := backfillDeps(t)
	ctx := context.Background()
	h := handlerOf(t, d, ConsumerReleaseLedgerBackfill)
	event := BackfillSince.Add(time.Hour)
	gh.trees["dark"] = ghTree{files: map[string]string{"go.mod": "module x\n"}, blobErr: map[string]error{"Dockerfile": errors.New("blob 500")}}
	gh.trees["fine"] = ghTree{}
	h(scmReleaseFrame("qits", "cat-d", "qits-dark", "1.0.0", "dark", event))
	h(scmReleaseFrame("qits", "cat-g", "qits-gone", "1.0.0", "gone", event.Add(time.Minute)))
	h(scmReleaseFrame("qits", "cat-f", "qits-fine", "1.0.0", "fine", event.Add(2*time.Minute)))

	n := 0
	for b.RecordNext(ctx) {
		n++
	}
	if n != 3 {
		t.Errorf("steps = %d, want one per owed release", n)
	}
	if _, _, _, found := ledgerRow(t, pool, "qits-fine", "1.0.0"); !found {
		t.Error("the readable release was not recorded")
	}
	if got := owedRows(t, pool); !reflect.DeepEqual(got, map[string]int{"qits-dark 1.0.0": 1}) {
		t.Errorf("owed = %v, want only the unreadable one, counted once", got)
	}
	// A new process (the next boot) asks again.
	b2 := &LedgerBackfill{Q: d.Q, Scan: d.Scan}
	gh.trees["dark"] = ghTree{}
	if !b2.RecordNext(ctx) {
		t.Fatal("the next boot did not ask again")
	}
	if got := owedRows(t, pool); len(got) != 0 {
		t.Errorf("owed after the retry = %v", got)
	}
}

// Kick drains every owed release through the work queue, one step per job,
// and a kick while draining is not lost.
func TestReleaseLedgerBackfill_KickDrainsThroughTheWorkQueue(t *testing.T) {
	d, pool, gh, b := backfillDeps(t)
	var queued []func(context.Context)
	b.Scan.Submit = func(_ string, fn func(context.Context)) { queued = append(queued, fn) }
	d.Backfill = b
	gh.trees["c1"] = ghTree{}
	h := handlerOf(t, d, ConsumerReleaseLedgerBackfill)
	event := BackfillSince.Add(time.Hour)
	h(scmReleaseFrame("qits", "cat-a", "qits-a", "1.0.0", "c1", event))
	h(scmReleaseFrame("qits", "cat-b", "qits-b", "1.0.0", "c1", event))
	if len(queued) != 1 {
		t.Fatalf("queued = %d, want one drain job", len(queued))
	}
	jobs := 0
	for len(queued) > 0 {
		fn := queued[0]
		queued = queued[1:]
		fn(context.Background())
		jobs++
		if jobs == 1 {
			// Owed while the drain runs: picked up by the same drain.
			h(scmReleaseFrame("qits", "cat-c", "qits-c", "1.0.0", "c1", event))
		}
	}
	for _, repo := range []string{"qits-a", "qits-b", "qits-c"} {
		if _, _, _, found := ledgerRow(t, pool, repo, "1.0.0"); !found {
			t.Errorf("%s not recorded", repo)
		}
	}
	// Idle again: the next kick queues a fresh drain.
	b.Kick()
	if len(queued) != 1 {
		t.Errorf("queued after idle kick = %d", len(queued))
	}
	// Without a work queue a kick does nothing.
	(&LedgerBackfill{Q: d.Q, Scan: scan.Service{Q: d.Q}}).Kick()
}
