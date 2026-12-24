package inventory_test

// Scenario parity with the retired Java PinsUnionTest, PinSourceApiTest and
// PinImagesTest (qits-maintenance-service api package).

import (
	"context"
	"errors"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/manifest"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func eJIRepo(t *testing.T, pool *db.Pool, name, status, catalogID string) {
	t.Helper()
	var cat *string
	if catalogID != "" {
		cat = &catalogID
	}
	exec(t, pool, `INSERT INTO mt_repository (name, project, catalog_id, status, head_sha, last_scan_at)
		VALUES ($1, 'qits', $2, $3, '1111111aaaaaaaa', $4)`, name, cat, status, estateNow)
}

func eJIArtifact(t *testing.T, pool *db.Pool, eco, name, ver, repo, section string) {
	t.Helper()
	exec(t, pool, `INSERT INTO mt_artifact (id, ecosystem, name, version, repository, section, occurred_at, sbom_status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'INGESTED')`, id(), eco, name, ver, repo, section, estateNow)
}

func eJIPin(t *testing.T, pool *db.Pool, repo, eco, name, ver, kind string) {
	t.Helper()
	exec(t, pool, `INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
		VALUES ($1, $2, 'pom.xml', $3, $4, $5, $6, '')`, id(), repo, eco, name, ver, kind)
}

func eJIMainPin(t *testing.T, pool *db.Pool, repo, eco, name, ver, kind string) {
	t.Helper()
	exec(t, pool, `INSERT INTO mt_main_pin (id, repository, sha, ecosystem, name, version, manifest_path, via, kind)
		VALUES ($1, $2, '1111111aaaaaaaa', $3, $4, $5, 'pom.xml', 'main 1111111', $6)`, id(), repo, eco, name, ver, kind)
}

// eJIRelease records a release of repo at ver carrying one maven pin.
func eJIRelease(t *testing.T, pool *db.Pool, repo, ver string, onMain bool, pinName, pinVer string) {
	t.Helper()
	rel := id()
	exec(t, pool, `INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main) VALUES ($1, $2, $3, 'aaa', $4, $5)`,
		rel, repo, ver, estateNow, onMain)
	exec(t, pool, `INSERT INTO mt_release_pin (id, release_id, ecosystem, name, version) VALUES ($1, $2, 'maven', $3, $4)`,
		id(), rel, pinName, pinVer)
}

func eJILines(src inventory.PinSourceDTO) []string {
	var out []string
	for _, p := range src.Pins {
		via := "<nil>"
		if p.Via != nil {
			via = *p.Via
		}
		out = append(out, p.Ecosystem+" "+p.Name+" "+p.Version+" "+p.Repository+" "+p.ManifestPath+" | "+via)
	}
	return out
}

func eJIService(pool *db.Pool, deployed map[string][]string) inventory.Service {
	svc := newService(pool, "")
	svc.DeployedPacts = nil
	svc.Deployed = nil
	if deployed != nil {
		svc.Deployed = fakeDeployed{byApp: deployed}
	}
	return svc
}

func eJIAssertLines(t *testing.T, got, present, absent []string) {
	t.Helper()
	joined := "\n" + strings.Join(got, "\n") + "\n"
	for _, w := range present {
		if !strings.Contains(joined, "\n"+w+"\n") {
			t.Errorf("missing %q in:\n%s", w, strings.Join(got, "\n"))
		}
	}
	for _, a := range absent {
		for _, g := range got {
			if strings.Contains(g, a) {
				t.Errorf("unexpected %q in line %q", a, g)
			}
		}
	}
}

