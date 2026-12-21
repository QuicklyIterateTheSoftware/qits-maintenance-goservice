package scan_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// Ported from the retired Java ManifestScannerTest, GroupConfigTest and
// DependencyBumpsTest (qits-4301).

// dJRepo is a fakeRepo that records every blob read and can list paths the
// host then answers absent.
type dJRepo struct {
	*fakeRepo
	listedOnly []string

	mu    sync.Mutex
	reads []string
}

func (r *dJRepo) ListTree(ctx context.Context, p, n, ref string) ([]scan.TreeEntry, error) {
	out, err := r.fakeRepo.ListTree(ctx, p, n, ref)
	for _, l := range r.listedOnly {
		out = append(out, scan.TreeEntry{Path: l, Type: "blob"})
	}
	return out, err
}

func (r *dJRepo) ReadBlob(ctx context.Context, p, n, ref, path string) (string, bool, error) {
	r.mu.Lock()
	r.reads = append(r.reads, path)
	r.mu.Unlock()
	return r.fakeRepo.ReadBlob(ctx, p, n, ref, path)
}

func (r *dJRepo) readCount(path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, p := range r.reads {
		if p == path {
			n++
		}
	}
	return n
}

func dJScan(t *testing.T, pool *db.Pool, gh scan.RepoReader) {
	t.Helper()
	if _, err := svcFor(pool, gh, listed("qits-x")...).Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
}

func dJPins(t *testing.T, pool *db.Pool) []string {
	t.Helper()
	return strings1(t, pool, `SELECT manifest_path || ' ' || ecosystem || ' ' || name || ' ' || version FROM mt_pin WHERE repository = 'qits-x' ORDER BY 1`)
}

func TestJavaManifestScanner_AHostThatReportsNoShaProducesNoGitlinkPin(t *testing.T) {
	pool := testkit.OpenDB(t)
	dJScan(t, pool, &fakeRepo{
		shas:     map[string]string{"main": "sha-head"},
		files:    map[string]string{".gitmodules": "[submodule \"qits-sub\"]\n\tpath = sub\n\turl = ../qits-sub.git\n[submodule \"qits-ok\"]\n\tpath = ok\n\turl = ../qits-ok.git\n"},
		gitlinks: map[string]string{"sub": "", "ok": "sha-ok"},
	})
	if got, want := dJPins(t, pool), []string{".gitmodules gitlink qits-ok sha-ok"}; !reflect.DeepEqual(got, want) {
		t.Errorf("pins = %v, want %v", got, want)
	}
}

func TestJavaManifestScanner_AnUnparseableGitmodulesLeavesTheRepositoryOK(t *testing.T) {
	pool := testkit.OpenDB(t)
	dJScan(t, pool, &fakeRepo{
		shas:     map[string]string{"main": "sha-head"},
		files:    map[string]string{".gitmodules": "\x00 this is [not { a gitmodules\n= =\n", "go.mod": "module x\nrequire github.com/google/uuid v1.6.0\n"},
		gitlinks: map[string]string{"sub": "sha-sub"},
	})
	if got := repoState(t, pool, "qits-x"); got.status != "OK" {
		t.Errorf("row = %+v, want OK", got)
	}
	if got, want := dJPins(t, pool), []string{"go.mod go github.com/google/uuid v1.6.0"}; !reflect.DeepEqual(got, want) {
		t.Errorf("pins = %v, want %v", got, want)
	}
}

// aRepositoryWithNoGitmodulesIsNotAskedForOne and
// aRepositoryThatSaysNothingIsOwedBumpsAndDoesNotReadRepositoryYml.
func TestJavaManifestScanner_ARepositoryIsAskedOnlyForWhatItHolds(t *testing.T) {
	pool := testkit.OpenDB(t)
	gh := &dJRepo{fakeRepo: &fakeRepo{
		shas:  map[string]string{"main": "sha-head"},
		files: map[string]string{"go.mod": "module x\n"},
	}}
	dJScan(t, pool, gh)
	for _, p := range []string{".gitmodules", ".config/qits/repository.yml", "package-lock.json"} {
		if n := gh.readCount(p); n != 0 {
			t.Errorf("%s read %d times, want never", p, n)
		}
	}
	if got := repoState(t, pool, "qits-x"); got.status != "OK" || !got.depBumps {
		t.Errorf("row = %+v, want OK and owed bumps", got)
	}
}

