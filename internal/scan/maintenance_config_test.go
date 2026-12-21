package scan_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMaintenanceConfig_BrokenFileIsConfigErrorAndKeepsPins(t *testing.T) {
	pool := testkit.OpenDB(t)
	files := estateFiles()
	files[".config/qits/maintenance.yml"] = "dependency-bumps: false\ndependency-bumps-reason: frozen\nhold: [left-pad]\n"
	gh := &fakeRepo{shas: map[string]string{"main": "sha-head"}, files: files, gitlinks: map[string]string{"sub": "sha-sub"}}
	svc := svcFor(pool, gh, listed("qits-x")...)
	if _, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	before := strings1(t, pool, `SELECT ecosystem || ' ' || name FROM mt_pin WHERE repository = 'qits-x' ORDER BY 1`)
	if len(before) == 0 {
		t.Fatal("no pins stored")
	}

	files[".config/qits/maintenance.yml"] = "ignore: [cobol]\n"
	gh.shas["main"] = "sha-next"
	if _, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	got := repoState(t, pool, "qits-x")
	if got.status != "CONFIG_ERROR" || got.headSha != "sha-next" || !strings.Contains(got.message, "unknown ecosystem 'cobol'") {
		t.Errorf("row = %+v", got)
	}
	if got.depBumps || got.reason != "frozen" {
		t.Errorf("dependency-bumps not kept: %+v", got)
	}
	if h := strings1(t, pool, `SELECT holds FROM mt_repository WHERE name = 'qits-x'`); !reflect.DeepEqual(h, []string{`["left-pad"]`}) {
		t.Errorf("holds = %v", h)
	}
	after := strings1(t, pool, `SELECT ecosystem || ' ' || name FROM mt_pin WHERE repository = 'qits-x' ORDER BY 1`)
	if !reflect.DeepEqual(before, after) {
		t.Errorf("pins changed: %v -> %v", before, after)
	}
	if g := strings1(t, pool, `SELECT name FROM mt_group WHERE repository = 'qits-x' ORDER BY ordinal`); len(g) != 2 {
		t.Errorf("groups = %v", g)
	}
}

func TestMaintenanceConfig_BrokenFirstScanIsConfigError(t *testing.T) {
	pool := testkit.OpenDB(t)
	files := estateFiles()
	files[".config/qits/maintenance.yml"] = "- just\n- a list\n"
	gh := &fakeRepo{shas: map[string]string{"main": "sha-head"}, files: files}
	if _, err := svcFor(pool, gh, listed("qits-x")...).Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	got := repoState(t, pool, "qits-x")
	if got.status != "CONFIG_ERROR" || !strings.Contains(got.message, "is not a mapping of hold, ignore") || !got.depBumps {
		t.Errorf("row = %+v", got)
	}
	if n := strings1(t, pool, `SELECT count(*)::text FROM mt_pin WHERE repository = 'qits-x'`); n[0] != "0" {
		t.Errorf("pins = %v", n)
	}
}

func TestMaintenanceConfig_IgnoredEcosystemsAreNotPinned(t *testing.T) {
	pool := testkit.OpenDB(t)
	files := estateFiles()
	files[".config/qits/maintenance.yml"] = "ignore: [Maven, DOCKER, gitlink]\n"
	gh := &fakeRepo{shas: map[string]string{"main": "sha-head"}, files: files, gitlinks: map[string]string{"sub": "sha-sub"}}
	svc := svcFor(pool, gh, listed("qits-x")...)
	if _, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	if got := repoState(t, pool, "qits-x"); got.status != "OK" {
		t.Fatalf("row = %+v", got)
	}
	got := strings1(t, pool, `SELECT DISTINCT ecosystem FROM mt_pin WHERE repository = 'qits-x' ORDER BY 1`)
	if want := []string{"go", "npm"}; !reflect.DeepEqual(got, want) {
		t.Errorf("ecosystems = %v, want %v", got, want)
	}

	// A newly ignored ecosystem's pins disappear on the next scan.
	files[".config/qits/maintenance.yml"] = "ignore: [npm]\n"
	if _, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	got = strings1(t, pool, `SELECT DISTINCT ecosystem FROM mt_pin WHERE repository = 'qits-x' ORDER BY 1`)
	if want := []string{"docker", "gitlink", "go", "maven"}; !reflect.DeepEqual(got, want) {
		t.Errorf("ecosystems = %v, want %v", got, want)
	}
}

func TestMaintenanceConfig_AnIgnoredManifestThatIsNotServedDoesNotMakeTheScanUnreachable(t *testing.T) {
	pool := testkit.OpenDB(t)
	files := estateFiles()
	files[".config/qits/maintenance.yml"] = "ignore: [go]\n"
	gh := &fakeRepo{shas: map[string]string{"main": "sha-head"}, files: files, blobErr: map[string]error{"go.mod": context.DeadlineExceeded}}
	if _, err := svcFor(pool, gh, listed("qits-x")...).Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	if got := repoState(t, pool, "qits-x"); got.status != "OK" {
		t.Fatalf("row = %+v", got)
	}
}

func TestMaintenanceConfig_HoldsAreStoredAndGroupsAreRetired(t *testing.T) {
	pool := testkit.OpenDB(t)
	files := estateFiles()
	files[".config/qits/maintenance.yml"] = "groups:\n  - name: qits\n    deps: ['eu.wohlben.qits:*']\nhold: [' left-pad ', 'org.springframework:*']\n"
	gh := &fakeRepo{shas: map[string]string{"main": "sha-head"}, files: files}
	svc := svcFor(pool, gh, listed("qits-x")...)
	if _, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	if h := strings1(t, pool, `SELECT holds FROM mt_repository WHERE name = 'qits-x'`); !reflect.DeepEqual(h, []string{`["left-pad","org.springframework:*"]`}) {
		t.Errorf("holds = %v", h)
	}
	if n := strings1(t, pool, `SELECT count(*)::text FROM mt_group WHERE repository = 'qits-x' AND source = 'CONFIGURED'`); n[0] != "0" {
		t.Errorf("configured groups = %v", n)
	}
	// Dropping the hold clears it on the next good scan.
	files[".config/qits/maintenance.yml"] = ""
	if _, err := svc.Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	if h := strings1(t, pool, `SELECT holds FROM mt_repository WHERE name = 'qits-x'`); !reflect.DeepEqual(h, []string{`[]`}) {
		t.Errorf("holds = %v", h)
	}
}