func TestJavaPinsUnion(t *testing.T) {
	const lib = "eu.wohlben.qits:lib-z"
	cases := []struct {
		name     string
		seed     func(t *testing.T, pool *db.Pool)
		deployed map[string][]string
		present  []string
		absent   []string
		asked    int // heal requests expected when a healer is wired
	}{
		{
			name: "aReleaseScanAheadOfMainKeepsWhatMainPins",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIRepo(t, pool, "prov", "OK", "")
				eJIMainPin(t, pool, "prov", "maven", lib, "3.0", "INTERNAL")
				eJIRelease(t, pool, "prov", "2026.2.1", false, lib, "3.1")
			},
			present: []string{
				"maven " + lib + " 3.0 prov pom.xml | main 1111111",
				"maven " + lib + " 3.1 prov refs/tags/2026.2.1 | release 2026.2.1 (not on main yet)",
			},
		},
		{
			name: "aReleaseNobodyCanPlaceOnMainIsKept",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIRepo(t, pool, "prov", "OK", "")
				eJIRelease(t, pool, "prov", "2026.2.1", false, lib, "3.1")
			},
			present: []string{"maven " + lib + " 3.1 prov refs/tags/2026.2.1 | release 2026.2.1 (not on main yet)"},
		},
		{
			name: "aReleaseOnMainIsNoLongerKeptByItself",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIRepo(t, pool, "prov", "OK", "")
				eJIRelease(t, pool, "prov", "2026.2.1", true, lib, "3.1")
			},
			absent: []string{"refs/tags/2026.2.1"},
		},
		{
			name: "aNotOnMainReleaseOfARenamedAwayRepositoryIsNotKept",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIRepo(t, pool, "qits-x-platform-service", "ABSENT", "cat-x")
				eJIRepo(t, pool, "qits-x-service", "OK", "cat-x")
				eJIRelease(t, pool, "qits-x-platform-service", "2026.2.1", false, lib, "3.1")
			},
			absent: []string{"qits-x-platform-service"},
		},
		{
			name: "aNotOnMainReleaseOfAnUndeclaredRepositoryIsNotKept",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIRepo(t, pool, "gone", "UNDECLARED", "")
				eJIRepo(t, pool, "prov", "OK", "")
				eJIRelease(t, pool, "gone", "2026.2.1", false, lib, "3.1")
			},
			absent: []string{"refs/tags/2026.2.1"},
		},
		{
			name: "aDeployedReleaseOfARenamedAwayRepositoryIsStillKept",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIRepo(t, pool, "old-x", "ABSENT", "")
				eJIRepo(t, pool, "prov", "OK", "")
				eJIArtifact(t, pool, "docker", "qits/old-app", "2026.1.1", "old-x", "artifacts")
				eJIRelease(t, pool, "old-x", "2026.1.1", true, lib, "2.0")
			},
			deployed: map[string][]string{"old-app": {"2026.1.1"}},
			present:  []string{"maven " + lib + " 2.0 old-x refs/tags/2026.1.1 | release 2026.1.1 (deployed or rollback)"},
		},
		{
			name: "aDeployedApplicationProducedOnlyByARenamedAwayRepositoryIsNotHealed",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIRepo(t, pool, "old-x", "ABSENT", "")
				eJIRepo(t, pool, "prov", "OK", "")
				eJIArtifact(t, pool, "docker", "qits/old-app", "2026.5.5", "old-x", "artifacts")
			},
			// 2026.5.5 is recorded nowhere: a live producer would make it a refusal.
			deployed: map[string][]string{"old-app": {"2026.5.5"}},
			asked:    0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			tc.seed(t, pool)
			svc := eJIService(pool, tc.deployed)
			heal := &fakeHealer{state: inventory.HealInFlight}
			svc.Heal = heal
			src, err := svc.Pins(context.Background())
			if err != nil {
				t.Fatalf("Pins: %v", err)
			}
			eJIAssertLines(t, eJILines(src), tc.present, tc.absent)
			if len(heal.asked) != tc.asked {
				t.Fatalf("heal asked %v, want %d requests", heal.asked, tc.asked)
			}
		})
	}
}

// eJIGitHost is a githost that holds the tags in shas and serves one pom.xml.
type eJIGitHost struct {
	shas  map[string]string
	pom   string
	heads int
}

func (g *eJIGitHost) HeadSha(_ context.Context, _, _, ref string) (string, error) {
	g.heads++
	if sha, ok := g.shas[ref]; ok {
		return sha, nil
	}
	return "", errors.New("no such ref " + ref)
}

func (g *eJIGitHost) ListTree(context.Context, string, string, string) ([]scan.TreeEntry, error) {
	return []scan.TreeEntry{{Path: "pom.xml", Type: "blob"}}, nil
}

func (g *eJIGitHost) ReadBlob(_ context.Context, _, _, _, p string) (string, bool, error) {
	if p == "pom.xml" {
		return g.pom, true, nil
	}
	return "", false, nil
}

func (g *eJIGitHost) Contains(context.Context, string, string, string, string) (bool, error) {
	return false, nil
}

const eJIPom = `<project><dependencies><dependency><groupId>eu.wohlben.qits</groupId>` +
	`<artifactId>lib-q</artifactId><version>1.0</version></dependency></dependencies></project>`

