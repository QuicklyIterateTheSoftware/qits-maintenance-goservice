package adoption_test

// qits-4331: an in-between repository passes a library on only through what it
// published at or after its own adopting release.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
)

// noAdopterPredatesTheRelease is the invariant every journey keeps: whoever adopted a
// release did so at or after the release itself.
func noAdopterPredatesTheRelease(t *testing.T, j adoption.JourneyDTO, released time.Time) {
	t.Helper()
	for _, a := range j.Adopters {
		if a.State == adoption.StateAdopted && a.AdoptedAt.Before(released) {
			t.Fatalf("%s adopted %s at %v, before the release at %v", a.Repository, *a.AdoptedVersion, a.AdoptedAt, released)
		}
	}
}

// inBetween seeds lib (@qits/x 2026.905.1, 30h ago) -> svc, which published its golden
// masters at 2026.902.1 (40h ago) and adopted the library in its release 2026.906.1
// (20h ago) without republishing them. d consumes the golden masters.
func inBetween(t *testing.T) *aJEstate {
	e := aJNew(t)
	e.repo("lib", "LIBRARY", "qits")
	e.repo("svc", "SERVICE", "qits")
	e.repo("d", "SERVICE", "qits")
	e.pin("svc", "npm", "@qits/x")
	e.pin("d", "maven", "eu.wohlben.qits:svc-golden-masters")
	e.artifact("lib", "npm", "@qits/x", "2026.901.1", 50, "INGESTED")
	e.artifact("lib", "npm", "@qits/x", "2026.905.1", 30, "INGESTED")
	e.artifact("svc", "maven", "eu.wohlben.qits:svc-golden-masters", "2026.902.1", 40, "INGESTED")
	rel, _ := e.release("svc", "2026.902.1", 40)
	e.releasePin(rel, "npm", "@qits/x", "2026.901.1")
	rel, _ = e.release("svc", "2026.906.1", 20)
	e.releasePin(rel, "npm", "@qits/x", "2026.905.1")
	return e
}

