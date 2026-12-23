package inventory_test

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// fakePublished is the registries' published versions by coordinate; a
// coordinate it does not know answers a failed lookup.
type fakePublished map[string][]string

func (f fakePublished) Published(context.Context) pending.PublishedVersions { return f }

func (f fakePublished) Lookup(_, _, name string) pending.PublishedLookup {
	vs, ok := f[name]
	if !ok {
		return pending.PublishedLookup{Error: "unknown"}
	}
	return pending.PublishedLookup{OK: true, Versions: vs}
}

// The pending counts are what bump would dispatch (qits-4318): a held
// dependency is flagged and not counted, and a pact adoption whose version the
// Maven registry lacks is not counted.
func TestPendingCountsHonourHoldsAndThePublishedVersions(t *testing.T) {
	counts := func(t *testing.T, svc inventory.Service) (int, inventory.RepositoryDetailDTO) {
		t.Helper()
		repos, err := svc.Repositories(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		listed := -1
		for _, r := range repos {
			if r.Name == "prov" {
				listed = int(r.Pending)
			}
		}
		d, err := svc.Repository(context.Background(), "prov")
		if err != nil {
			t.Fatal(err)
		}
		if int(d.Pending) != listed {
			t.Fatalf("the page counts %d, the estate list %d", d.Pending, listed)
		}
		return listed, d
	}
	pinNamed := func(d inventory.RepositoryDetailDTO, name string) inventory.PinDTO {
		for _, p := range d.Pins {
			if p.Name == name {
				return p
			}
		}
		t.Fatalf("no pin %s", name)
		return inventory.PinDTO{}
	}

	t.Run("published and unheld counts both", func(t *testing.T) {
		pool := testkit.OpenDB(t)
		seedEstate(t, pool)
		svc := newService(pool, "")
		svc.Published = fakePublished{"eu.wohlben.qits:cons-pacts-prov": {"2026.1.1"}}
		if n, d := counts(t, svc); n != 2 || pinNamed(d, "eu.wohlben.qits:lib-y").Held {
			t.Fatalf("pending = %d, want 2, nothing held", n)
		}
	})

	t.Run("a held pin is flagged and not counted", func(t *testing.T) {
		pool := testkit.OpenDB(t)
		seedEstate(t, pool)
		exec(t, pool, `UPDATE mt_repository SET holds = '["eu.wohlben.qits:lib-*","hub/library/*"]' WHERE name = 'prov'`)
		svc := newService(pool, "")
		svc.Published = fakePublished{"eu.wohlben.qits:cons-pacts-prov": {"2026.1.1"}}
		n, d := counts(t, svc)
		if n != 1 || d.Groups[0].Pending != 1 {
			t.Fatalf("pending = %d (%+v), want only the pact adoption", n, d.Groups)
		}
		if lib := pinNamed(d, "eu.wohlben.qits:lib-y"); !lib.Pending || !lib.Held {
			t.Fatalf("lib-y = %+v, want pending and held", lib)
		}
		// Held matches the name, but postgres is not behind: nothing is held.
		if pg := pinNamed(d, "hub/library/postgres"); pg.Held {
			t.Fatalf("postgres = %+v, an up-to-date pin is not held", pg)
		}
	})

	t.Run("a pact adoption the registry lacks is not counted", func(t *testing.T) {
		pool := testkit.OpenDB(t)
		seedEstate(t, pool)
		svc := newService(pool, "")
		svc.Published = fakePublished{"eu.wohlben.qits:cons-pacts-prov": {"2025.12.1"}}
		if n, _ := counts(t, svc); n != 1 {
			t.Fatalf("pending = %d, want only lib-y", n)
		}
	})
}

// A shared property is counted once when every reader has published a newer
// version, and not at all when one has not; the estate list reads the
// up-to-date reader too (qits-4318).
func TestPendingCountsASharedPropertyOnce(t *testing.T) {
	const loc = "property:qits.eventstream.version"
	for _, tc := range []struct {
		name   string
		client []string
		want   int
	}{
		{"every reader published", []string{"2026.1.1", "2026.2.1"}, 1},
		{"one reader never published", []string{"2026.1.1"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			exec(t, pool, `INSERT INTO mt_repository (name, project, status) VALUES ('app', 'qits', 'OK')`)
			exec(t, pool, `INSERT INTO mt_group (id, repository, name, ordinal, patterns, source, kind)
				VALUES ($1, 'app', 'dependencies', 0, '[]', 'DEFAULT', 'INTERNAL')`, id())
			for _, name := range []string{"eu.wohlben.qits:eventstream-api", "eu.wohlben.qits:eventstream-client"} {
				exec(t, pool, `INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
					VALUES ($1, 'app', 'pom.xml', 'maven', $2, '2026.1.1', 'INTERNAL', $3)`, id(), name, loc)
			}
			exec(t, pool, `INSERT INTO mt_latest (id, ecosystem, name, latest, checked_at)
				VALUES ($1, 'maven', 'eu.wohlben.qits:eventstream-api', '2026.3.1', $2)`, id(), estateNow)
			svc := newService(pool, "")
			svc.Published = fakePublished{
				"eu.wohlben.qits:eventstream-api":    {"2026.1.1", "2026.2.1", "2026.3.1"},
				"eu.wohlben.qits:eventstream-client": tc.client,
			}
			repos, err := svc.Repositories(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(repos) != 1 || int(repos[0].Pending) != tc.want {
				t.Fatalf("estate list = %+v, want %d pending", repos, tc.want)
			}
			d, err := svc.Repository(context.Background(), "app")
			if err != nil {
				t.Fatal(err)
			}
			if int(d.Pending) != tc.want {
				t.Fatalf("page pending = %d, want %d", d.Pending, tc.want)
			}
		})
	}
}
