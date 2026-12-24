package scan_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// Ported from the retired Java GitlinkNpmPinsTest (qits-740, qits-4320): the
// internal npm pins of a gitlinked submodule's lockfile, read at the gitlinked
// commit, are kept by the repository carrying the gitlink.

const (
	gnService   = "qits-x-service"
	gnFrontend  = "qits-x-frontend"
	gnPath      = "webui"
	gnHead      = "5e5e5e5e00000000000000000000000000000000"
	gnSha       = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	gnMovedSha  = "b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0"
	gnMovedHead = "6f6f6f6f00000000000000000000000000000000"
	gnInternal  = "@qits/x"
)

// serviceAt makes the carrying repository's main head gitlink the frontend at sha.
func serviceAt(host *estateHost, head, sha string) {
	host.head(gnService, head)
	host.commit(gnService, head, estateTree{
		files:    map[string]string{".gitmodules": "[submodule \"" + gnFrontend + "\"]\n\tpath = " + gnPath + "\n\turl = ../" + gnFrontend + ".git\n"},
		gitlinks: map[string]string{gnPath: sha},
	})
}

// frontendAt is the frontend's tree at sha: a package.json and the lock that resolves it.
func frontendAt(host *estateHost, sha, internalVersion string) {
	host.commit(gnFrontend, sha, estateTree{files: map[string]string{
		"package.json": `{"name":"front","dependencies":{"` + gnInternal + `":"^1.0.0","@angular/core":"^21.0.0"}}`,
		"package-lock.json": `{"lockfileVersion":3,"packages":{"":{"name":"front"},` +
			`"node_modules/` + gnInternal + `":{"version":"` + internalVersion + `"},` +
			`"node_modules/@angular/core":{"version":"21.0.4"}}}`,
	}})
}

func scanTheService(t *testing.T, pool *db.Pool, host *estateHost, catalogued ...string) {
	t.Helper()
	if _, err := svcFor(pool, host, listed(catalogued...)...).Request(context.Background(), "INTERNAL", gnService, "EVENT"); err != nil {
		t.Fatal(err)
	}
	if st := repoState(t, pool, gnService); st.status != "OK" {
		t.Fatalf("%s is %s (%s), want OK", gnService, st.status, st.message)
	}
}

// gitlinkRows is the keep-set's rows that came through a gitlink, as /pins serves them.
func gitlinkRows(t *testing.T, pool *db.Pool) []string {
	t.Helper()
	dto, err := inventory.Service{Q: store.New(pool)}.Pins(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, p := range dto.Pins {
		if p.Via != nil && strings.HasPrefix(*p.Via, "gitlink:") {
			out = append(out, fmt.Sprintf("%s %s %s %s %s %s", p.Ecosystem, p.Name, p.Version, p.Repository, p.ManifestPath, *p.Via))
		}
	}
	return out
}

// AC 6, 7: Java anInternalNpmPinOfTheGitlinkedLockIsKeptByTheRepositoryCarryingTheGitlink.
func TestGitlinkNpmPins_AnInternalPinOfTheGitlinkedLockIsKeptByTheCarryingRepository(t *testing.T) {
	pool := testkit.OpenDB(t)
	host := newEstateHost()
	serviceAt(host, gnHead, gnSha)
	frontendAt(host, gnSha, "1.2.3")

	scanTheService(t, pool, host, gnService, gnFrontend)

	want := []string{"npm " + gnInternal + " 1.2.3 " + gnService + " " + gnPath + "/package.json gitlink:" + gnPath + "@" + gnSha}
	if got := gitlinkRows(t, pool); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("gitlink rows = %v, want %v (the external @angular/core is not the GC's business)", got, want)
	}
	if own := strings1(t, pool, `SELECT name FROM mt_pin WHERE repository = $1 AND name = $2`, gnService, gnInternal); len(own) != 0 {
		t.Fatalf("a pin reached through a gitlink is not a line of the carrying repository's, got %v", own)
	}
	if cached := strings1(t, pool, `SELECT pins FROM mt_gitlink_tree WHERE submodule = $1 AND sha = $2`, gnFrontend, gnSha); len(cached) != 1 ||
		!strings.Contains(cached[0], `"manifestPath":"package.json"`) || !strings.Contains(cached[0], "@angular/core") {
		t.Fatalf("mt_gitlink_tree = %v, want the tree's npm pins cached", cached)
	}
}

