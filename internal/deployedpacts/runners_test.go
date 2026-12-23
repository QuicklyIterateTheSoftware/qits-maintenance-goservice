package deployedpacts_test

import (
	"bytes"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/deployedpacts"
)

// The target runners (qits-4737): no application of qits-deployments and no
// maven or npm pin, only an image qits-system starts on the targets.
const (
	runnerProvider  = "qits-egress-service"
	javaRunner      = "qits-system-runner-daemon"
	goRunner        = "qits-system-runner-godaemon"
	javaRunnerImage = "qits/qits-system-runner"
	goRunnerImage   = "qits/qits-system-runner-go"
)

// newRunnerFixture has both runners with a pact against runnerProvider and
// their images; byImage is what qits-system lists.
func newRunnerFixture(t *testing.T, byImage map[string][]string) *fixture {
	f := newFixture(t)
	for repo, image := range map[string]string{javaRunner: javaRunnerImage, goRunner: goRunnerImage} {
		f.repo(repo, sp("p"), nil, "OK")
		f.edges(repo, runnerProvider)
		f.artifact("docker", image, "2026.1223.9", sp(repo), released)
		f.seedPact(repo, runnerProvider, "2026.1129.1", []row{
			uiRow("runner", "lease", "", "GET", "/egress/api/credentials", "getCredential", "a credential")})
		f.seedPact(repo, runnerProvider, "2026.1223.5", []row{
			uiRow("runner", "lease", "", "GET", "/egress/api/credentials", "getCredential", "a credential")})
		for _, ver := range byImage[image] {
			f.releaseProviders(repo, ver, runnerProvider)
		}
	}
	f.svc.Runners = &fakeRunners{byImage: byImage}
	return f
}

func servedPacts(t *testing.T, f *fixture) map[string][]string {
	t.Helper()
	got, err := f.svc.Of(f.ctx, runnerProvider)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, p := range got.Pacts {
		out[p.ConsumerRepository+"@"+p.PactVersion] = p.DeployedVersions
	}
	return out
}

func TestRunnerVersionsCountAsDeployed(t *testing.T) {
	cases := []struct {
		name    string
		byImage map[string][]string
		want    map[string][]string
	}{
		// The pact is older than the image: published only when it changed.
		{"the Java runner that runs", map[string][]string{javaRunnerImage: {"2026.1222.1"}},
			map[string][]string{javaRunner + "@2026.1129.1": {"2026.1222.1"}}},
		{"the Go runner that runs", map[string][]string{goRunnerImage: {"2026.1222.2"}},
			map[string][]string{goRunner + "@2026.1129.1": {"2026.1222.2"}}},
		{"one version runs and the next is pinned", map[string][]string{javaRunnerImage: {"2026.1222.1", "2026.1223.6"}},
			map[string][]string{javaRunner + "@2026.1129.1": {"2026.1222.1"}, javaRunner + "@2026.1223.5": {"2026.1223.6"}}},
		{"a version listed twice counts once", map[string][]string{goRunnerImage: {"2026.1223.6", "2026.1223.6"}},
			map[string][]string{goRunner + "@2026.1223.5": {"2026.1223.6"}}},
		{"a runner older than every pact names none", map[string][]string{javaRunnerImage: {"2026.1101.1"}},
			map[string][]string{}},
		{"a tag that is no version names none", map[string][]string{javaRunnerImage: {"latest"}},
			map[string][]string{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := servedPacts(t, newRunnerFixture(t, c.byImage)); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("pacts = %v, want %v", got, c.want)
			}
		})
	}
}

// qits-system lists a running version under both images when it is not the
// target's pin; the repository without that release has no tag to read.
func TestARunnerVersionOfTheOtherImageIsNotCounted(t *testing.T) {
	const ver = "2026.1222.1"
	f := newRunnerFixture(t, map[string][]string{})
	f.svc.Runners = &fakeRunners{byImage: map[string][]string{javaRunnerImage: {ver}, goRunnerImage: {ver}}}
	f.releaseProviders(javaRunner, ver, runnerProvider)
	f.git.blobs[goRunner+"@refs/tags/"+ver] = deployedpacts.BlobLookup{Absent: true}
	want := map[string][]string{javaRunner + "@2026.1129.1": {ver}}
	if got := servedPacts(t, f); !reflect.DeepEqual(got, want) {
		t.Fatalf("pacts = %v, want %v", got, want)
	}
}

func TestARunnerImageNobodyPublishesIsLoggedAndNamesNothing(t *testing.T) {
	f := newRunnerFixture(t, map[string][]string{"qits/unheard-of": {"2026.1222.1"}, javaRunnerImage: {"2026.1222.1"}})
	var logged bytes.Buffer
	f.svc.Log = slog.New(slog.NewTextHandler(&logged, nil))
	want := map[string][]string{javaRunner + "@2026.1129.1": {"2026.1222.1"}}
	if got := servedPacts(t, f); !reflect.DeepEqual(got, want) {
		t.Fatalf("pacts = %v, want %v", got, want)
	}
	if !strings.Contains(logged.String(), "qits/unheard-of") || strings.Contains(logged.String(), javaRunnerImage) {
		t.Fatalf("log = %s", logged.String())
	}
}

func TestRunnersInTheOtherAnswers(t *testing.T) {
	const ver = "2026.1222.1"
	f := newRunnerFixture(t, map[string][]string{javaRunnerImage: {ver}, goRunnerImage: {ver}})

	inter, err := f.svc.Interactions(f.ctx, runnerProvider)
	if err != nil || len(inter.Pacts) != 2 || len(inter.Pacts[0].Interactions) != 1 {
		t.Fatalf("interactions = %+v (%v)", inter, err)
	}
	for _, runner := range []string{javaRunner, goRunner} {
		traces, err := f.svc.Traces(f.ctx, runner, "")
		if err != nil || len(traces.Traces) != 1 || len(traces.Traces[0].Calls) != 1 || traces.Traces[0].Calls[0].Provider != runnerProvider {
			t.Fatalf("traces of %s = %+v (%v)", runner, traces, err)
		}
	}
	// The keep-set holds the pact jars, or the gc would delete what a build fetches.
	pins, err := f.svc.DeployedPactPins(f.ctx, nil)
	if err != nil || len(pins) != 2 || pins[0].PactVersion != "2026.1129.1" {
		t.Fatalf("pins = %+v (%v)", pins, err)
	}
}

func TestUnreadableRunnersAreARefusal(t *testing.T) {
	f := newRunnerFixture(t, nil)
	f.svc.Runners = &fakeRunners{err: errBoom}
	_, err := f.svc.Of(f.ctx, runnerProvider)
	requireDomainError(t, err, deployedpacts.ErrSystemDown, "boom")
	_, err = f.svc.Interactions(f.ctx, runnerProvider)
	requireDomainError(t, err, deployedpacts.ErrSystemDown, "boom")
	_, err = f.svc.Traces(f.ctx, javaRunner, "")
	requireDomainError(t, err, deployedpacts.ErrSystemDown, "boom")
	_, err = f.svc.DeployedPactPins(f.ctx, nil)
	requireDomainError(t, err, deployedpacts.ErrSystemDown, "boom")
}