func TestTransitiveAdoption(t *testing.T) {
	gm := "eu.wohlben.qits:svc-golden-masters"

	t.Run("anInBetweenPackageNotRepublishedSinceItsAdoptionCarriesNothing", func(t *testing.T) {
		e := inBetween(t)
		rel, _ := e.release("d", "2026.907.1", 10)
		e.releasePin(rel, "maven", gm, "2026.902.1")

		j := e.journey("lib", "2026.905.1")
		aJState(t, j, "svc", adoption.StateAdopted, "2026.906.1")
		aJState(t, j, "d", adoption.StatePending, "")
		noAdopterPredatesTheRelease(t, j, e.ago(30))
	})

	t.Run("anInBetweenPackageRepublishedAtOrAfterItsAdoptionCarriesTheLibrary", func(t *testing.T) {
		e := inBetween(t)
		e.repo("d-newer", "SERVICE", "qits")
		e.pin("d-newer", "maven", gm)
		e.artifact("svc", "maven", gm, "2026.908.1", 15, "INGESTED")
		e.artifact("svc", "maven", gm, "2026.910.1", 12, "INGESTED")
		rel, _ := e.release("d", "2026.907.1", 14)
		e.releasePin(rel, "maven", gm, "2026.902.1")
		rel, _ = e.release("d", "2026.909.1", 8)
		e.releasePin(rel, "maven", gm, "2026.908.1")
		// A later version than the oldest one since the adoption counts too.
		rel, _ = e.release("d-newer", "2026.911.1", 6)
		e.releasePin(rel, "maven", gm, "2026.910.1")

		j := e.journey("lib", "2026.905.1")
		aJState(t, j, "d", adoption.StateAdopted, "2026.909.1")
		aJState(t, j, "d-newer", adoption.StateAdopted, "2026.911.1")
		noAdopterPredatesTheRelease(t, j, e.ago(30))
	})

	t.Run("aPackageFirstPublishedAfterTheAdoptionCounts", func(t *testing.T) {
		e := inBetween(t)
		e.repo("d-fresh", "SERVICE", "qits")
		e.pin("d-fresh", "docker", "qits/svc-new")
		e.artifact("svc", "docker", "qits/svc-new", "2026.908.1", 15, "INGESTED")
		rel, _ := e.release("d-fresh", "2026.909.1", 8)
		e.releasePin(rel, "docker", "qits/svc-new", "2026.908.1")

		j := e.journey("lib", "2026.905.1")
		aJState(t, j, "d-fresh", adoption.StateAdopted, "2026.909.1")
		noAdopterPredatesTheRelease(t, j, e.ago(30))
	})

	t.Run("theChainAppliesHopByHop", func(t *testing.T) {
		e := inBetween(t)
		// svc publishes a fresh package after adopting; mid adopts through it.
		e.artifact("svc", "npm", "@qits/svc-client", "2026.907.1", 18, "INGESTED")
		e.repo("mid", "SERVICE", "qits")
		e.pin("mid", "npm", "@qits/svc-client")
		e.artifact("mid", "maven", "eu.wohlben.qits:mid-golden-masters", "2026.903.1", 38, "INGESTED")
		rel, _ := e.release("mid", "2026.908.1", 16)
		e.releasePin(rel, "npm", "@qits/svc-client", "2026.907.1")
		for _, r := range []string{"leaf-old", "leaf-new"} {
			e.repo(r, "SERVICE", "qits")
			e.pin(r, "maven", "eu.wohlben.qits:mid-golden-masters")
		}
		rel, _ = e.release("leaf-old", "2026.909.1", 10)
		e.releasePin(rel, "maven", "eu.wohlben.qits:mid-golden-masters", "2026.903.1")
		e.artifact("mid", "maven", "eu.wohlben.qits:mid-golden-masters", "2026.909.2", 9, "INGESTED")
		rel, _ = e.release("leaf-new", "2026.910.1", 8)
		e.releasePin(rel, "maven", "eu.wohlben.qits:mid-golden-masters", "2026.909.2")

		j := e.journey("lib", "2026.905.1")
		aJState(t, j, "mid", adoption.StateAdopted, "2026.908.1")
		if a := aJAdopter(t, j, "leaf-old"); a.Depth != 3 {
			t.Fatalf("leaf-old depth = %d, want 3", a.Depth)
		}
		aJState(t, j, "leaf-old", adoption.StatePending, "")
		aJState(t, j, "leaf-new", adoption.StateAdopted, "2026.910.1")
		noAdopterPredatesTheRelease(t, j, e.ago(30))
	})

	t.Run("theGitlinkHopIsUnchanged", func(t *testing.T) {
		// svc has nothing at or after its adoption but its gitlink: a gitlink consumer
		// of the adopting release still adopts, a package consumer does not.
		e := aJNew(t)
		e.repo("lib", "LIBRARY", "qits")
		e.repo("svc", "SERVICE", "qits")
		e.repo("d", "SERVICE", "qits")
		e.repo("wrapper", "SERVICE", "qits")
		e.pin("svc", "npm", "@qits/x")
		e.pin("d", "maven", gm)
		e.pin("wrapper", "gitlink", "svc")
		e.artifact("lib", "npm", "@qits/x", "2026.905.1", 30, "INGESTED")
		e.artifact("svc", "maven", gm, "2026.902.1", 40, "INGESTED")
		_, oldSha := e.release("svc", "2026.902.1", 40)
		rel, sha := e.release("svc", "2026.906.1", 20)
		e.releasePin(rel, "npm", "@qits/x", "2026.905.1")
		rel, _ = e.release("d", "2026.907.1", 10)
		e.releasePin(rel, "maven", gm, "2026.902.1")
		rel, _ = e.release("wrapper", "2026.907.2", 12)
		e.releasePin(rel, "gitlink", "svc", oldSha)
		rel, _ = e.release("wrapper", "2026.907.3", 10)
		e.releasePin(rel, "gitlink", "svc", sha[:12])

		j := e.journey("lib", "2026.905.1")
		aJState(t, j, "svc", adoption.StateAdopted, "2026.906.1")
		aJState(t, j, "d", adoption.StatePending, "")
		aJState(t, j, "wrapper", adoption.StateAdopted, "2026.907.3")
		noAdopterPredatesTheRelease(t, j, e.ago(30))
	})
}

