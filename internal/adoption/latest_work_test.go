package adoption_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// countingDB counts the statements by the name of their query, and calls before, when
// set, ahead of each.
type countingDB struct {
	store.DBTX
	before func(query string)
	mu     sync.Mutex
	ran    map[string]int
}

func (c *countingDB) count(sql string) {
	name := strings.Fields(sql)[2]
	c.mu.Lock()
	c.ran[name]++
	c.mu.Unlock()
	if c.before != nil {
		c.before(name)
	}
}

func (c *countingDB) Query(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error) {
	c.count(sql)
	return c.DBTX.Query(ctx, sql, args...)
}

func (c *countingDB) QueryRow(ctx context.Context, sql string, args ...interface{}) pgx.Row {
	c.count(sql)
	return c.DBTX.QueryRow(ctx, sql, args...)
}

// qits-4801: the evidence is asked for once per depth, for all libraries, adopters and
// coordinates together, and each repository's history is read once. One query per
// library, adopter and coordinate took 16 s on the live estate.
func TestLatestAsksForADepthAtOnce(t *testing.T) {
	e := aJNew(t)
	const libs, coords, users = 3, 4, 5
	for l := 0; l < libs; l++ {
		lib := fmt.Sprintf("lib-%d", l)
		e.repo(lib, "LIBRARY", "qits")
		for c := 0; c < coords; c++ {
			e.artifact(lib, "npm", fmt.Sprintf("@qits/%s-%d", lib, c), "2026.905.1", 50, "INGESTED")
		}
	}
	for u := 0; u < users; u++ {
		// Every mid uses every library, and one app uses each mid.
		mid, app := fmt.Sprintf("mid-%d", u), fmt.Sprintf("app-%d", u)
		e.repo(mid, "SERVICE", "qits")
		e.repo(app, "SERVICE", "qits")
		midRelease, _ := e.release(mid, "2026.906.1", 40)
		e.artifact(mid, "npm", "@qits/"+mid, "2026.906.1", 40, "INGESTED")
		for l := 0; l < libs; l++ {
			for c := 0; c < coords; c++ {
				name := fmt.Sprintf("@qits/lib-%d-%d", l, c)
				e.pin(mid, "npm", name)
				e.releasePin(midRelease, "npm", name, "2026.905.1")
			}
		}
		appRelease, _ := e.release(app, "2026.907.1", 30)
		e.pin(app, "npm", "@qits/"+mid)
		e.releasePin(appRelease, "npm", "@qits/"+mid, "2026.906.1")
	}
	if err := e.q.RefreshDependencyEdges(context.Background()); err != nil {
		t.Fatal(err)
	}

	counted := &countingDB{DBTX: e.db, ran: map[string]int{}}
	q := store.New(counted)
	latest, err := adoption.Service{Q: q, Graph: graph.Service{Q: q}}.Latest(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(latest.Repositories) != libs {
		t.Fatalf("latest = %+v", latest)
	}
	for _, r := range latest.Repositories {
		if r.Adopters != 2*users || r.Adopted != 2*users {
			t.Errorf("%s: %d of %d adopted, want all %d", r.Repository, r.Adopted, r.Adopters, 2*users)
		}
	}
	const depths, repositories = 2, libs + 2*users
	for query, most := range map[string]int{
		"EarliestSbomAdoptions":              depths,
		"EarliestReleasePinAdoptions":        depths,
		"EarliestGitlinkAdoptions":           depths,
		"ListRepositorySpellings":            repositories,
		"ListArtifactsByRepositorySpellings": repositories,
		"ListRepositories":                   1,
	} {
		if n := counted.ran[query]; n == 0 || n > most {
			t.Errorf("%s ran %d times, want 1 to %d", query, n, most)
		}
	}
}

// Callers that all find the answer stale do not each compute it: one does, and the
// others wait and read what it stored.
func TestLatestIsComputedOnceForManyCallers(t *testing.T) {
	w := seedWorld(t)
	const callers = 4
	var stale sync.WaitGroup
	stale.Add(callers)
	var mu sync.Mutex
	reads := 0
	counted := &countingDB{DBTX: w.pool, ran: map[string]int{}, before: func(query string) {
		switch query {
		case "GetLatestAdoption":
			mu.Lock()
			if reads++; reads <= callers {
				stale.Done()
			}
			mu.Unlock()
		case "ListLibraryNewestReleases":
			stale.Wait() // the computation starts when every caller has looked
		}
	}}
	svc := w.service(counted, true)
	svc.Computing = make(chan struct{}, 1)

	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := svc.Latest(context.Background(), "qits")
			if err != nil || len(got.Repositories) != 1 {
				t.Errorf("latest = %+v err=%v", got, err)
			}
		}()
	}
	wg.Wait()
	if n := counted.ran["ListLibraryNewestReleases"]; n != 1 {
		t.Errorf("computed %d times for %d callers at once, want once", n, callers)
	}

	// A caller that gives up while another computes does not wait for it.
	if err := svc.MarkStale(context.Background()); err != nil {
		t.Fatal(err)
	}
	svc.Computing <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	counted.before = func(query string) {
		if query == "GetLatestAdoption" {
			cancel()
		}
	}
	if _, err := svc.Latest(ctx, "qits"); err == nil {
		t.Error("a cancelled caller got an answer while another computes")
	}
}