// eJIHealEstate wires the real scan.Healer behind inventory, with a queue the
// test drains by hand, over a repository deployed at a version the ledger lacks.
func eJIHealEstate(t *testing.T, gh *eJIGitHost) (inventory.Service, *db.Pool, func() int) {
	t.Helper()
	pool := testkit.OpenDB(t)
	eJIRepo(t, pool, "prov", "OK", "")
	eJIArtifact(t, pool, "docker", "qits/prov-app", "2026.3.1", "prov", "artifacts")
	var queued []func(context.Context)
	h := scan.NewHealer(scan.Service{
		Q:         store.New(pool),
		GitHost:   gh,
		Ownership: manifest.OwnershipRules{MavenGroups: []string{"eu.wohlben.qits"}},
		Submit:    func(_ string, fn func(context.Context)) { queued = append(queued, fn) },
	})
	svc := eJIService(pool, map[string][]string{"prov-app": {"2026.3.1"}})
	svc.Heal = h
	drain := func() int {
		n := len(queued)
		for len(queued) > 0 {
			fn := queued[0]
			queued = queued[1:]
			fn(context.Background())
		}
		return n
	}
	return svc, pool, drain
}

func TestJavaPinsUnion_ARefusalRecordsTheReleaseFromItsTagAndTheNextReadIsAnswered(t *testing.T) {
	gh := &eJIGitHost{shas: map[string]string{"refs/tags/2026.3.1": "cafe"}, pom: eJIPom}
	svc, _, drain := eJIHealEstate(t, gh)
	ctx := context.Background()

	_, err := svc.Pins(ctx)
	if !errors.Is(err, inventory.ErrUnrecordedDeployment) || !strings.Contains(err.Error(), "being recorded from its tag now") {
		t.Fatalf("first read: %v", err)
	}
	if n := drain(); n != 1 {
		t.Fatalf("heals queued = %d, want 1", n)
	}
	src, err := svc.Pins(ctx)
	if err != nil {
		t.Fatalf("second read: %v", err)
	}
	eJIAssertLines(t, eJILines(src),
		[]string{"maven eu.wohlben.qits:lib-q 1.0 prov refs/tags/2026.3.1 | release 2026.3.1 (deployed or rollback)"}, nil)
}

func TestJavaPinsUnion_ATagTheGitHostDoesNotHoldStaysARefusalAndIsNotAskedAboutOnEveryRead(t *testing.T) {
	gh := &eJIGitHost{shas: map[string]string{}}
	svc, _, drain := eJIHealEstate(t, gh)
	ctx := context.Background()

	if _, err := svc.Pins(ctx); !errors.Is(err, inventory.ErrUnrecordedDeployment) {
		t.Fatalf("first read: %v", err)
	}
	drain()
	asked := gh.heads
	if asked == 0 {
		t.Fatal("the git host was never asked for the tag")
	}
	for i := 0; i < 3; i++ {
		_, err := svc.Pins(ctx)
		if !errors.Is(err, inventory.ErrUnrecordedDeployment) || !strings.Contains(err.Error(), "prov-app 2026.3.1") {
			t.Fatalf("read %d: %v", i, err)
		}
		if n := drain(); n != 0 {
			t.Fatalf("read %d queued %d heals, want none", i, n)
		}
	}
	if gh.heads != asked {
		t.Fatalf("git host asked %d times, want %d (no re-ask per read)", gh.heads, asked)
	}
}