// AC 8: Java anUnmovedGitlinkIsNotReadAgain.
func TestGitlinkNpmPins_AnUnmovedGitlinkIsNotReadAgain(t *testing.T) {
	pool := testkit.OpenDB(t)
	host := newEstateHost()
	serviceAt(host, gnHead, gnSha)
	frontendAt(host, gnSha, "1.2.3")
	scanTheService(t, pool, host, gnService, gnFrontend)
	if n := host.treeReads(gnFrontend, gnSha); n != 1 {
		t.Fatalf("the first scan read the frontend's tree %d times, want 1", n)
	}

	scanTheService(t, pool, host, gnService, gnFrontend)

	if n := host.treeReads(gnFrontend, gnSha); n != 1 {
		t.Fatalf("an unmoved gitlink's tree was read %d times, want it read once", n)
	}
	if got := gitlinkRows(t, pool); len(got) != 1 {
		t.Fatalf("gitlink rows = %v, want the row still served", got)
	}
}

// AC 9: Java anUnreadableTreeKeepsTheRowsTheGitlinkReachedBefore.
func TestGitlinkNpmPins_AnUnreadableTreeKeepsTheRowsTheGitlinkReachedBefore(t *testing.T) {
	pool := testkit.OpenDB(t)
	host := newEstateHost()
	serviceAt(host, gnHead, gnSha)
	frontendAt(host, gnSha, "1.2.3")
	scanTheService(t, pool, host, gnService, gnFrontend)

	serviceAt(host, gnMovedHead, gnMovedSha)
	host.treeErr[gnFrontend+"@"+gnMovedSha] = errors.New("connection refused")
	scanTheService(t, pool, host, gnService, gnFrontend)

	want := []string{"npm " + gnInternal + " 1.2.3 " + gnService + " " + gnPath + "/package.json gitlink:" + gnPath + "@" + gnSha}
	if got := gitlinkRows(t, pool); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("gitlink rows = %v, want the rows read before kept: %v", got, want)
	}
	if v := strings1(t, pool, `SELECT version FROM mt_pin WHERE repository = $1 AND ecosystem = 'gitlink'`, gnService); fmt.Sprint(v) != fmt.Sprint([]string{gnMovedSha}) {
		t.Fatalf("gitlink pin = %v, want it moved to %s: only the rows read through it are kept", v, gnMovedSha)
	}
	if cached := strings1(t, pool, `SELECT pins FROM mt_gitlink_tree WHERE sha = $1`, gnMovedSha); len(cached) != 0 {
		t.Fatalf("an unreadable tree was cached: %v", cached)
	}

	// ...and once the tree answers, the moved commit's lock replaces them.
	delete(host.treeErr, gnFrontend+"@"+gnMovedSha)
	frontendAt(host, gnMovedSha, "1.4.0")
	scanTheService(t, pool, host, gnService, gnFrontend)

	want = []string{"npm " + gnInternal + " 1.4.0 " + gnService + " " + gnPath + "/package.json gitlink:" + gnPath + "@" + gnMovedSha}
	if got := gitlinkRows(t, pool); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("gitlink rows = %v, want %v", got, want)
	}
}

// AC 9: Java anUnreadableTreeIsAskedAgainNextScan.
func TestGitlinkNpmPins_AnUnreadableTreeIsAskedAgainNextScan(t *testing.T) {
	pool := testkit.OpenDB(t)
	host := newEstateHost()
	serviceAt(host, gnHead, gnSha)
	host.treeErr[gnFrontend+"@"+gnSha] = errors.New("connection refused")
	scanTheService(t, pool, host, gnService, gnFrontend)
	if got := gitlinkRows(t, pool); len(got) != 0 {
		t.Fatalf("gitlink rows = %v, want none", got)
	}

	delete(host.treeErr, gnFrontend+"@"+gnSha)
	frontendAt(host, gnSha, "1.2.3")
	scanTheService(t, pool, host, gnService, gnFrontend)

	if got := gitlinkRows(t, pool); len(got) != 1 {
		t.Fatalf("gitlink rows = %v, want the tree asked again and its row served", got)
	}
	if n := host.treeReads(gnFrontend, gnSha); n != 2 {
		t.Fatalf("the tree was read %d times, want 2", n)
	}
}

func TestGitlinkNpmPins_AnEmptyTreeIsCachedToo(t *testing.T) {
	pool := testkit.OpenDB(t)
	host := newEstateHost()
	serviceAt(host, gnHead, gnSha)
	host.commit(gnFrontend, gnSha, estateTree{})
	scanTheService(t, pool, host, gnService, gnFrontend)
	scanTheService(t, pool, host, gnService, gnFrontend)

	if n := host.treeReads(gnFrontend, gnSha); n != 1 {
		t.Fatalf("an empty tree was read %d times, want it cached after one", n)
	}
	if cached := strings1(t, pool, `SELECT pins FROM mt_gitlink_tree WHERE submodule = $1`, gnFrontend); fmt.Sprint(cached) != "[[]]" {
		t.Fatalf("mt_gitlink_tree = %v, want one empty list", cached)
	}
}

