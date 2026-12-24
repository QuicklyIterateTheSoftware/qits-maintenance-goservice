package scan_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/ids"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// The gitlink latest written at scan time (qits-4320), ported from the retired
// Java ScmEventListenerTest main-push scenarios and MainHeadLatestTest. Java
// also wrote the row on the main push itself, ahead of its scan debounce; the
// Go scan has no debounce, since every main push requests its own scan, so
// the scan is the one writer and these scenarios run as scans.

// estateTree is one commit's tree: its files and its gitlinks (path -> sha).
type estateTree struct {
	files    map[string]string
	gitlinks map[string]string
}

// estateHost is a githost holding several repositories, each with a main head
// and trees by commit. It counts tree reads, and a tree can be made to fail.
type estateHost struct {
	mu       sync.Mutex
	heads    map[string]string                // repo -> main head
	trees    map[string]map[string]estateTree // repo -> sha -> tree
	treeErr  map[string]error                 // repo@sha -> error
	contains map[string]bool                  // commit -> answer; a missing commit errors
	asked    []string                         // contains questions against the branch, "repoID commit in"
	reads    map[string]int                   // repo@sha -> tree reads
}

func newEstateHost() *estateHost {
	return &estateHost{
		heads: map[string]string{}, trees: map[string]map[string]estateTree{},
		treeErr: map[string]error{}, contains: map[string]bool{}, reads: map[string]int{},
	}
}

func (e *estateHost) commit(repo, sha string, tree estateTree) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.trees[repo] == nil {
		e.trees[repo] = map[string]estateTree{}
	}
	e.trees[repo][sha] = tree
}

func (e *estateHost) head(repo, sha string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.heads[repo] = sha
	if e.trees[repo] == nil {
		e.trees[repo] = map[string]estateTree{}
	}
	if _, ok := e.trees[repo][sha]; !ok {
		e.trees[repo][sha] = estateTree{}
	}
}

func (e *estateHost) treeReads(repo, sha string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reads[repo+"@"+sha]
}

func (e *estateHost) HeadSha(_ context.Context, _, repo, _ string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if sha, ok := e.heads[repo]; ok {
		return sha, nil
	}
	return "", errors.New("no such repository " + repo)
}