func TestJavaPinsUnion_ATagTheGitHostDoesNotHoldKeepsThePins(t *testing.T) {
	gh := &eJIGitHost{shas: map[string]string{"refs/tags/2026.3.1": "cafe"}, pom: eJIPom}
	svc, pool, drain := eJIHealEstate(t, gh)
	ctx := context.Background()
	_, _ = svc.Pins(ctx)
	drain()

	// The tag disappears from the git host: re-recording it fails and must
	// leave the ledger's pins for that release in place.
	gh.shas = map[string]string{}
	err := scan.Service{Q: store.New(pool), GitHost: gh}.RecordRelease(ctx, "qits", "prov", "2026.3.1")
	if err == nil {
		t.Fatal("recording a tag the git host does not hold succeeded")
	}
	src, err := svc.Pins(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	eJIAssertLines(t, eJILines(src),
		[]string{"maven eu.wohlben.qits:lib-q 1.0 prov refs/tags/2026.3.1 | release 2026.3.1 (deployed or rollback)"}, nil)
}

func TestJavaPinSourceApi(t *testing.T) {
	cases := []struct {
		name    string
		seed    func(t *testing.T, pool *db.Pool)
		present []string
		absent  []string
	}{
		{
			name: "anImageTheSameRepositoryReleasedAtAnotherVersionIsNotKept / aDaemonTheSameRepositoryReleasedAtAnotherVersionIsNotKept",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIPin(t, pool, "prov", "maven", "eu.wohlben.qits:lib-y", "1.2", "INTERNAL")
				for _, v := range []string{"1.2", "1.3"} {
					eJIArtifact(t, pool, "maven", "eu.wohlben.qits:lib-y", v, "lib-repo", "artifacts")
				}
				eJIArtifact(t, pool, "docker", "qits/lib-img", "1.2", "lib-repo", "artifacts")
				eJIArtifact(t, pool, "daemon", "lib-d", "1.2", "lib-repo", "artifacts")
				eJIArtifact(t, pool, "docker", "qits/lib-img-next", "1.3", "lib-repo", "artifacts")
				eJIArtifact(t, pool, "daemon", "lib-d-next", "1.3", "lib-repo", "artifacts")
			},
			present: []string{
				"docker qits/lib-img 1.2 prov pom.xml | maven eu.wohlben.qits:lib-y",
				"daemon lib-d 1.2 prov pom.xml | maven eu.wohlben.qits:lib-y",
			},
			absent: []string{"lib-img-next", "lib-d-next", " 1.3 "},
		},
		{
			name: "aCarrierWhoseReleasePublishedNoImageAddsNothing",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIPin(t, pool, "prov", "maven", "eu.wohlben.qits:lib-n", "1.0", "INTERNAL")
				eJIArtifact(t, pool, "maven", "eu.wohlben.qits:lib-n", "1.0", "lib-repo", "artifacts")
				eJIArtifact(t, pool, "docker", "qits/lib-n-img", "2.0", "lib-repo", "artifacts")
			},
			present: []string{"maven eu.wohlben.qits:lib-n 1.0 prov pom.xml | <nil>"},
			absent:  []string{"docker ", "daemon "},
		},
		{
			name: "aPinWhoseCoordinateThisPlatformNeverReleasedResolvesToNothing",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIPin(t, pool, "prov", "maven", "eu.wohlben.qits:ghost", "1.0", "INTERNAL")
				eJIArtifact(t, pool, "docker", "qits/unrelated", "1.0", "lib-repo", "artifacts")
			},
			present: []string{"maven eu.wohlben.qits:ghost 1.0 prov pom.xml | <nil>"},
			absent:  []string{"docker ", "daemon "},
		},
		{
			name: "aPactPinDerivesNoImageRow",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIPin(t, pool, "prov", "maven", "eu.wohlben.qits:cons-pacts-prov", "1.0", "INTERNAL")
				eJIArtifact(t, pool, "maven", "eu.wohlben.qits:cons-pacts-prov", "1.0", "cons", "contracts")
				eJIArtifact(t, pool, "docker", "qits/cons", "1.0", "cons", "artifacts")
			},
			absent: []string{"docker ", "daemon "},
		},
		{
			name: "aPactPinAnnouncedAsAnArtifactDerivesNoImageRow",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIPin(t, pool, "prov", "maven", "eu.wohlben.qits:cons-pacts-prov", "1.0", "INTERNAL")
				eJIArtifact(t, pool, "maven", "eu.wohlben.qits:cons-pacts-prov", "1.0", "cons", "artifacts")
				eJIArtifact(t, pool, "docker", "qits/cons", "1.0", "cons", "artifacts")
			},
			absent: []string{"docker ", "daemon "},
		},
		{
			name: "aGoldenMasterPinDerivesNoImageRow",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIPin(t, pool, "prov", "npm", "@qits/ui-golden-masters", "1.0", "INTERNAL")
				eJIArtifact(t, pool, "npm", "@qits/ui-golden-masters", "1.0", "ui", "artifacts")
				eJIArtifact(t, pool, "docker", "qits/ui", "1.0", "ui", "artifacts")
			},
			absent: []string{"docker ", "daemon "},
		},
		{
			name: "aDaemonProtocolPinStillDerivesItsImageRow",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIPin(t, pool, "prov", "maven", "eu.wohlben.qits:runner-daemon-protocol", "1.0", "INTERNAL")
				eJIArtifact(t, pool, "maven", "eu.wohlben.qits:runner-daemon-protocol", "1.0", "runner", "artifacts")
				eJIArtifact(t, pool, "docker", "qits/runner-daemon", "1.0", "runner", "artifacts")
				eJIArtifact(t, pool, "daemon", "runner-daemon", "1.0", "runner", "artifacts")
			},
			present: []string{
				"docker qits/runner-daemon 1.0 prov pom.xml | maven eu.wohlben.qits:runner-daemon-protocol",
				"daemon runner-daemon 1.0 prov pom.xml | maven eu.wohlben.qits:runner-daemon-protocol",
			},
		},
		{
			name: "aVersionWithNoDaemonRowYieldsNoDaemonRowAtAll",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIPin(t, pool, "prov", "maven", "eu.wohlben.qits:lib-i", "1.0", "INTERNAL")
				eJIArtifact(t, pool, "maven", "eu.wohlben.qits:lib-i", "1.0", "lib-repo", "artifacts")
				eJIArtifact(t, pool, "docker", "qits/lib-i", "1.0", "lib-repo", "artifacts")
			},
			present: []string{"docker qits/lib-i 1.0 prov pom.xml | maven eu.wohlben.qits:lib-i"},
			absent:  []string{"daemon "},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			eJIRepo(t, pool, "prov", "OK", "")
			tc.seed(t, pool)
			src, err := eJIService(pool, nil).Pins(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			eJIAssertLines(t, eJILines(src), tc.present, tc.absent)
		})
	}
}

