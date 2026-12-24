package sbomcheck_test

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bus"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// SoftwareReleaseListenerTest.aUuidReleaseAndASlugReleaseOfOnePackageKeyOneSbomTicket
// (qits-4319): a release naming its project by slug is stored under the
// repository's project UUID, so it and a release naming the UUID report under
// one ticket.
func TestJavaSoftwareReleaseListener_AUuidReleaseAndASlugReleaseOfOnePackageKeyOneSbomTicket(t *testing.T) {
	const project = "0f9d4a1c-1111-4c3e-9a55-0000000000aa"
	r := newRig(t)
	if err := r.q.UpsertRepository(r.ctx, store.UpsertRepositoryParams{Name: "qits-lib", Project: sp(project), Status: "OK"}); err != nil {
		t.Fatal(err)
	}
	d := bus.Deps{Q: r.q, Graph: graph.Service{Q: r.q}, Sbom: sbom.Service{Q: r.q, Graph: graph.Service{Q: r.q}}}
	var handle func(context.Context, eventstream.Frame) error
	for _, l := range bus.Listeners(d) {
		if l.ConsumerID == bus.ConsumerInternalLatest {
			l := l
			handle = func(ctx context.Context, f eventstream.Frame) error { return l.Handle(ctx, nil, f) }
		}
	}
	for i, origin := range []string{`"projectId":"qits"`, `"projectId":"` + project + `"`} {
		ver := []string{"1.0", "1.1"}[i]
		if err := handle(r.ctx, eventstream.Frame{ID: "e-" + ver, Name: "SoftwareRelease", OccurredAt: now.Add(-48 * time.Hour),
			Payload: `{"packageType":"maven","packageName":"g:a","version":"` + ver + `","repository":"qits-lib",` + origin + `}`}); err != nil {
			t.Fatal(err)
		}
	}
	r.presence.present["maven g:a"] = []string{"1.0", "1.1"}

	rep := r.run()

	if len(rep.Entries) != 2 {
		t.Fatalf("entries = %+v", rep.Entries)
	}
	for _, e := range r.stored().Entries {
		if e.Project != project {
			t.Errorf("%s reports under %q, want the project UUID", e.Version, e.Project)
		}
	}
	if len(r.tickets.creates) != 1 {
		t.Errorf("tickets filed = %v, want one", r.tickets.creates)
	}
}
