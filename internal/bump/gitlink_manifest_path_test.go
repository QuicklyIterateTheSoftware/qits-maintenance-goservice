package bump_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// qits-4340: the change a gitlink pin yields carries the pin's manifest path,
// which the scan records as the submodule's path (qits-release requires it to
// equal the path .gitmodules declares).
func TestGitlinkBumpChangeCarriesTheSubmodulePath(t *testing.T) {
	e := newEstate(t)
	e.repo("qits-x-service", catalog("cat-x"))
	const oldSha, newSha = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1", "b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0"
	ctx := context.Background()
	src := pending.GitlinkShaPrefix + newSha
	if err := e.q.UpsertLatest(ctx, store.UpsertLatestParams{ID: uuid.NewString(), Ecosystem: "gitlink",
		Name: "qits-x-frontend", Latest: ptr("2026.1210.1"), SourceUrl: &src, CheckedAt: noon}); err != nil {
		t.Fatal(err)
	}
	if err := e.q.InsertPin(ctx, store.InsertPinParams{ID: uuid.NewString(), Repository: "qits-x-service",
		ManifestPath: "webui", Ecosystem: "gitlink", Name: "qits-x-frontend", Version: oldSha,
		Kind: "INTERNAL", Location: "submodule:webui"}); err != nil {
		t.Fatal(err)
	}

	rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}}
	now := noon
	if _, err := newDispatcher(e, rel, roomMB(16000), &now).Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(rel.opens) != 1 {
		t.Fatalf("opens = %d, want 1", len(rel.opens))
	}
	want := []pending.Change{{Ecosystem: "gitlink", ManifestPath: "webui", Name: "qits-x-frontend",
		From: ptr(oldSha), To: "2026.1210.1", Location: ptr("submodule:webui")}}
	if got := rel.opens[0].changes; !reflect.DeepEqual(got, want) {
		t.Fatalf("changes = %+v, want %+v", got, want)
	}
}
