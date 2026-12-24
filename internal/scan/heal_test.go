package scan_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"sort"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/manifest"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// fakeRepo is a githost with one tree whose refs, tree and blobs can each fail.
type fakeRepo struct {
	shas     map[string]string // ref -> sha; a missing ref answers headErr
	headErr  error
	treeErr  error
	files    map[string]string
	gitlinks map[string]string // path -> sha
	blobErr  map[string]error
	contains map[string]bool // commit -> contained; a missing commit is an error
	refs     []string
	// held, when set, names the only revisions whose tree the host holds;
	// any other answers scan.ErrNotHeld, as githost's 404 does.
	held     map[string]bool
	treeRefs []string
}

func (f *fakeRepo) HeadSha(_ context.Context, _, _, ref string) (string, error) {
	f.refs = append(f.refs, ref)
	if sha, ok := f.shas[ref]; ok {
		return sha, nil
	}
	if f.headErr != nil {
		return "", f.headErr
	}
	return "", errors.New("no such ref " + ref)
}

func (f *fakeRepo) ListTree(_ context.Context, _, _, ref string) ([]scan.TreeEntry, error) {
	f.treeRefs = append(f.treeRefs, ref)
	if f.treeErr != nil {
		return nil, f.treeErr
	}
	if f.held != nil && !f.held[ref] {
		return nil, fmt.Errorf("githost tree at %s answered 404: %w", ref, scan.ErrNotHeld)
	}
	var out []scan.TreeEntry
	for p := range f.files {
		out = append(out, scan.TreeEntry{Path: p, Type: "blob"})
	}
	for p := range f.blobErr {
		if _, ok := f.files[p]; !ok {
			out = append(out, scan.TreeEntry{Path: p, Type: "blob"})
		}
	}
	for p, sha := range f.gitlinks {
		out = append(out, scan.TreeEntry{Path: p, Type: "commit", Sha: sha})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (f *fakeRepo) ReadBlob(_ context.Context, _, _, _, p string) (string, bool, error) {
	if err := f.blobErr[p]; err != nil {
		return "", false, err
	}
	c, ok := f.files[p]
	return c, ok, nil
}

func (f *fakeRepo) Contains(_ context.Context, _, _, commit, _ string) (bool, error) {
	if ok, exists := f.contains[commit]; exists {
		return ok, nil
	}
	return false, errors.New("contains failed")
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

var owned = manifest.OwnershipRules{
	MavenGroups:   []string{"eu.wohlben.qits"},
	NPMScopes:     []string{"@qits"},
	ImagePrefixes: []string{"qits/"},
	GoPrefixes:    []string{"qits.wohlben.eu"},
}

// estateFiles is a tree with one manifest of every kind the scan reads.
func estateFiles() map[string]string {
	return map[string]string{
		"pom.xml":               pom("<qits.lib.version>1.0.0</qits.lib.version>", `<dependency><groupId>eu.wohlben.qits</groupId><artifactId>qits-lib</artifactId><version>${qits.lib.version}</version></dependency>`),
		"a/pom.xml":             pom("", `<dependency><groupId>eu.wohlben.qits</groupId><artifactId>qits-other</artifactId><version>2.0.0</version></dependency>`),
		"web/package.json":      `{"dependencies":{"@qits/ui":"^3.0.0","left-pad":"1.3.0"}}`,
		"web/package-lock.json": `{"lockfileVersion":3,"packages":{"node_modules/@qits/ui":{"version":"3.1.0"},"node_modules/left-pad":{"version":"1.3.0"}}}`,
		"Dockerfile":            "FROM qits/base:2026.1.1\nFROM alpine:3.20\nFROM postgres:16\n",
		"go.mod":                "module qits.wohlben.eu/x\n\ngo 1.23\n\nrequire qits.wohlben.eu/qits-lib v1.2.3\n\nrequire (\n\tgithub.com/google/uuid v1.6.0\n\tgithub.com/x/y v0.1.0 // indirect\n)\n",
		".gitmodules":           "[submodule \"qits-sub\"]\n\tpath = sub\n\turl = ../qits-sub.git\n[submodule \"qits-gone\"]\n\tpath = gone\n\turl = ../qits-gone.git\n",
	}
}

type relPin struct{ eco, name, version string }

func releasePins(t *testing.T, pool *db.Pool, repo, ver string) (string, []relPin) {
	t.Helper()
	ctx := context.Background()
	var sha string
	if err := pool.QueryRow(ctx, `SELECT sha FROM mt_release WHERE repository = $1 AND version = $2`, repo, ver).Scan(&sha); err != nil {
		t.Fatalf("release %s %s: %v", repo, ver, err)
	}
	rows, err := pool.Query(ctx, `
		SELECT p.ecosystem, p.name, COALESCE(p.version, '') FROM mt_release_pin p JOIN mt_release r ON r.id = p.release_id
		 WHERE r.repository = $1 AND r.version = $2 ORDER BY 1, 2`, repo, ver)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []relPin
	for rows.Next() {
		var p relPin
		if err := rows.Scan(&p.eco, &p.name, &p.version); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return sha, out
}

func TestRecordReleaseStoresInternalAndDockerPins(t *testing.T) {
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	gh := &fakeRepo{
		shas:     map[string]string{"refs/tags/2026.1.2": "sha-release"},
		files:    estateFiles(),
		gitlinks: map[string]string{"sub": "sha-sub"},
	}
	svc := scan.Service{Q: q, GitHost: gh, Ownership: owned}
	if err := svc.RecordRelease(context.Background(), "qits", "qits-x-service", "2026.1.2"); err != nil {
		t.Fatal(err)
	}
	sha, pins := releasePins(t, pool, "qits-x-service", "2026.1.2")
	if sha != "sha-release" {
		t.Errorf("sha = %q", sha)
	}
	want := []relPin{
		{"docker", "alpine", "3.20"},
		{"docker", "postgres", "16"},
		{"docker", "qits/base", "2026.1.1"},
		{"gitlink", "qits-sub", "sha-sub"},
		{"go", "qits.wohlben.eu/qits-lib", "v1.2.3"},
		{"maven", "eu.wohlben.qits:qits-lib", "1.0.0"},
		{"maven", "eu.wohlben.qits:qits-other", "2.0.0"},
		{"npm", "@qits/ui", "3.1.0"},
	}
	if !reflect.DeepEqual(pins, want) {
		t.Errorf("release pins =\n%v\nwant\n%v", pins, want)
	}

	// A second record of the same tag replaces the pins rather than adding to them.
	gh.files = map[string]string{"go.mod": "module x\nrequire qits.wohlben.eu/qits-lib v1.2.4\n"}
	gh.gitlinks = nil
	if err := svc.RecordRelease(context.Background(), "qits", "qits-x-service", "2026.1.2"); err != nil {
		t.Fatal(err)
	}
	if _, pins := releasePins(t, pool, "qits-x-service", "2026.1.2"); !reflect.DeepEqual(pins, []relPin{{"go", "qits.wohlben.eu/qits-lib", "v1.2.4"}}) {
		t.Errorf("pins after re-record = %v", pins)
	}
}

func TestRecordReleaseFallsBackToTheBareTag(t *testing.T) {
	pool := testkit.OpenDB(t)
	gh := &fakeRepo{shas: map[string]string{"2026.1.3": "sha-bare"}}
	svc := scan.Service{Q: store.New(pool), GitHost: gh}
	if err := svc.RecordRelease(context.Background(), "qits", "qits-x-service", "2026.1.3"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"refs/tags/2026.1.3", "2026.1.3"}; !reflect.DeepEqual(gh.refs, want) {
		t.Errorf("refs asked = %v, want %v", gh.refs, want)
	}
	if sha, pins := releasePins(t, pool, "qits-x-service", "2026.1.3"); sha != "sha-bare" || len(pins) != 0 {
		t.Errorf("release = %q %v", sha, pins)
	}
}

func TestRecordReleaseFailures(t *testing.T) {
	ctx := context.Background()
	t.Run("unaddressable is a no-op", func(t *testing.T) {
		gh := &fakeRepo{}
		for _, args := range [][3]string{{"", "r", "v"}, {"p", "", "v"}, {"p", "r", ""}} {
			if err := (scan.Service{GitHost: gh}).RecordRelease(ctx, args[0], args[1], args[2]); err != nil {
				t.Errorf("%v: %v", args, err)
			}
		}
		if err := (scan.Service{}).RecordRelease(ctx, "p", "r", "v"); err != nil {
			t.Errorf("no githost: %v", err)
		}
		if len(gh.refs) != 0 {
			t.Errorf("githost asked %v", gh.refs)
		}
	})
	t.Run("no such tag", func(t *testing.T) {
		gh := &fakeRepo{headErr: errors.New("githost answered 404")}
		err := (scan.Service{GitHost: gh}).RecordRelease(ctx, "p", "r", "v")
		if err == nil || err.Error() != "githost answered 404" {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("tree unreadable", func(t *testing.T) {
		gh := &fakeRepo{shas: map[string]string{"refs/tags/v": "s"}, treeErr: errors.New("tree 500")}
		if err := (scan.Service{GitHost: gh}).RecordRelease(ctx, "p", "r", "v"); err == nil || err.Error() != "tree 500" {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("database down", func(t *testing.T) {
		pool := testkit.OpenDB(t)
		pool.Close()
		gh := &fakeRepo{shas: map[string]string{"refs/tags/v": "s"}}
		if err := (scan.Service{Q: store.New(pool), GitHost: gh}).RecordRelease(ctx, "p", "r", "v"); err == nil {
			t.Error("want an error from a closed pool")
		}
	})
}

func TestHealer(t *testing.T) {
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	var queued []func(context.Context)
	submit := func(_ string, fn func(context.Context)) { queued = append(queued, fn) }
	drain := func() {
		for len(queued) > 0 {
			fn := queued[0]
			queued = queued[1:]
			fn(context.Background())
		}
	}
	gh := &fakeRepo{shas: map[string]string{"refs/tags/1.0": "sha-1"}}
	h := scan.NewHealer(scan.Service{Q: q, GitHost: gh, Submit: submit, Log: quiet})

	if got := h.Request("", "qits-x", "1.0"); got.State != inventory.HealUnaddressable {
		t.Errorf("no project: %v", got)
	}
	if got := h.Request("qits", "qits-x", "1.0"); got.State != inventory.HealInFlight {
		t.Errorf("first: %v", got)
	}
	if got := h.Request("qits", "qits-x", "1.0"); got.State != inventory.HealInFlight || len(queued) != 1 {
		t.Errorf("while in flight: %v, %d queued (want one)", got, len(queued))
	}
	drain()
	if sha, _ := releasePins(t, pool, "qits-x", "1.0"); sha != "sha-1" {
		t.Errorf("healed sha = %q", sha)
	}
	// A heal that succeeded leaves nothing behind: a new request heals again.
	if got := h.Request("qits", "qits-x", "1.0"); got.State != inventory.HealInFlight || len(queued) != 1 {
		t.Errorf("after success: %v, %d queued", got, len(queued))
	}
	drain()

	// Without Submit nothing runs, and the key stays in flight.
	h3 := scan.NewHealer(scan.Service{Q: q, GitHost: gh})
	if got := h3.Request("qits", "qits-x", "1.0"); got.State != inventory.HealInFlight {
		t.Errorf("no submit: %v", got)
	}
	if got := h3.Request("qits", "qits-x", "1.0"); got.State != inventory.HealInFlight {
		t.Errorf("no submit, again: %v", got)
	}
}

// TestHealerRetriesAFailedHeal is qits-4325: a failed heal is asked again
// after 15 minutes, then every 6 hours, says when, and is forgotten once it
// succeeds.
func TestHealerRetriesAFailedHeal(t *testing.T) {
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	var queued []func(context.Context)
	submit := func(_ string, fn func(context.Context)) { queued = append(queued, fn) }
	drain := func() int {
		n := len(queued)
		for len(queued) > 0 {
			fn := queued[0]
			queued = queued[1:]
			fn(context.Background())
		}
		return n
	}
	t0 := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	now := t0
	gh := &fakeRepo{shas: map[string]string{}}
	newHealer := func(log bool) *scan.Healer {
		svc := scan.Service{Q: q, GitHost: gh, Submit: submit, Clock: func() time.Time { return now }}
		if log {
			svc.Log = quiet
		}
		return scan.NewHealer(svc)
	}
	failedUntil := func(h *scan.Healer, ver string, want time.Time) {
		t.Helper()
		got := h.Request("qits", "qits-x", ver)
		if got.State != inventory.HealFailed || !got.RetryAt.Equal(want) || len(queued) != 0 {
			t.Fatalf("at %s: %v, %d queued; want FAILED until %s and nothing queued", now, got, len(queued), want)
		}
	}
	askedAgain := func(h *scan.Healer, ver string) {
		t.Helper()
		if got := h.Request("qits", "qits-x", ver); got.State != inventory.HealInFlight || drain() != 1 {
			t.Fatalf("at %s: %v; want one heal queued again", now, got)
		}
	}

	for _, log := range []bool{true, false} {
		now = t0
		h := newHealer(log)
		ver := "2.0"
		if !log {
			ver = "3.0" // without a Log, the schedule is the same
		}
		if got := h.Request("qits", "qits-x", ver); got.State != inventory.HealInFlight || drain() != 1 {
			t.Fatalf("first: %v", got)
		}
		// The first failure is asked again after 15 minutes ...
		first := t0.Add(scan.FirstHealRetry)
		failedUntil(h, ver, first)
		now = first.Add(-time.Second)
		failedUntil(h, ver, first)
		now = first
		askedAgain(h, ver)
		// ... and every one after that after 6 hours.
		second := now.Add(scan.LaterHealRetry)
		failedUntil(h, ver, second)
		now = second.Add(-time.Minute)
		failedUntil(h, ver, second)
		now = second.Add(time.Minute) // a read late in the window still asks
		askedAgain(h, ver)
		third := now.Add(scan.LaterHealRetry)
		failedUntil(h, ver, third)

		// A heal that then succeeds is forgotten: recorded, and never FAILED again.
		gh.shas["refs/tags/"+ver] = "sha-" + ver
		now = third
		askedAgain(h, ver)
		if sha, _ := releasePins(t, pool, "qits-x", ver); sha != "sha-"+ver {
			t.Fatalf("healed sha = %q", sha)
		}
		if got := h.Request("qits", "qits-x", ver); got.State != inventory.HealInFlight || drain() != 1 {
			t.Fatalf("after success: %v", got)
		}
		// Should it fail again later, its schedule starts over at 15 minutes.
		delete(gh.shas, "refs/tags/"+ver)
		h.Request("qits", "qits-x", ver)
		drain()
		failedUntil(h, ver, now.Add(scan.FirstHealRetry))
	}

	// The waits are configurable.
	now = t0
	h := newHealer(true)
	h.FirstRetry, h.LaterRetry = time.Second, time.Minute
	h.Request("qits", "qits-x", "4.0")
	drain()
	failedUntil(h, "4.0", t0.Add(time.Second))
	now = t0.Add(time.Second)
	askedAgain(h, "4.0")
	failedUntil(h, "4.0", now.Add(time.Minute))
}