// TestLiveEventstreamGolib20261220 seeds the shapes that showed adopters older than
// qits-eventstream-golib 2026.1220.202150 live (qits-4331).
func TestLiveEventstreamGolib20261220(t *testing.T) {
	e := aJNew(t)
	// at reads a release version YYYY.MDD.HHMMSS as the moment it names, in UTC.
	at := func(v string) time.Time {
		var y, md, hms int
		if _, err := fmt.Sscanf(v, "%d.%d.%d", &y, &md, &hms); err != nil {
			t.Fatal(err)
		}
		return time.Date(y, time.Month(md/100), md%100, hms/10000, hms/100%100, hms%100, 0, time.UTC)
	}
	artifact := func(repo, eco, name, ver string) {
		e.t.Helper()
		e.exec(`INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, 'INGESTED')`, eco, name, ver, repo, at(ver))
	}
	release := func(repo, ver string, pins ...[3]string) {
		e.t.Helper()
		id := uuid.NewString()
		sha := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")[:40]
		e.exec(`INSERT INTO mt_release (id, repository, version, sha, occurred_at, on_main) VALUES ($1, $2, $3, $4, $5, true)`,
			id, repo, ver, sha, at(ver))
		for _, p := range pins {
			e.releasePin(id, p[0], p[1], p[2])
		}
	}

	const (
		golib  = "qits.wohlben.eu/qits-eventstream-golib"
		artGM  = "eu.wohlben.qits:qits-artifacts-goservice-golden-masters"
		relImg = "qits/qits-release"
		nbb    = "qits/node-browser-base"
	)
	e.repo("qits-eventstream-golib", "LIBRARY", "qits")
	for _, r := range []string{"qits-artifacts-goservice", "qits-release-service", "qits-bootstrap-cli",
		"qits-mirror-node-daemon", "qits-build-images-oci", "qits-workspace-oci"} {
		e.repo(r, "SERVICE", "qits")
	}
	e.pin("qits-artifacts-goservice", "go", golib)
	e.pin("qits-release-service", "go", golib)
	e.pin("qits-bootstrap-cli", "maven", artGM)
	e.pin("qits-mirror-node-daemon", "maven", artGM)
	e.pin("qits-build-images-oci", "docker", relImg)
	e.pin("qits-workspace-oci", "docker", nbb)

	artifact("qits-eventstream-golib", "go", golib, "2026.1219.100000")
	artifact("qits-eventstream-golib", "go", golib, "2026.1220.202150")

	// qits-artifacts-goservice adopts at 2026.1220.204529; its golden masters were last
	// published at 2026.1219.154657.
	artifact("qits-artifacts-goservice", "maven", artGM, "2026.1219.154657")
	release("qits-artifacts-goservice", "2026.1219.154657", [3]string{"go", golib, "2026.1219.100000"})
	artifact("qits-artifacts-goservice", "docker", "qits/qits-artifacts", "2026.1220.204529")
	release("qits-artifacts-goservice", "2026.1220.204529", [3]string{"go", golib, "2026.1220.202150"})
	release("qits-bootstrap-cli", "2026.1219.190400", [3]string{"maven", artGM, "2026.1219.154657"})
	release("qits-mirror-node-daemon", "2026.1219.160451", [3]string{"maven", artGM, "2026.1219.154657"})

	// qits-release-service adopts at 2026.1220.220912 and republishes its image; build-images
	// takes it at 2026.1220.222406, but node-browser-base stays at 2026.1216.120000 until
	// 2026.1221.131731.
	artifact("qits-release-service", "docker", relImg, "2026.1220.220912")
	release("qits-release-service", "2026.1220.220912", [3]string{"go", golib, "2026.1220.202150"})
	artifact("qits-build-images-oci", "docker", nbb, "2026.1216.120000")
	release("qits-build-images-oci", "2026.1220.222406", [3]string{"docker", relImg, "2026.1220.220912"})
	release("qits-workspace-oci", "2026.1217.160147", [3]string{"docker", nbb, "2026.1216.120000"})

	j := e.journey("qits-eventstream-golib", "2026.1220.202150")
	aJState(t, j, "qits-artifacts-goservice", adoption.StateAdopted, "2026.1220.204529")
	aJState(t, j, "qits-release-service", adoption.StateAdopted, "2026.1220.220912")
	aJState(t, j, "qits-build-images-oci", adoption.StateAdopted, "2026.1220.222406")
	aJState(t, j, "qits-bootstrap-cli", adoption.StatePending, "")
	aJState(t, j, "qits-mirror-node-daemon", adoption.StatePending, "")
	aJState(t, j, "qits-workspace-oci", adoption.StatePending, "")
	noAdopterPredatesTheRelease(t, j, at("2026.1220.202150"))

	// Once build-images republishes node-browser-base, workspace-oci adopts with it.
	artifact("qits-build-images-oci", "docker", nbb, "2026.1221.131731")
	release("qits-workspace-oci", "2026.1221.133224", [3]string{"docker", nbb, "2026.1221.131731"})
	j = e.journey("qits-eventstream-golib", "2026.1220.202150")
	aJState(t, j, "qits-workspace-oci", adoption.StateAdopted, "2026.1221.133224")
	noAdopterPredatesTheRelease(t, j, at("2026.1220.202150"))
}
