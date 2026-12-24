package scan_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// Ports of the Java MaintenanceStoreTest scenarios that the Go scan service owns.

func fJMScan(t *testing.T, svc scan.Service) {
	t.Helper()
	if _, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
}

// anUnreachableRepositoryKeepsThePinsItHad
func TestJavaMaintenanceStore_AnUnreachableRepositoryKeepsThePinsItHad(t *testing.T) {
	for name, gh := range map[string]*fakeRepo{
		"head": {headErr: errors.New("head 502")},
		"tree": {shas: map[string]string{"main": "sha"}, treeErr: errors.New("tree 500")},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			seed(t, pool, []seeded{{"qits-x", "qits", "SERVICE", "OK"}})
			fJMScan(t, svcFor(pool, gh, listed("qits-x")...))
			got := read(t, pool, "qits-x")
			if got.status != "UNREACHABLE" || got.pins != 1 || got.groups != 1 {
				t.Errorf("row = %+v, want UNREACHABLE with its pin and group kept", got)
			}
		})
	}
}

// aRepositoryThatReturnsToTheCatalogIsScannedBackToOk and
// aRepositoryDeclaredAgainIsScannedBackToOk.
func TestJavaMaintenanceStore_ARetiredRepositoryIsScannedBackToOk(t *testing.T) {
	for name, tc := range map[string]struct {
		first     []scan.CatalogEntry
		wantFirst string
	}{
		"returns to the catalog": {first: listed("qits-other"), wantFirst: "ABSENT"},
		"declared again": {first: []scan.CatalogEntry{
			{Name: "qits-x", ProjectSlug: "qits", CatalogID: "cat-qits-x", MainBranch: "main", Declared: false},
		}, wantFirst: "UNDECLARED"},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			seed(t, pool, []seeded{{"qits-x", "qits", "SERVICE", "OK"}})
			files := map[string]string{"go.mod": "module x\nrequire qits.wohlben.eu/qits-lib v1.2.3\n"}

			fJMScan(t, svcFor(pool, &fakeRepo{shas: map[string]string{"main": "s1"}, files: files}, tc.first...))
			if got := read(t, pool, "qits-x"); got.status != tc.wantFirst || got.pins != 0 || got.groups != 0 {
				t.Fatalf("after the first scan: %+v, want %s without pins or groups", got, tc.wantFirst)
			}

			fJMScan(t, svcFor(pool, &fakeRepo{shas: map[string]string{"main": "s2"}, files: files}, listed("qits-x")...))
			got := read(t, pool, "qits-x")
			if got.status != "OK" || got.message != "" || got.pins != 1 || got.groups != 2 {
				t.Errorf("after the second scan: %+v, want OK with its pin and the two default groups", got)
			}
			if r := repoState(t, pool, "qits-x"); r.headSha != "s2" || !r.depBumps {
				t.Errorf("row = %+v", r)
			}
		})
	}
}

// aRescanReplacesTheGroupingAsWellAsThePins (a retired groups key writes no
// configured group, so only the two default groups remain)
func TestJavaMaintenanceStore_ARescanReplacesTheGroupingAsWellAsThePins(t *testing.T) {
	pool := testkit.OpenDB(t)
	gh := &fakeRepo{shas: map[string]string{"main": "s1"}, files: map[string]string{
		"go.mod":                       "module x\nrequire github.com/a/one v1.0.0\n",
		".config/qits/maintenance.yml": "groups:\n  - name: first\n    deps: ['github.com/a/*']\n  - name: second\n    deps: [left-pad]\n",
	}}
	fJMScan(t, svcFor(pool, gh, listed("qits-x")...))

	gh.shas["main"] = "s2"
	gh.files = map[string]string{
		"go.mod":                       "module x\nrequire github.com/b/two v2.0.0\n",
		".config/qits/maintenance.yml": "groups:\n  - name: only\n    deps: ['github.com/b/*']\n",
	}
	fJMScan(t, svcFor(pool, gh, listed("qits-x")...))

	pins := strings1(t, pool, `SELECT name || ' ' || version FROM mt_pin WHERE repository = 'qits-x' ORDER BY 1`)
	if !reflect.DeepEqual(pins, []string{"github.com/b/two v2.0.0"}) {
		t.Errorf("pins = %v", pins)
	}
	groups := strings1(t, pool, `SELECT ordinal || ' ' || name FROM mt_group WHERE repository = 'qits-x' ORDER BY ordinal`)
	if want := []string{"0 dependencies", "1 external"}; !reflect.DeepEqual(groups, want) {
		t.Errorf("groups = %v, want %v", groups, want)
	}
}
