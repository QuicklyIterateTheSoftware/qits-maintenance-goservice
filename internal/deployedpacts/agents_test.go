package deployedpacts_test

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/deployedpacts"
)

// The nodes' agents (qits-5155): the agent is a consumer in its provider's own
// repository, released with its image and updated later than the service.
const (
	nodesControl = "nodes-control-goservice"
	oldAgent     = "2026.1222.1"
	newAgent     = "2026.1223.6"
)

// A provider and its deployed consumer that have nothing to do with the nodes.
const (
	otherProvider = "qits-egress-service"
	otherConsumer = "qits-other-service"
)

// newOtherFixture has otherConsumer deployed at newAgent, with two versions of
// its pact against otherProvider.
func newOtherFixture(t *testing.T) *fixture {
	f := newFixture(t)
	f.repo(otherConsumer, sp("p"), nil, "OK")
	f.edges(otherConsumer, otherProvider)
	f.deploy(otherConsumer, "qits-other", newAgent)
	for _, ver := range []string{"2026.1129.1", "2026.1223.5"} {
		f.seedPact(otherConsumer, otherProvider, ver, []row{
			uiRow("other", "lease", "", "GET", "/egress/api/credentials", "getCredential", "a credential")})
	}
	f.releaseProviders(otherConsumer, newAgent, otherProvider)
	return f
}

// servedPacts are the pacts a release of otherProvider is held to.
func servedPacts(t *testing.T, f *fixture) map[string][]string {
	t.Helper()
	got, err := f.svc.Of(f.ctx, otherProvider)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, p := range got.Pacts {
		out[p.ConsumerRepository+"@"+p.PactVersion] = p.DeployedVersions
	}
	return out
}

type fakeAgents struct {
	versions []string
	err      error
	hangs    bool
	calls    int
}

