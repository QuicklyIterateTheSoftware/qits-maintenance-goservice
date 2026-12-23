package contracts_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"

	"github.com/pact-foundation/pact-go/v2/matchers"
	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"

	artifactsgoldenmasters "qits.wohlben.eu/qits-artifacts-goservice-golden-masters"
	certificatesgoldenmasters "qits.wohlben.eu/qits-certificates-golden-masters"
	deploymentsgoldenmasters "qits.wohlben.eu/qits-deployments-goservice-golden-masters"
	eventsgoldenmasters "qits.wohlben.eu/qits-events-golden-masters"
	"qits.wohlben.eu/qits-eventstream-golib"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bus"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/peers"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/server"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
	observabilitygoldenmasters "qits.wohlben.eu/qits-observability-golden-masters"
	projectsgoldenmasters "qits.wohlben.eu/qits-projects-goservice-golden-masters"
	releasegoldenmasters "qits.wohlben.eu/qits-release-golden-masters"
	systemgoldenmasters "qits.wohlben.eu/qits-system-golden-masters"
)

func TestMain(m *testing.M) {
	contracts.RoleFindingsFail = true
	testkit.Main(m)
}

func start(t *testing.T) (*testkit.Env, *providerStates, func(*http.Request)) {
	env := testkit.Start(t)
	bearer := env.Idp.Mint(t, "qits:admin", "qits:system", "qits:ci-run")
	prepare := func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	return env, &providerStates{t: t, env: env}, prepare
}

// TestOpenAPI verifies that every operation in docs/openapi.yml is routed by
// server.Register and every routed method is documented.
func TestOpenAPI(t *testing.T) {
	contracts.CheckOpenAPI(t, contracts.OpenAPIOptions{
		Register: func(mux contracts.Mux) {
			server.Register(mux, server.Deps{})
		},
	})
}

// TestRoles holds the roles docs/openapi.yml names to the running service.
func TestRoles(t *testing.T) {
	env, s, _ := start(t)
	contracts.CheckRoles(t, contracts.RolesOptions{
		Golden: contracts.GoldenOptions{BaseURL: env.URL, Setup: s.setUp},
		Authorization: func(t *testing.T, roles ...string) string {
			return "Bearer " + env.Idp.Mint(t, roles...)
		},
	})
}

// TestConsumerPacts verifies every deployed consumer pact published against
// qits-maintenance-service against the Go implementation.
func TestConsumerPacts(t *testing.T) {
	env, s, prepare := start(t)
	handlers := models.StateHandlers{}
	for name, setup := range s.handlers() {
		setup := setup
		handlers[name] = func(setUp bool, _ models.ProviderState) (models.ProviderStateResponse, error) {
			if !setUp {
				env.Work.AwaitIdle()
				return nil, nil
			}
			env.Reset(t)
			return models.ProviderStateResponse(setup()), nil
		}
	}
	contracts.Verify(t, contracts.Options{
		Request: provider.VerifyRequest{
			ProviderBaseURL: env.URL,
			StateHandlers:   handlers,
			RequestFilter: func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					prepare(r)
					next.ServeHTTP(w, r)
				})
			},
		},
	})
}

const (
	peersGetClient      = "internal/peers.Client.get"
	peersPostJSONClient = "internal/peers.Client.postJSON"
	peersPostClient     = "internal/peers.Client.post"
)

func deploymentsPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, deploymentsgoldenmasters.FS, "qits-deployments-goservice")
	return gm.Pact(t, "qits-maintenance-goservice", nil,
		contracts.GoldenRow{
			Trigger:     contracts.OnOperation("listDependencyPins"),
			State:       "an application deployed in an environment",
			OperationID: "listPins",
			Client:      peersGetClient,
			Consumes:    []string{"pins[*].applicationName", "pins[*].shas[*]"},
			AnyLength:   []string{"pins[].shas"}, // active + rollback versions
			Call: func(ctx context.Context, base string, _ contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{DeploymentsURL: base}}
				_, err := c.ByApplication(ctx)
				return err
			},
		},
	)
}

func systemPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, systemgoldenmasters.FS, "qits-system-goservice")
	return gm.Pact(t, "qits-maintenance-goservice", nil,
		contracts.GoldenRow{
			Trigger:     contracts.OnOperation("getBumpStanding"),
			State:       "a target with a release lease",
			OperationID: "listTargets",
			Client:      peersGetClient,
			Consumes:    []string{"$[*].connected", "$[*].quarantined", "$[*].releaseMemory.requestsAtOnce", "$[*].releaseMemory.requestsFree", "$[*].releaseMemory.provisioned"},
			Call: func(ctx context.Context, base string, _ contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{SystemURL: base}}
				r := c.ReadCIRoom(ctx)
				if !r.Readable {
					return context.DeadlineExceeded
				}
				return nil
			},
		},
		// The runner versions whose pacts count as deployed (qits-4737).
		contracts.GoldenRow{
			Trigger:     contracts.OnOperation("listDeployedPacts"),
			State:       "targets with runner image pins exist",
			OperationID: "listRunnerImagePins",
			Client:      peersGetClient,
			Consumes:    []string{"pins[*].image", "pins[*].version"},
			AnyLength:   []string{"pins"}, // one per image and tag the targets keep
			Call: func(ctx context.Context, base string, _ contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{SystemURL: base}}
				_, err := c.RunnerVersions(ctx)
				return err
			},
		},
	)
}

