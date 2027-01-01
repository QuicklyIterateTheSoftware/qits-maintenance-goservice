package bump_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

func project(id string) repoOpt { return func(p *store.UpsertRepositoryParams) { p.Project = &id } }

// lookup answers the slugs of the projects a slug or name means; nil fails.
type lookup map[string][]string

func (l lookup) ProjectSlugs(_ context.Context, wanted string) ([]string, error) {
	if l == nil {
		return nil, errors.New("qits-projects answered 503")
	}
	return l[wanted], nil
}

// The filters narrow the lists and their counts; what the dispatcher decides
// stays platform-wide (qits-4479).
func TestStandingOf(t *testing.T) {
	ctx := context.Background()
	e := newEstate(t)
	for _, r := range []struct{ name, project string }{{"a-one", "id-a"}, {"a-two", "id-a"}, {"b-one", "beta"}, {"a-refused", "id-a"}} {
		e.repo(r.name, catalog("cat-"+r.name), project(r.project))
		e.behind(r.name, "eu.wohlben.qits:lib")
	}
	e.repo("a-current", catalog("cat-a-current"), project("id-a"))
	e.repo("a-former", catalog("cat-a-one"), project("id-a"), status("ABSENT"))
	rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REFUSED"}, askAns: bump.RequestOutcome{Outcome: "REQUESTED"}, listings: map[string]bump.RequestListing{
		"cat-a-one":     {Readable: true},
		"cat-a-two":     {Readable: true, Requests: []bump.ListedRequest{{ID: "r", Open: true}}},
		"cat-b-one":     {Readable: true},
		"cat-a-refused": {Readable: true},
	}}
	now := noon
	d := newDispatcher(e, rel, roomMB(4000), &now)
	// Room for one bump and one refusal: the first candidate by name is refused.
	if _, err := e.pool.Exec(ctx, `UPDATE mt_repository SET owed_since = '2026-01-01T00:00:00Z' WHERE name = 'a-refused'`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	d.CIRoom = roomMB(16000)
	d.Projects = lookup{"Project A": {"alpha"}}
	if err := e.q.UpsertProjects(ctx, store.UpsertProjectsParams{Ids: []string{"id-a", "beta"}, Slugs: []string{"alpha", "beta"}}); err != nil {
		t.Fatal(err)
	}

	all := standing(t, d)
	if all.Owed != 3 || all.Held != 1 || !reflect.DeepEqual(all.Refused, []string{"a-refused"}) || len(all.Picks) != 2 {
		t.Fatalf("unexpected estate: %+v", all)
	}
	if got, err := d.StandingOf(ctx, bump.StandingFilter{Project: " "}); err != nil || !reflect.DeepEqual(got, all) {
		t.Fatalf("no filter: %+v %v", got, err)
	}

	cases := []struct {
		name                    string
		filter                  bump.StandingFilter
		standing, picks, refuse []string
		held                    int
	}{
		{"project id", bump.StandingFilter{Project: "id-a"}, []string{"a-one", "a-two"}, []string{"a-one"}, []string{"a-refused"}, 1},
		{"project slug", bump.StandingFilter{Project: "alpha"}, []string{"a-one", "a-two"}, []string{"a-one"}, []string{"a-refused"}, 1},
		{"project name", bump.StandingFilter{Project: " Project A "}, []string{"a-one", "a-two"}, []string{"a-one"}, []string{"a-refused"}, 1},
		{"project stored by its slug", bump.StandingFilter{Project: "beta"}, []string{"b-one"}, []string{"b-one"}, nil, 0},
		{"unknown project", bump.StandingFilter{Project: "nobody"}, nil, nil, nil, 0},
		{"repository name", bump.StandingFilter{Repository: "b-one"}, []string{"b-one"}, []string{"b-one"}, nil, 0},
		{"repository id", bump.StandingFilter{Repository: "cat-a-two"}, []string{"a-two"}, nil, nil, 1},
		{"former repository name", bump.StandingFilter{Repository: "a-former"}, []string{"a-one"}, []string{"a-one"}, nil, 0},
		{"refused repository", bump.StandingFilter{Repository: "a-refused"}, nil, nil, []string{"a-refused"}, 0},
		{"repository owed nothing", bump.StandingFilter{Repository: "a-current"}, nil, nil, nil, 0},
		{"unknown repository", bump.StandingFilter{Repository: "nobody"}, nil, nil, nil, 0},
		{"both", bump.StandingFilter{Project: "alpha", Repository: "a-one"}, []string{"a-one"}, []string{"a-one"}, nil, 0},
		{"repository of another project", bump.StandingFilter{Project: "alpha", Repository: "b-one"}, nil, nil, nil, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := d.StandingOf(ctx, c.filter)
			if err != nil {
				t.Fatal(err)
			}
			if got.Standing == nil || got.Picks == nil || got.Refused == nil {
				t.Fatalf("an empty list must be [], not null: %+v", got)
			}
			var rows, picks, refused []string
			for _, r := range got.Standing {
				rows = append(rows, r.Repository)
			}
			for _, p := range got.Picks {
				picks = append(picks, p.Repository)
			}
			refused = append(refused, got.Refused...)
			if !reflect.DeepEqual(rows, c.standing) || !reflect.DeepEqual(picks, c.picks) || !reflect.DeepEqual(refused, c.refuse) {
				t.Errorf("standing %v picks %v refused %v", rows, picks, refused)
			}
			if int(got.Owed) != len(c.standing) || int(got.Held) != c.held {
				t.Errorf("owed %d held %d", got.Owed, got.Held)
			}
			if got.Outcome != all.Outcome || got.Summary != all.Summary || !reflect.DeepEqual(got.Capacity, all.Capacity) ||
				!reflect.DeepEqual(got.Free, all.Free) || !reflect.DeepEqual(got.CiQueued, all.CiQueued) {
				t.Errorf("the platform's numbers changed: %+v", got)
			}
		})
	}

	for name, p := range map[string]bump.ProjectReader{"failing": lookup(nil), "not configured": nil} {
		d.Projects = p
		if _, err := d.StandingOf(ctx, bump.StandingFilter{Project: "Project A"}); !errors.Is(err, bump.ErrProjectsUnreadable) {
			t.Errorf("%s lookup: %v", name, err)
		}
		// A slug or an id a scan has stored needs no lookup.
		for _, known := range []string{"alpha", "id-a"} {
			if _, err := d.StandingOf(ctx, bump.StandingFilter{Project: known}); err != nil {
				t.Errorf("%s lookup, %s: %v", name, known, err)
			}
		}
	}
}
