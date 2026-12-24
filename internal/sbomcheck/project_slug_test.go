package sbomcheck_test

import (
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// A finding and its ticket name the project by its slug, and by null when no
// scan has heard of the project.
func TestReportNamesTheProjectsBySlug(t *testing.T) {
	r := newRig(t)
	if err := r.q.UpsertProjects(r.ctx, store.UpsertProjectsParams{Ids: []string{"p-1"}, Slugs: []string{"one"}}); err != nil {
		t.Fatal(err)
	}
	r.seed(art{ver: "1.0", status: "MISSING", project: sp("p-1")})
	r.seed(art{name: "g:b", ver: "1.0", status: "MISSING", project: sp("p-2")})
	r.presence.present["maven g:a"] = []string{"1.0"}
	r.presence.present["maven g:b"] = []string{"1.0"}

	rep := r.run()

	if len(rep.Entries) != 2 || len(rep.Tickets) != 2 {
		t.Fatalf("report = %+v", rep)
	}
	got := map[string]*string{}
	for _, e := range rep.Entries {
		got["entry "+e.Name] = e.ProjectSlug
	}
	for _, tk := range rep.Tickets {
		got["ticket "+tk.Name] = tk.ProjectSlug
	}
	for _, of := range []string{"entry ", "ticket "} {
		if s := got[of+"g:a"]; s == nil || *s != "one" {
			t.Errorf("%sg:a has the slug %v, want one", of, s)
		}
		if s, listed := got[of+"g:b"]; !listed || s != nil {
			t.Errorf("%sg:b has the slug %v, want null", of, s)
		}
	}
}