func TestGitlinkNpmPins_AnUncataloguedSubmoduleIsSkipped(t *testing.T) {
	pool := testkit.OpenDB(t)
	host := newEstateHost()
	serviceAt(host, gnHead, gnSha)
	frontendAt(host, gnSha, "1.2.3")

	scanTheService(t, pool, host, gnService)

	if got := gitlinkRows(t, pool); len(got) != 0 {
		t.Fatalf("gitlink rows = %v, want none for a submodule the catalog does not list", got)
	}
	if n := host.treeReads(gnFrontend, gnSha); n != 0 {
		t.Fatalf("an uncatalogued submodule's tree was read %d times", n)
	}
}

func TestGitlinkNpmPins_TheSubmodulesOwnIgnoreIsHonoured(t *testing.T) {
	pool := testkit.OpenDB(t)
	host := newEstateHost()
	serviceAt(host, gnHead, gnSha)
	frontendAt(host, gnSha, "1.2.3")
	host.trees[gnFrontend][gnSha].files[".config/qits/maintenance.yml"] = "ignore: [npm]\n"

	scanTheService(t, pool, host, gnService, gnFrontend)

	if got := gitlinkRows(t, pool); len(got) != 0 {
		t.Fatalf("gitlink rows = %v, want none: the submodule ignores npm", got)
	}
}

func TestGitlinkNpmPins_AnArchivedRepositoryLosesItsRows(t *testing.T) {
	pool := testkit.OpenDB(t)
	host := newEstateHost()
	serviceAt(host, gnHead, gnSha)
	frontendAt(host, gnSha, "1.2.3")
	scanTheService(t, pool, host, gnService, gnFrontend)

	entries := listed(gnService, gnFrontend)
	entries[0].Archived = true
	if _, err := svcFor(pool, host, entries...).Request(context.Background(), "INTERNAL", gnService, "EVENT"); err != nil {
		t.Fatal(err)
	}

	if n := strings1(t, pool, `SELECT id::text FROM mt_gitlink_pin WHERE repository = $1`, gnService); len(n) != 0 {
		t.Fatalf("an archived repository kept %d gitlinked npm pins", len(n))
	}
}

// A gitlink names a repository of its own project; another project's of the
// same name is read only where it is the only one. A catalog that does not tell
// which is meant keeps the rows the gitlink reached before.
func TestGitlinkNpmPins_ASubmoduleNameThatSeveralProjectsHave(t *testing.T) {
	service, own := inProject(gnService, "one"), inProject(gnFrontend, "one")
	two, three := inProject(gnFrontend, "two"), inProject(gnFrontend, "three")
	nameless := inProject("", "one")
	for name, tc := range map[string]struct {
		entries []scan.CatalogEntry
		read    string // the project the submodule's tree is read under
	}{
		"its own project's, listed first": {[]scan.CatalogEntry{service, own, two}, "one"},
		"its own project's, listed last":  {[]scan.CatalogEntry{service, two, own}, "one"},
		"the only other project's":        {[]scan.CatalogEntry{service, two}, "two"},
		"two other projects'":             {[]scan.CatalogEntry{service, two, three}, ""},
		"one listed without a name":       {[]scan.CatalogEntry{service, nameless}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			host := newEstateHost()
			serviceAt(host, gnHead, gnSha)
			frontendAt(host, gnSha, "1.2.3")
			frontendAt(host, gnMovedSha, "1.3.0")
			run := func(entries []scan.CatalogEntry) *projectHost {
				gh := &projectHost{estateHost: host, project: map[string]string{}}
				svc := svcFor(pool, gh, entries...)
				svc.Projects = projects{"one": "p-1", "two": "p-2", "three": "p-3"}
				if _, err := svc.Request(context.Background(), "INTERNAL", gnService, "EVENT"); err != nil {
					t.Fatal(err)
				}
				return gh
			}
			run([]scan.CatalogEntry{service, own})
			before := gitlinkRows(t, pool)

			serviceAt(host, gnMovedHead, gnMovedSha)
			gh := run(tc.entries)
			after := gitlinkRows(t, pool)
			if got := gh.project[gnFrontend]; got != tc.read {
				t.Errorf("the submodule was read under %q, want %q", got, tc.read)
			}
			if len(before) != 1 || len(after) != 1 || (tc.read == "") != (before[0] == after[0]) {
				t.Errorf("rows %v, then %v", before, after)
			}
		})
	}
}

// projectHost is an estateHost that notes the project each tree is read under.
type projectHost struct {
	*estateHost
	project map[string]string
}

func (p *projectHost) ListTree(ctx context.Context, project, repo, ref string) ([]scan.TreeEntry, error) {
	p.project[repo] = project
	return p.estateHost.ListTree(ctx, project, repo, ref)
}
