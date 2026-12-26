package inventory_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

const foldLib = "eu.wohlben.qits:lib-fold"

// fakeFolds is qits-release and the git host: each listing is the next of
// lists (the last one stays), and a commit it has no version for is not held.
type fakeFolds struct {
	mu      sync.Mutex
	lists   [][]inventory.ReleaseRequest
	listErr error
	held    map[string]string // sha -> the version of foldLib its tree pins
	hold    chan struct{}     // when set, a read waits for it
	listed  []string
	reads   []string
}

func (f *fakeFolds) ProjectRequests(_ context.Context, project string) ([]inventory.ReleaseRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listed = append(f.listed, project)
	if f.listErr != nil || len(f.lists) == 0 {
		return nil, f.listErr
	}
	now := f.lists[0]
	if len(f.lists) > 1 {
		f.lists = f.lists[1:]
	}
	return now, nil
}

func (f *fakeFolds) FoldPins(_ context.Context, project, repository, sha string) ([]inventory.FoldPin, error) {
	if f.hold != nil {
		<-f.hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads = append(f.reads, project+"/"+repository+"@"+sha)
	version, ok := f.held[sha]
	switch {
	case version == "panic":
		panic("no such line")
	case !ok:
		return nil, errors.New("githost answered 404")
	}
	return []inventory.FoldPin{
		{Ecosystem: "maven", Name: foldLib, Version: version, Kind: "INTERNAL", ManifestPath: "pom.xml"},
		{Ecosystem: "docker", Name: "hub/library/redis", Version: version, Kind: "EXTERNAL", ManifestPath: "Dockerfile"},
	}, nil
}

func request(n, state, sha string) inventory.ReleaseRequest {
	return inventory.ReleaseRequest{QualifiedID: "prov-rr-" + n, Repository: "prov", State: state, MergedSha: sha}
}

func foldService(t *testing.T, f *fakeFolds) (inventory.Service, *db.Pool) {
	t.Helper()
	pool := testkit.OpenDB(t)
	eJIRepo(t, pool, "prov", "OK", "")
	eJIPin(t, pool, "prov", "docker", "hub/library/postgres", "18.4", "EXTERNAL")
	svc := eJIService(pool, nil)
	svc.Folds = inventory.NewOpenFolds(f, f)
	return svc, pool
}

func foldLine(version, request string) string {
	return "maven " + foldLib + " " + version + " prov pom.xml | the open release request " + request
}

func assertPins(t *testing.T, svc inventory.Service, want ...string) {
	t.Helper()
	src, err := svc.Pins(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := eJILines(src); !slices.Equal(got, want) {
		t.Fatalf("pins:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func assertRefused(t *testing.T, svc inventory.Service, kind error, says ...string) {
	t.Helper()
	_, pinsErr := svc.Pins(context.Background())
	_, imagesErr := svc.Images(context.Background())
	for door, err := range map[string]error{"Pins": pinsErr, "Images": imagesErr} {
		if !errors.Is(err, kind) {
			t.Fatalf("%s: %v, want %v", door, err, kind)
		}
		for _, s := range says {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("%s: %q does not say %q", door, err, s)
			}
		}
	}
}

func TestOnlyOpenRequestsWithAFoldPin(t *testing.T) {
	states := []string{"PENDING", "FOLDED", "CONFLICTED", "SOURCE_MISSING", "REJECTED", "READY", "FAILED", "RELEASED", "QUEUED", "A_NEW_STATE"}
	f := &fakeFolds{held: map[string]string{}}
	var list []inventory.ReleaseRequest
	var want []string
	for i, state := range states {
		n := string(rune('a' + i))
		f.held["open-"+n] = "1." + n
		list = append(list, request(n, state, "open-"+n))
		want = append(want, foldLine("1."+n, "prov-rr-"+n))
	}
	// No tree is held for these: reading one would refuse.
	list = append(list, request("x", "FINALIZED", "gone"), request("y", "WITHDRAWN", "gone"), request("z", "obsolete", "gone"),
		request("0", "PENDING", ""))
	f.lists = [][]inventory.ReleaseRequest{list}
	svc, _ := foldService(t, f)
	assertPins(t, svc, want...)
}

func TestTheProjectsAreAskedForByTheirSlugOnce(t *testing.T) {
	f := &fakeFolds{}
	svc, pool := foldService(t, f)
	const key = "00000000-0000-4000-8000-0000000000b1"
	exec(t, pool, `INSERT INTO mt_project (id, slug) VALUES ($1, 'nodes'), ('landing', 'landing')`, key)
	exec(t, pool, `INSERT INTO mt_repository (name, project, status) VALUES ('nodes-app', $1, 'OK'), ('no-project', NULL, 'ABSENT')`, key)
	assertPins(t, svc)
	slices.Sort(f.listed)
	if want := []string{"landing", "nodes", "qits"}; !slices.Equal(f.listed, want) {
		t.Fatalf("asked for %v, want %v", f.listed, want)
	}
}

func TestPinsRefuseWhenReleaseDoesNotAnswer(t *testing.T) {
	svc, _ := foldService(t, &fakeFolds{listErr: errors.New("qits-release answered 502")})
	assertRefused(t, svc, inventory.ErrReleaseUnanswered, "project qits", "qits-release answered 502")
}

func TestPinsRefuseWhenAnOpenFoldCannotBeRead(t *testing.T) {
	f := &fakeFolds{held: map[string]string{"good": "1.0", "bad": "panic"},
		lists: [][]inventory.ReleaseRequest{{request("1", "FOLDED", "good"), request("2", "READY", "gone"), request("3", "READY", "bad"),
			{QualifiedID: "prov-rr-4", State: "READY", MergedSha: "good"}}}}
	svc, _ := foldService(t, f)
	assertRefused(t, svc, inventory.ErrFoldUnread, "prov-rr-2 (prov at gone: githost answered 404)",
		"prov-rr-3 (prov at bad: a manifest broke the parser", "prov-rr-4", "names no repository")
	if _, err := svc.Pins(context.Background()); strings.Contains(err.Error(), "prov-rr-1") {
		t.Errorf("the readable fold is named: %v", err)
	}

	// The failure is not remembered: the next answer reads it again.
	f.held["gone"], f.held["bad"] = "2.0", "3.0"
	f.lists = [][]inventory.ReleaseRequest{{request("2", "READY", "gone")}}
	assertPins(t, svc, foldLine("2.0", "prov-rr-2"))
}

func TestAFoldThatIsGoneBecauseItsRequestMovedOnIsNoRefusal(t *testing.T) {
	first := []inventory.ReleaseRequest{request("1", "FOLDED", "gone-1"), request("2", "FOLDED", "gone-2"), request("3", "FOLDED", "here")}
	second := []inventory.ReleaseRequest{request("1", "WITHDRAWN", "gone-1"), request("2", "FOLDED", "again"), request("3", "FOLDED", "here")}
	f := &fakeFolds{held: map[string]string{"again": "2.1", "here": "3.0"}, lists: [][]inventory.ReleaseRequest{first, second}}
	svc, _ := foldService(t, f)
	assertPins(t, svc, foldLine("2.1", "prov-rr-2"), foldLine("3.0", "prov-rr-3"))
}

func TestAFoldIsReadOnceWhileARequestNamesIt(t *testing.T) {
	one := []inventory.ReleaseRequest{request("1", "FOLDED", "here"), request("2", "FOLDED", "here")}
	f := &fakeFolds{held: map[string]string{"here": "1.0"}, lists: [][]inventory.ReleaseRequest{one}}
	svc, _ := foldService(t, f)
	want := []string{foldLine("1.0", "prov-rr-1"), foldLine("1.0", "prov-rr-2")}
	assertPins(t, svc, want...)
	assertPins(t, svc, want...)
	if images, err := svc.Images(context.Background()); err != nil || len(images) != 2 || images[1].Name != "hub/library/redis" {
		t.Fatalf("images %v, %v", images, err)
	}
	if !slices.Equal(f.reads, []string{"qits/prov@here"}) {
		t.Fatalf("reads = %v, want one", f.reads)
	}
	// Nobody asks for it, so it is dropped, and read again when somebody does.
	f.lists = [][]inventory.ReleaseRequest{{}, one}
	assertPins(t, svc)
	assertPins(t, svc, want...)
	if len(f.reads) != 2 {
		t.Fatalf("reads = %v, want the dropped fold read again", f.reads)
	}
}

// A read that takes longer than an answer waits goes on, and the next answer has it.
func TestASlowFoldIsRefusedAndThereForTheNextAnswer(t *testing.T) {
	f := &fakeFolds{held: map[string]string{"slow": "1.0"}, hold: make(chan struct{}),
		lists: [][]inventory.ReleaseRequest{{request("1", "FOLDED", "slow")}}}
	svc, _ := foldService(t, f)
	svc.Folds.Wait = 20 * time.Millisecond
	assertRefused(t, svc, inventory.ErrFoldUnread, "prov-rr-1", "still being read")

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.Pins(gone); !errors.Is(err, context.Canceled) {
		t.Fatalf("the caller went away: %v", err)
	}

	close(f.hold)
	svc.Folds.Wait = 0
	assertPins(t, svc, foldLine("1.0", "prov-rr-1"))
	if len(f.reads) != 1 {
		t.Fatalf("reads = %v, want the one that was begun first", f.reads)
	}
}