func (f *fakeAgents) NodeAgentVersions(ctx context.Context) (map[string][]string, error) {
	f.calls++
	if f.hangs {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.err != nil {
		return nil, f.err
	}
	// Another image is none of this service's business.
	return map[string][]string{deployedpacts.NodeAgentImage: f.versions, "qits/other": {oldAgent}}, nil
}

// newAgentFixture has the control service deployed at newAgent, two versions of
// its agent's pact, and another provider that must never notice any of it.
func newAgentFixture(t *testing.T, agents *fakeAgents) (*fixture, *bytes.Buffer) {
	f := newOtherFixture(t)
	f.repo(nodesControl, sp("nodes"), nil, "OK")
	f.edges(nodesControl, nodesControl)
	f.deploy(nodesControl, "nodes-control", newAgent)
	for _, ver := range []string{"2026.1129.1", "2026.1223.5"} {
		f.seedPact(nodesControl, nodesControl, ver, []row{uiRow("agent", "report", "", "PUT", "/nodes/api/agent/report", "putAgentReport", "nodes")})
	}
	for _, ver := range []string{oldAgent, newAgent} {
		f.releaseProviders(nodesControl, ver, nodesControl)
	}
	f.svc.Agents = agents
	var logged bytes.Buffer
	f.svc.Log = slog.New(slog.NewTextHandler(&logged, nil))
	return f, &logged
}

// agentPacts are the pacts a release of the control service is held to; the
// other provider's must be there each time.
func agentPacts(t *testing.T, f *fixture) map[string][]string {
	t.Helper()
	if got := servedPacts(t, f); !reflect.DeepEqual(got, map[string][]string{otherConsumer + "@2026.1223.5": {newAgent}}) {
		t.Fatalf("the other provider's pacts = %v", got)
	}
	got, err := f.svc.Of(f.ctx, nodesControl)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, p := range got.Pacts {
		out[p.PactVersion] = p.DeployedVersions
	}
	return out
}

var (
	bothAgents   = map[string][]string{"2026.1129.1": {oldAgent}, "2026.1223.5": {newAgent}}
	deployedOnly = map[string][]string{"2026.1223.5": {newAgent}}
)

func TestAnAgentInUseCountsAsDeployedUntilNoNodeRunsIt(t *testing.T) {
	agents := &fakeAgents{versions: []string{oldAgent, oldAgent, newAgent, "dev"}}
	f, _ := newAgentFixture(t, agents)
	if got := agentPacts(t, f); !reflect.DeepEqual(got, bothAgents) {
		t.Fatalf("pacts = %v, want %v", got, bothAgents)
	}
	// The keep-set holds the old agent's pact, or the gc would delete it.
	pins, err := f.svc.DeployedPactPins(f.ctx, f.deployed.byApp)
	if err != nil {
		t.Fatal(err)
	}
	kept := false
	for _, p := range pins {
		kept = kept || p.Provider == nodesControl && p.PactVersion == "2026.1129.1"
	}
	if !kept {
		t.Fatalf("pins = %+v", pins)
	}
	agents.versions = []string{newAgent}
	if got := agentPacts(t, f); !reflect.DeepEqual(got, deployedOnly) {
		t.Fatalf("no node runs %s: pacts = %v", oldAgent, got)
	}
}

func TestKnownAgentsKeepCountingWhileTheControlServiceIsAway(t *testing.T) {
	agents := &fakeAgents{versions: []string{oldAgent}}
	f, logged := newAgentFixture(t, agents)
	agentPacts(t, f)
	agents.err = errBoom
	if got := agentPacts(t, f); !reflect.DeepEqual(got, bothAgents) {
		t.Fatalf("pacts = %v, want %v", got, bothAgents)
	}
	if !strings.Contains(logged.String(), "keep counting") || !strings.Contains(logged.String(), oldAgent) {
		t.Fatalf("log = %s", logged)
	}
	// Only an answer ends it, also an empty one, and that lasts too.
	agents.err, agents.versions = nil, nil
	agentPacts(t, f)
	agents.err = errBoom
	if got := agentPacts(t, f); !reflect.DeepEqual(got, deployedOnly) {
		t.Fatalf("after an answer without agents: pacts = %v", got)
	}
}

func TestAControlServiceThatNeverAnsweredFailsNothing(t *testing.T) {
	f, logged := newAgentFixture(t, &fakeAgents{err: errBoom})
	if got := agentPacts(t, f); !reflect.DeepEqual(got, deployedOnly) {
		t.Fatalf("pacts = %v", got)
	}
	if !strings.Contains(logged.String(), "never answered") {
		t.Fatalf("log = %s", logged)
	}
}

func TestAControlServiceThatHangsIsNotWaitedFor(t *testing.T) {
	f, _ := newAgentFixture(t, &fakeAgents{hangs: true})
	began := time.Now()
	if _, err := f.svc.Of(f.ctx, nodesControl); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > deployedpacts.NodeAgentsWithin+3*time.Second {
		t.Fatalf("it took %s", took)
	}
}

// A platform without the project nodes: nobody publishes the image, so nobody
// is asked and nothing is logged.
func TestAPlatformWithoutNodesIsNotAsked(t *testing.T) {
	f := newOtherFixture(t)
	agents := &fakeAgents{err: errBoom}
	var logged bytes.Buffer
	f.svc.Agents, f.svc.Log = agents, slog.New(slog.NewTextHandler(&logged, nil))
	if got := servedPacts(t, f); len(got) != 1 || agents.calls != 0 || logged.Len() != 0 {
		t.Fatalf("pacts = %v, asked %d times, log = %s", got, agents.calls, logged.String())
	}
}

// Losing what is known must not pass for "no agent runs".
func TestKnownAgentsThatCannotBeReadAreAnError(t *testing.T) {
	f, _ := newAgentFixture(t, &fakeAgents{err: errBoom})
	f.failOn("GetReportedVersions")
	if _, err := f.svc.Of(f.ctx, nodesControl); err == nil {
		t.Fatal("no error")
	}
}