// aGoModAnywhereInTheTreeIsReadFromOneRecursiveListing, aGoModAtTheRootIsRead
// and aRootGoModBesideANestedOneIsReadOnce.
func TestJavaManifestScanner_GoModsAnywhereAreEachReadOnce(t *testing.T) {
	pool := testkit.OpenDB(t)
	gh := &dJRepo{fakeRepo: &fakeRepo{
		shas: map[string]string{"main": "sha-head"},
		files: map[string]string{
			"go.mod":             "module x\nrequire github.com/google/uuid v1.6.0\n",
			"tools/deep/go.mod":  "module y\nrequire qits.wohlben.eu/qits-lib v0.20261201.1\n",
			"vendor/z/go.mod":    "module z\nrequire github.com/vendored/mod v1.0.0\n",
			"internal/x/main.go": "package x\n",
		},
	}}
	dJScan(t, pool, gh)
	want := []string{
		"go.mod go github.com/google/uuid v1.6.0",
		"tools/deep/go.mod go qits.wohlben.eu/qits-lib v0.20261201.1",
	}
	if got := dJPins(t, pool); !reflect.DeepEqual(got, want) {
		t.Errorf("pins = %v, want %v", got, want)
	}
	for _, p := range []string{"go.mod", "tools/deep/go.mod"} {
		if n := gh.readCount(p); n != 1 {
			t.Errorf("%s read %d times, want once", p, n)
		}
	}
}

// aListedPomTheHostFailsToServeMakesTheScanUnreachable,
// aListedManifestAnsweredAbsentIsUnservedToo,
// anUnservedDockerfileOrDockerDirectoryIsUnreachable and
// anAbsentModulePomIsAbsentWhileAnUnservedOneIsUnreachable. A rescan that
// cannot read a listed manifest keeps the pins the last good scan stored.
func TestJavaManifestScanner_AnUnservedManifestIsUnreachable(t *testing.T) {
	good := map[string]string{
		"a/pom.xml":         pom("", `<dependency><groupId>eu.wohlben.qits</groupId><artifactId>qits-other</artifactId><version>2.0.0</version></dependency>`),
		"docker/Dockerfile": "FROM qits/base:2026.1.1\n",
		"go.mod":            "module x\nrequire github.com/google/uuid v1.6.0\n",
	}
	for _, tc := range []struct {
		name       string
		blobErr    map[string]error
		listedOnly []string
		mention    string
	}{
		{"a listed module pom the host fails to serve", map[string]error{"a/pom.xml": errors.New("blob 502")}, nil, "a/pom.xml (blob 502)"},
		{"a listed root pom the host fails to serve", map[string]error{"pom.xml": errors.New("blob 500")}, nil, "pom.xml (blob 500)"},
		{"a listed manifest answered absent", nil, []string{"b/pom.xml"}, "b/pom.xml (listed but not served)"},
		{"an unserved Dockerfile", map[string]error{"docker/Dockerfile": errors.New("blob 503")}, nil, "docker/Dockerfile (blob 503)"},
		{"an unserved package.json", map[string]error{"web/package.json": errors.New("blob 504")}, nil, "web/package.json (blob 504)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			dJScan(t, pool, &fakeRepo{shas: map[string]string{"main": "sha-1"}, files: good})
			before := dJPins(t, pool)
			if len(before) != 3 {
				t.Fatalf("first scan pins = %v", before)
			}

			dJScan(t, pool, &dJRepo{fakeRepo: &fakeRepo{shas: map[string]string{"main": "sha-2"}, files: good, blobErr: tc.blobErr}, listedOnly: tc.listedOnly})
			got := repoState(t, pool, "qits-x")
			if got.status != "UNREACHABLE" || !strings.Contains(got.message, tc.mention) || got.headSha != "sha-2" || !got.depBumps {
				t.Errorf("row = %+v, want UNREACHABLE naming %q", got, tc.mention)
			}
			if after := dJPins(t, pool); !reflect.DeepEqual(after, before) {
				t.Errorf("pins = %v, want the last good scan's %v", after, before)
			}
		})
	}

	t.Run("an absent root pom is simply absent", func(t *testing.T) {
		pool := testkit.OpenDB(t)
		dJScan(t, pool, &fakeRepo{shas: map[string]string{"main": "sha-1"}, files: good})
		if got := repoState(t, pool, "qits-x"); got.status != "OK" {
			t.Errorf("row = %+v, want OK", got)
		}
	})
}