func (e *estateHost) ListTree(_ context.Context, _, repo, ref string) ([]scan.TreeEntry, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reads[repo+"@"+ref]++
	if err := e.treeErr[repo+"@"+ref]; err != nil {
		return nil, err
	}
	tree, ok := e.trees[repo][ref]
	if !ok {
		return nil, fmt.Errorf("githost tree at %s answered 404: %w", ref, scan.ErrNotHeld)
	}
	var out []scan.TreeEntry
	for p := range tree.files {
		out = append(out, scan.TreeEntry{Path: p, Type: "blob"})
	}
	for p, sha := range tree.gitlinks {
		out = append(out, scan.TreeEntry{Path: p, Type: "commit", Sha: sha})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (e *estateHost) ReadBlob(_ context.Context, _, repo, ref, p string) (string, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.trees[repo][ref].files[p]
	return c, ok, nil
}

func (e *estateHost) Contains(_ context.Context, project, repo, commit, in string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if in == "main" {
		// markReleasesOnMain asks against the head sha; only the
		// gitlink latest's stale-head check asks against the branch.
		e.asked = append(e.asked, project+"/"+repo+" "+commit+" "+in)
	}
	if ok, exists := e.contains[commit]; exists {
		return ok, nil
	}
	return false, errors.New("contains failed")
}

const (
	glFrontend   = "qits-x-frontend"
	glFinalized  = "2026.1219.150044"
	glFinalSha   = "8965582c00000000000000000000000000000000"
	glNewer      = "2026.1219.202704"
	glNewerSha   = "21b42d4a00000000000000000000000000000000"
	glUnfinished = "2026.1220.100000"
	glUnfinSha   = "eeeeeeee00000000000000000000000000000000"
)

func released(t *testing.T, pool *db.Pool, repo, ver, sha string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main)
		VALUES ($1, $2, $3, $4, $5, false)`, ids.New(), repo, ver, sha, time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
}

func gitlinkLatest(t *testing.T, pool *db.Pool, repo string) (latest, sha string) {
	t.Helper()
	var l, src *string
	err := pool.QueryRow(context.Background(),
		`SELECT latest, source_url FROM mt_latest WHERE ecosystem = 'gitlink' AND name = $1`, repo).Scan(&l, &src)
	if err != nil {
		return "", ""
	}
	if l != nil {
		latest = *l
	}
	if src != nil {
		sha, _ = pending.ReadGitlinkSha(*src)
	}
	return latest, sha
}

func setGitlinkLatest(t *testing.T, pool *db.Pool, repo, ver, sha string) {
	t.Helper()
	if err := store.New(pool).UpsertLatest(context.Background(), store.UpsertLatestParams{
		ID: ids.New().String(), Ecosystem: "gitlink", Name: repo, Latest: &ver, CheckedAt: time.Now(),
		SourceUrl: dJPtr(pending.FormatGitlinkSha(sha)),
	}); err != nil {
		t.Fatal(err)
	}
}

func scanEstate(t *testing.T, pool *db.Pool, host *estateHost, names ...string) {
	t.Helper()
	if _, err := svcFor(pool, host, listed(names...)...).Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
}

// AC 1: Java aMainPushMovesTheGitlinkLatestToTheReleaseMainsHeadCarriesAndReplans.
func TestGitlinkLatest_AScanAtMainSetsItToTheReleaseTheHeadCarries(t *testing.T) {
	pool := testkit.OpenDB(t)
	released(t, pool, glFrontend, glFinalized, glFinalSha)
	released(t, pool, glFrontend, glUnfinished, glUnfinSha)
	host := newEstateHost()
	host.head(glFrontend, glFinalSha)

	scanEstate(t, pool, host, glFrontend)

	if v, sha := gitlinkLatest(t, pool, glFrontend); v != glFinalized || sha != glFinalSha {
		t.Fatalf("latest = %q at %q, want the release main carries %q at %q, not the newest one cut", v, sha, glFinalized, glFinalSha)
	}
	if len(host.asked) != 0 {
		t.Fatalf("a first write asks no containment, asked %v", host.asked)
	}
}

// AC 2: Java aMainHeadThatCarriesNoKnownReleaseLeavesTheGitlinkLatestUnchanged.
func TestGitlinkLatest_AHeadCarryingNoReleaseLeavesTheRow(t *testing.T) {
	pool := testkit.OpenDB(t)
	released(t, pool, glFrontend, glFinalized, glFinalSha)
	host := newEstateHost()
	host.head(glFrontend, glFinalSha)
	scanEstate(t, pool, host, glFrontend)

	host.head(glFrontend, "dddddddddddddddddddddddddddddddddddddddd")
	scanEstate(t, pool, host, glFrontend)

	if v, sha := gitlinkLatest(t, pool, glFrontend); v != glFinalized || sha != glFinalSha {
		t.Fatalf("latest = %q at %q, want it left at %q at %q", v, sha, glFinalized, glFinalSha)
	}
}

func TestGitlinkLatest_AHeadCarryingNoReleaseWritesNoRow(t *testing.T) {
	pool := testkit.OpenDB(t)
	host := newEstateHost()
	host.head(glFrontend, glFinalSha)

	scanEstate(t, pool, host, glFrontend)

	if v, _ := gitlinkLatest(t, pool, glFrontend); v != "" {
		t.Fatalf("latest = %q, want no row: a version is never invented for an untagged commit", v)
	}
}

// Java aSecondPushAtTheSameHeadLeavesRowUnchanged.
func TestGitlinkLatest_TheSameHeadAgainLeavesTheRowUnchanged(t *testing.T) {
	pool := testkit.OpenDB(t)
	released(t, pool, glFrontend, glFinalized, glFinalSha)
	host := newEstateHost()
	host.head(glFrontend, glFinalSha)
	scanEstate(t, pool, host, glFrontend)
	var before time.Time
	_ = pool.QueryRow(context.Background(), `SELECT checked_at FROM mt_latest WHERE ecosystem = 'gitlink' AND name = $1`, glFrontend).Scan(&before)
	if _, err := pool.Exec(context.Background(), `UPDATE mt_latest SET checked_at = $1 WHERE ecosystem = 'gitlink'`, before.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	scanEstate(t, pool, host, glFrontend)

	var after time.Time
	_ = pool.QueryRow(context.Background(), `SELECT checked_at FROM mt_latest WHERE ecosystem = 'gitlink' AND name = $1`, glFrontend).Scan(&after)
	if !after.Equal(before.Add(-time.Hour)) {
		t.Fatalf("checked_at = %v, want the row untouched (%v)", after, before.Add(-time.Hour))
	}
	if v, _ := gitlinkLatest(t, pool, glFrontend); v != glFinalized {
		t.Fatalf("latest = %q, want %q", v, glFinalized)
	}
}

func TestGitlinkLatest_AForwardMoveOverwritesWithoutAsking(t *testing.T) {
	pool := testkit.OpenDB(t)
	released(t, pool, glFrontend, glFinalized, glFinalSha)
	released(t, pool, glFrontend, glNewer, glNewerSha)
	setGitlinkLatest(t, pool, glFrontend, glFinalized, glFinalSha)
	host := newEstateHost()
	host.head(glFrontend, glNewerSha)

	scanEstate(t, pool, host, glFrontend)

	if v, sha := gitlinkLatest(t, pool, glFrontend); v != glNewer || sha != glNewerSha {
		t.Fatalf("latest = %q at %q, want %q at %q", v, sha, glNewer, glNewerSha)
	}
	if len(host.asked) != 0 {
		t.Fatalf("a forward move asks no containment, asked %v", host.asked)
	}
}

// AC 3: Java MainHeadLatestTest, qits-1823 stale head.
func TestGitlinkLatest_AnOlderHeadKeepsTheRowMainContains(t *testing.T) {
	pool := testkit.OpenDB(t)
	released(t, pool, glFrontend, glFinalized, glFinalSha)
	released(t, pool, glFrontend, glNewer, glNewerSha)
	setGitlinkLatest(t, pool, glFrontend, glNewer, glNewerSha)
	host := newEstateHost()
	host.head(glFrontend, glFinalSha)
	host.contains[glNewerSha] = true

	scanEstate(t, pool, host, glFrontend)

	if v, sha := gitlinkLatest(t, pool, glFrontend); v != glNewer || sha != glNewerSha {
		t.Fatalf("latest = %q at %q, want it kept at %q: the head read was stale", v, sha, glNewer)
	}
	want := []string{"qits/" + glFrontend + " " + glNewerSha + " main"}
	if fmt.Sprint(host.asked) != fmt.Sprint(want) {
		t.Fatalf("asked %v, want %v: the branch by name, not the head just read", host.asked, want)
	}
}

// AC 4: the rr-137 repair, a row naming a release main never received.
func TestGitlinkLatest_AnOlderHeadOverwritesARowMainDoesNotContain(t *testing.T) {
	pool := testkit.OpenDB(t)
	released(t, pool, glFrontend, glFinalized, glFinalSha)
	released(t, pool, glFrontend, glUnfinished, glUnfinSha)
	setGitlinkLatest(t, pool, glFrontend, glUnfinished, glUnfinSha)
	host := newEstateHost()
	host.head(glFrontend, glFinalSha)
	host.contains[glUnfinSha] = false

	scanEstate(t, pool, host, glFrontend)

	if v, sha := gitlinkLatest(t, pool, glFrontend); v != glFinalized || sha != glFinalSha {
		t.Fatalf("latest = %q at %q, want it moved back to %q at %q", v, sha, glFinalized, glFinalSha)
	}
}

func TestGitlinkLatest_AnOlderHeadKeepsTheRowWhenContainmentCannotBeRead(t *testing.T) {
	pool := testkit.OpenDB(t)
	released(t, pool, glFrontend, glFinalized, glFinalSha)
	released(t, pool, glFrontend, glNewer, glNewerSha)
	setGitlinkLatest(t, pool, glFrontend, glNewer, glNewerSha)
	host := newEstateHost()
	host.head(glFrontend, glFinalSha) // contains has no answer: it errors

	scanEstate(t, pool, host, glFrontend)

	if v, _ := gitlinkLatest(t, pool, glFrontend); v != glNewer {
		t.Fatalf("latest = %q, want it kept at %q until a read can decide", v, glNewer)
	}
	if len(host.asked) != 1 {
		t.Fatalf("asked %v, want one containment question", host.asked)
	}
}

func TestGitlinkLatest_AnOlderHeadIsAskedAboutByNameAndNoAnswerKeepsTheRow(t *testing.T) {
	pool := testkit.OpenDB(t)
	released(t, pool, glFrontend, glFinalized, glFinalSha)
	released(t, pool, glFrontend, glNewer, glNewerSha)
	setGitlinkLatest(t, pool, glFrontend, glNewer, glNewerSha)
	host := newEstateHost()
	host.head(glFrontend, glFinalSha)
	entry := listed(glFrontend)
	entry[0].CatalogID = ""

	if _, err := svcFor(pool, host, entry...).Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}

	if v, _ := gitlinkLatest(t, pool, glFrontend); v != glNewer {
		t.Fatalf("latest = %q, want it kept at %q", v, glNewer)
	}
	if want := []string{"qits/" + glFrontend + " " + glNewerSha + " main"}; !reflect.DeepEqual(host.asked, want) {
		t.Fatalf("asked %v, want %v", host.asked, want)
	}
}

func TestGitlinkLatest_TwoTagsOnOneCommitNameTheHigher(t *testing.T) {
	pool := testkit.OpenDB(t)
	released(t, pool, glFrontend, glNewer, glFinalSha)
	released(t, pool, glFrontend, glFinalized, glFinalSha)
	host := newEstateHost()
	host.head(glFrontend, glFinalSha)

	scanEstate(t, pool, host, glFrontend)

	if v, _ := gitlinkLatest(t, pool, glFrontend); v != glNewer {
		t.Fatalf("latest = %q, want the higher tag %q", v, glNewer)
	}
}

// AC 5: a gitlink pinned behind its submodule's gitlink latest is a pending
// bump to that version (the live qits-idp-goservice -> qits-idp-frontend case).
func TestGitlinkLatest_AGitlinkBehindItIsAPendingBumpToThatVersion(t *testing.T) {
	pool := testkit.OpenDB(t)
	released(t, pool, glFrontend, glFinalized, glFinalSha)
	released(t, pool, glFrontend, glNewer, glNewerSha)
	host := newEstateHost()
	host.head(glFrontend, glNewerSha)
	host.head("qits-x-service", "5e5e5e5e00000000000000000000000000000000")
	host.commit("qits-x-service", "5e5e5e5e00000000000000000000000000000000", estateTree{
		files:    map[string]string{".gitmodules": "[submodule \"" + glFrontend + "\"]\n\tpath = webui\n\turl = ../" + glFrontend + ".git\n"},
		gitlinks: map[string]string{"webui": glFinalSha},
	})

	scanEstate(t, pool, host, "qits-x-service", glFrontend)

	rows, err := store.New(pool).ListActionableBehindPins(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var offered []string
	for _, r := range rows {
		p := pending.Pin{Repository: r.Repository, Ecosystem: r.Ecosystem, Name: r.Name, Version: r.Version, Kind: r.Kind, Location: r.Location}
		row := pending.Latest{Ecosystem: r.Ecosystem, Name: r.Name, Latest: deref(r.Latest), SourceURL: deref(r.SourceUrl)}
		if to, ok := pending.NewerVersionFromRow(p, row); ok {
			offered = append(offered, r.Repository+" "+r.Name+" -> "+to)
		}
	}
	want := []string{"qits-x-service " + glFrontend + " -> " + glNewer}
	if fmt.Sprint(offered) != fmt.Sprint(want) {
		t.Fatalf("offered %v, want %v", offered, want)
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
