package bump_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
)

const masters = "lib-golden-masters"

// A repository where only pact states moved is not owed a bump: it opens no
// request, gets no stamp and holds up nobody.
func TestPactStatesAloneOpenNoRequest(t *testing.T) {
	ctx := context.Background()
	e := newEstate(t)
	e.repo("states", catalog("cat-states"), owedSince(noon.Add(-time.Hour)))
	e.behind("states", masters)
	e.produces("states", "states-out")
	e.owes("app", catalog("cat-app"))
	e.behind("app", "states-out")
	rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}}
	now := noon
	d := newDispatcher(e, rel, roomMB(20000), &now)

	s := standing(t, d)
	if got, want := reasons(s), map[string]string{"states": "NEXT_RELEASE", "app": "READY"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("standing = %v, want %v", got, want)
	}
	if s.Owed != 1 || s.Held != 0 {
		t.Fatalf("owed %d held %d, want 1 and 0", s.Owed, s.Held)
	}
	one, err := d.StandingOf(ctx, bump.StandingFilter{Repository: "states"})
	if err != nil || one.Owed != 0 || len(one.Standing) != 1 {
		t.Fatalf("standing of states = %+v, %v", one, err)
	}
	if _, err := d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(rel.opens) != 1 || rel.opens[0].repoID != "cat-app" {
		t.Fatalf("opens = %+v, want only app", rel.opens)
	}
	if r := e.repository("states"); r.OwedSince != nil {
		t.Fatalf("states is stamped owed since %v", r.OwedSince)
	}
}

// Nothing but pact states to move is nothing owed.
func TestOnlyPactStatesIsNothingOwed(t *testing.T) {
	e := newEstate(t)
	e.repo("states", catalog("cat-states"))
	e.behind("states", masters)
	now := noon
	if s := standing(t, newDispatcher(e, &scripted{}, roomMB(20000), &now)); s.Outcome != "NOTHING_OWED" || s.Owed != 0 || len(s.Standing) != 1 {
		t.Fatalf("standing = %+v", s)
	}
}

// Another owed change takes the pact states along, and they block nothing.
func TestPactStatesRideWithAnOwedBump(t *testing.T) {
	e := newEstate(t)
	e.owes("app", catalog("cat-app"))
	e.behind("app", masters)
	e.owes("lib", catalog("cat-lib"))
	e.produces("lib", masters)
	rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}}
	now := noon
	d := newDispatcher(e, rel, roomMB(20000), &now)
	if got := reasons(standing(t, d)); got["app"] != "READY" {
		t.Fatalf("standing = %v", got)
	}
	if _, err := d.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, o := range rel.opens {
		if o.repoID == "cat-app" && len(o.changes) == 2 {
			return
		}
	}
	t.Fatalf("opens = %+v, want app with both changes", rel.opens)
}