func TestJavaManifestScanner_PinsAtAnUnservedManifestIsUnreachableNotAnEmptyRelease(t *testing.T) {
	pool := testkit.OpenDB(t)
	gh := &fakeRepo{
		shas:    map[string]string{"refs/tags/2026.1201.1": "sha-rel"},
		files:   map[string]string{"go.mod": "module x\nrequire qits.wohlben.eu/qits-lib v0.20261201.1\n"},
		blobErr: map[string]error{"docker/Dockerfile": errors.New("blob 502")},
	}
	svc := svcFor(pool, gh)
	err := svc.RecordRelease(context.Background(), "qits", "qits-x", "2026.1201.1")
	if err == nil || !strings.Contains(err.Error(), "docker/Dockerfile (blob 502)") {
		t.Fatalf("err = %v, want the unserved Dockerfile named", err)
	}
	if n := strings1(t, pool, `SELECT version FROM mt_release WHERE repository = 'qits-x'`); len(n) != 0 {
		t.Errorf("releases = %v, want none recorded", n)
	}
}

// noFileIsTheInternalExternalSplit and theInternalHalfKeepsTheNameItAlreadyHad.
func TestJavaGroupConfig_NoFileIsTheInternalExternalSplit(t *testing.T) {
	pool := testkit.OpenDB(t)
	dJScan(t, pool, &fakeRepo{shas: map[string]string{"main": "sha-1"}, files: map[string]string{"go.mod": "module x\n"}})
	got := strings1(t, pool, `SELECT ordinal || ' ' || name || ' ' || source || ' ' || COALESCE(kind, '') || ' ' || patterns FROM mt_group WHERE repository = 'qits-x' ORDER BY ordinal`)
	want := []string{"0 dependencies DEFAULT INTERNAL []", "1 external DEFAULT EXTERNAL []"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("groups = %v, want %v", got, want)
	}
}

// theDependencyBumpsSwitchControlsLiveRepositories (ManifestScannerTest) and
// theSwitchDecidesForLiveRepositories (DependencyBumpsTest).
func TestJavaDependencyBumps_TheSwitchDecidesForLiveRepositories(t *testing.T) {
	for _, tc := range []struct {
		name string
		yml  *string
		want bool
	}{
		{"no maintenance.yml is owed bumps", nil, true},
		{"dependency-bumps: true", dJPtr("dependency-bumps: true\n"), true},
		{"dependency-bumps: false", dJPtr("dependency-bumps: false\n"), false},
		{"a file that says nothing of it", dJPtr("hold: [x]\n"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			files := map[string]string{"go.mod": "module x\n"}
			if tc.yml != nil {
				files[".config/qits/maintenance.yml"] = *tc.yml
			}
			dJScan(t, pool, &fakeRepo{shas: map[string]string{"main": "sha-1"}, files: files})
			if got := repoState(t, pool, "qits-x"); got.status != "OK" || got.depBumps != tc.want {
				t.Errorf("row = %+v, want OK with dependency_bumps %v", got, tc.want)
			}
		})
	}
}

func dJPtr(s string) *string { return &s }