func TestJavaPinImages(t *testing.T) {
	cases := []struct {
		name string
		seed func(t *testing.T, pool *db.Pool)
		want string
	}{
		{
			name: "aMainScansExternalImageIsServedOnceAndNothingElseIs",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIPin(t, pool, "prov", "docker", "postgres", "16", "EXTERNAL")
				eJIMainPin(t, pool, "prov", "docker", "postgres", "16", "EXTERNAL")
				eJIMainPin(t, pool, "prov", "docker", "qits/base", "1", "INTERNAL")
				eJIMainPin(t, pool, "prov", "npm", "left-pad", "1.3.0", "EXTERNAL")
				eJIPin(t, pool, "prov", "npm", "left-pad", "1.3.0", "EXTERNAL")
			},
			want: "postgres:16",
		},
		{
			name: "theUnionOfMainAndTheLastScanIsServedDedupedAndSorted",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIPin(t, pool, "prov", "docker", "postgres", "16", "EXTERNAL")
				eJIPin(t, pool, "prov", "docker", "alpine", "3.20", "EXTERNAL")
				eJIMainPin(t, pool, "prov", "docker", "postgres", "17", "EXTERNAL")
				eJIMainPin(t, pool, "prov", "docker", "alpine", "3.20", "EXTERNAL")
			},
			want: "alpine:3.20,postgres:16,postgres:17",
		},
		{
			name: "anImageOnlyMainDeclaresIsServed",
			seed: func(t *testing.T, pool *db.Pool) {
				eJIMainPin(t, pool, "prov", "docker", "nginx", "1.27", "EXTERNAL")
			},
			want: "nginx:1.27",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			eJIRepo(t, pool, "prov", "OK", "")
			tc.seed(t, pool)
			imgs, err := eJIService(pool, nil).Images(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, i := range imgs {
				got = append(got, i.Name+":"+i.Version)
			}
			if strings.Join(got, ",") != tc.want {
				t.Fatalf("images %v, want %s", got, tc.want)
			}
		})
	}
}

func TestJavaPinImages_ThePinSourceDoesNotServeMainsExternalRows(t *testing.T) {
	pool := testkit.OpenDB(t)
	eJIRepo(t, pool, "prov", "OK", "")
	eJIMainPin(t, pool, "prov", "docker", "nginx", "1.27", "EXTERNAL")
	eJIMainPin(t, pool, "prov", "maven", "eu.wohlben.qits:lib-z", "3.0", "INTERNAL")
	src, err := eJIService(pool, nil).Pins(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	eJIAssertLines(t, eJILines(src), []string{"maven eu.wohlben.qits:lib-z 3.0 prov pom.xml | main 1111111"}, []string{"nginx"})
}
