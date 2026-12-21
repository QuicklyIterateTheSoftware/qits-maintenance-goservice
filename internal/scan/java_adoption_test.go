package scan_test

// Scenario parity with the retired Java ReleaseLedgerTest (qits-4301).

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// ReleaseLedgerTest.aReleaseThatDeclaresNothingInternalStillGetsItsRow: a
// released tree whose manifests name only foreign coordinates is still a
// release the ledger holds, with no pins.
func TestJavaReleaseLedger_AReleaseThatDeclaresNothingInternalStillGetsItsRow(t *testing.T) {
	pool := testkit.OpenDB(t)
	gh := &fakeRepo{
		shas: map[string]string{"refs/tags/2026.1.4": "sha-foreign"},
		files: map[string]string{
			"package.json": `{"dependencies":{"left-pad":"1.3.0"}}`,
			"go.mod":       "module qits.wohlben.eu/x\n\ngo 1.23\n\nrequire github.com/google/uuid v1.6.0\n",
		},
	}
	svc := scan.Service{Q: store.New(pool), GitHost: gh, Ownership: owned}
	if err := svc.RecordRelease(context.Background(), "qits", "qits-x-service", "2026.1.4"); err != nil {
		t.Fatal(err)
	}
	sha, pins := releasePins(t, pool, "qits-x-service", "2026.1.4")
	if sha != "sha-foreign" || len(pins) != 0 {
		t.Fatalf("release = %q with pins %v, want the row and no pins", sha, pins)
	}
}