// observabilityPact is the memory report the memory-limit decisions read
// (qits-3831), from the golden masters qits-observability-goservice-rr-61
// published. It binds what the Go kit can express of that recording: the
// recording's second service answers workingSetPeakBytes, limitBytes and
// firstSeenAt as null where the first answers values, and the kit cannot yet
// bind a leaf that is null in some elements of an array. Those three fields
// are read (peers.Client.MemoryReport takes null as unknown) but not bound
// until qits-observability records a state where every service sets them.
func observabilityPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, observabilitygoldenmasters.FS, "qits-observability-goservice")
	return gm.Pact(t, "qits-maintenance-goservice", nil,
		contracts.GoldenRow{
			Trigger:     contracts.OnOperation("getMemoryLimits"),
			State:       "daily memory of two platform services",
			OperationID: "getMemoryReport",
			Client:      peersGetClient,
			Query:       map[string]string{"days": strconv.Itoa(memlimit.ReportDays)},
			Consumes: []string{
				"days", "from", "until",
				"services[].service", "services[].peakBytes", "services[].oomKills", "services[].limitHits",
				"services[].versions[].version", "services[].versions[].peakBytes",
				"services[].versions[].oomKills", "services[].versions[].limitHits",
				"services[].versions[].firstDay", "services[].versions[].lastDay",
				"services[].daily[].day", "services[].daily[].peakBytes",
				"services[].daily[].oomKills", "services[].daily[].limitHits",
			},
			AnyLength: []string{"services[].versions", "services[].daily"},
			Call: func(ctx context.Context, base string, _ contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{ObservabilityURL: base}}
				_, err := c.MemoryReport(ctx, memlimit.ReportDays)
				return err
			},
		},
	)
}

// releasePact is the memory-limit triggers' ask (qits-3831): regenerate's
// door for the memory-limit kind on a repository's open request, which
// qits-release stores as the request's ask. Recorded by qits-release-service
// in the state "a release request not yet asked for a memory limit"; the
// trigger reads the status only (202 taken, 409 why not).
func releasePact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, releasegoldenmasters.FS, "qits-release-service")
	return gm.Pact(t, "qits-maintenance-goservice", nil,
		contracts.GoldenRow{
			Trigger:     contracts.OnEvent("DeploymentActive"),
			State:       "a release request not yet asked for a memory limit",
			OperationID: "rerunReleaseRequestAutomation",
			Client:      peersPostClient,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{ReleaseURL: base}}
				a := c.AskMemoryLimit(ctx, op.Params["repoId"], op.Params["requestId"])
				if a.Status != http.StatusAccepted {
					return fmt.Errorf("the memory-limit ask answered %d: %s", a.Status, a.Message)
				}
				return nil
			},
		},
	)
}

// artifactsPact is the SBOM check's daemon presence probe (qits-4321): the
// qits-artifacts browse listing of a daemon's stored versions, never the binary.
func artifactsPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, artifactsgoldenmasters.FS, "qits-artifacts-goservice")
	return gm.Pact(t, "qits-maintenance-goservice", nil,
		contracts.GoldenRow{
			Trigger:     contracts.OnOperation("runSbomCheck"),
			State:       "a daemon with two versions",
			OperationID: "listDaemonVersions",
			Client:      peersGetClient,
			Consumes:    []string{"versions[*].version"},
			AnyLength:   []string{"versions"}, // GC keeps a few per daemon; none is a valid answer
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{ArtifactsURL: base, DaemonRepository: op.Params["repository"]}}
				_, err := c.PresentVersions(ctx, "daemon", op.Params["daemon"])
				return err
			},
		},
	)
}

func projectsPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, projectsgoldenmasters.FS, "qits-projects-goservice")
	trigger := contracts.OnOperation("runSbomCheck")
	const createState = "a project exists"
	op, err := gm.Operation(createState, "createWork")
	if err != nil {
		t.Fatal(err)
	}
	createBody, err := json.Marshal(map[string]any{
		"archetype":   "TICKET",
		"project":     matchers.FromProviderState(op.Expression("{projectId}"), op.Params["projectId"]),
		"ticketType":  "MAINTENANCE",
		"title":       "Missing SBOM for maven eu.wohlben.qits:contract-no-sbom",
		"impetus":     "eu.wohlben.qits:contract-no-sbom 1.0.0 is in qits-artifacts with no usable SBOM (MISSING).",
		"description": "SBOM is missing in qits-artifacts.",
	})
	if err != nil {
		t.Fatal(err)
	}
	commentBody, _ := json.Marshal(map[string]string{"body": "Still missing SBOM for 2026.1001.1."})
	return gm.Pact(t, "qits-maintenance-goservice", nil,
		contracts.GoldenRow{
			Trigger:     contracts.OnOperation("getBumpStanding"),
			State:       createState,
			OperationID: "listProjects",
			Client:      peersGetClient,
			Consumes:    []string{"entries[*].project.id", "entries[*].project.slug", "entries[*].project.name"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{ProjectsURL: base}}
				ids, err := c.ProjectIDs(ctx, op.Params["projectId"])
				if err == nil && len(ids) != 1 {
					err = fmt.Errorf("found %d projects, want 1", len(ids))
				}
				return err
			},
		},
		contracts.GoldenRow{
			Trigger:     contracts.OnOperation("listLatestAdoption"),
			State:       createState,
			OperationID: "listProjects",
			Client:      peersGetClient,
			Consumes:    []string{"entries[*].project.id", "entries[*].project.slug", "entries[*].project.name"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{ProjectsURL: base}}
				ids, err := c.ProjectIDs(ctx, op.Params["projectId"])
				if err == nil && len(ids) != 1 {
					err = fmt.Errorf("found %d projects, want 1", len(ids))
				}
				return err
			},
		},
		contracts.GoldenRow{
			Trigger:     trigger,
			State:       createState,
			OperationID: "createWork",
			Client:      peersPostJSONClient,
			Consumes:    []string{"id", "qualifiedId", "status"},
			Body:        createBody,
			BodyType:    "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{ProjectsURL: base}}
				_, err := c.Create(ctx, op.Params["projectId"],
					"Missing SBOM for maven eu.wohlben.qits:contract-no-sbom",
					"eu.wohlben.qits:contract-no-sbom 1.0.0 is in qits-artifacts with no usable SBOM (MISSING).",
					"SBOM is missing in qits-artifacts.")
				return err
			},
		},
		contracts.GoldenRow{
			Trigger:     trigger,
			State:       "a ticket with a comment",
			OperationID: "addWorkComment",
			Client:      peersPostJSONClient,
			Body:        commentBody,
			BodyType:    "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{ProjectsURL: base}}
				return c.Comment(ctx, op.Params["qualifiedId"], "Still missing SBOM for 2026.1001.1.")
			},
		},
	)
}

func ownPacts(t *testing.T) []contracts.ConsumerPact {
	return []contracts.ConsumerPact{
		contracts.IdpPact(t, idpgoldenmasters.FS, contracts.IdpCalls{
			Discover:          auth.PactDiscover,
			JWKS:              auth.PactJWKS,
			Mint:              auth.PactMint,
			Grant:             auth.PactGrant,
			IntrospectToken:   auth.PactIntrospectToken,
			IntrospectSession: auth.PactIntrospectSession,
		}),
		contracts.CertificatesPact(t, certificatesgoldenmasters.FS, contracts.CertificatesCalls{
			Fetch: tlscert.PactFetch,
		}),
		contracts.EventsPact(t, eventsgoldenmasters.FS, contracts.EventsCalls{
			Publish:  eventstream.PactPublish,
			Body:     eventstream.PactEventBody,
			Newest:   eventstream.PactNewest,
			After:    eventstream.PactAfter,
			PageSize: eventstream.PactPageSize,
			Listeners: []contracts.CatchUpListener{
				{ConsumerID: bus.ConsumerInternalLatest, Names: []string{"SoftwareRelease"}},
				{ConsumerID: bus.ConsumerBranchTracking, Names: []string{"SCMPush", "SCMBranchCreated", "SCMBranchDeleted", "SCMRelease"}},
				{ConsumerID: bus.ConsumerReleaseFinalized, Names: []string{"ReleaseRequestStateChanged"}},
				{ConsumerID: bus.ConsumerReleaseReleased, Names: []string{"ReleaseRequestStateChanged"}},
				{ConsumerID: bus.ConsumerRepositoryLifecycle, Names: []string{"RepositoryArchived", "RepositoryRenamed", "RepositoryDeleted", "RepositoryUnarchived"}},
				{ConsumerID: bus.ConsumerCertificates, Names: []string{tlscert.EventIssued, tlscert.EventExpiring}},
				{ConsumerID: bus.ConsumerMemoryLimit, Names: []string{"DeploymentActive"}},
				{ConsumerID: bus.ConsumerReleaseLedger, Names: []string{"SCMRelease"}},
			},
		}),
		deploymentsPact(t),
		systemPact(t),
		projectsPact(t),
		observabilityPact(t),
		releasePact(t),
		artifactsPact(t),
	}
}

func TestOwnPacts(t *testing.T) {
	for _, p := range ownPacts(t) {
		p.Run(t)
	}
}

func TestEveryCallHasAPact(t *testing.T) {
	contracts.Guard(t, contracts.GuardOptions{
		Pacts: ownPacts(t),
	})
}
