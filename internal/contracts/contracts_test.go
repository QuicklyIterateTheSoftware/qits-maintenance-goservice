package contracts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/pact-foundation/pact-go/v2/matchers"
	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"

	artifactsgoldenmasters "qits.wohlben.eu/qits-artifacts-goservice-golden-masters"
	certificatesgoldenmasters "qits.wohlben.eu/qits-certificates-golden-masters"
	deploymentsgoldenmasters "qits.wohlben.eu/qits-deployments-goservice-golden-masters"
	eventsgoldenmasters "qits.wohlben.eu/qits-events-golden-masters"
	"qits.wohlben.eu/qits-eventstream-golib"
	githostgoldenmasters "qits.wohlben.eu/qits-githost-golden-masters"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bus"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	nodescontrol "qits.wohlben.eu/qits-maintenance-goservice/internal/contracts/foreign/nodes-control-goservice"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/deployedpacts"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/peers"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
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
			s.reset(t)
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

// nodesControlPact is the read of the agent versions whose pacts count as
// deployed (qits-5155). The provider is of the project nodes, so the pact is
// written from a committed copy of its golden masters (qits-5163).
func nodesControlPact(t *testing.T) contracts.ConsumerPact {
	return contracts.MustReadGoldenMasters(t, nodescontrol.FS, "nodes-control-goservice").Pact(t, "qits-maintenance-goservice", nil,
		contracts.GoldenRow{
			Trigger:        contracts.OnOperation("listDeployedPacts"),
			State:          "nodes, asked by an admin",
			OperationID:    "listAgentPins",
			Client:         peersGetClient,
			RequestHeaders: map[string]string{"Authorization": "{authorization}"},
			Consumes:       []string{"pins[*].image", "pins[*].version"},
			AnyLength:      []string{"pins"}, // one per version in use
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &peers.Client{HTTP: &http.Client{Transport: withAuthorization(op.Params["authorization"])}, Cfg: config.Config{NodesURL: base}}
				got, err := c.NodeAgentVersions(ctx)
				if err == nil && len(got[deployedpacts.NodeAgentImage]) == 0 {
					err = fmt.Errorf("the agents read %v", got)
				}
				return err
			},
		},
	)
}

// withAuthorization sends every request with this Authorization.
type withAuthorization string

func (a withAuthorization) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", string(a))
	return http.DefaultTransport.RoundTrip(r)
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

// githostPact is what a scan reads of the githost: the catalog, whose ids the
// inventory stores and later asks qits-release with, a tree with
// its head, and whether main holds a release's commit. Every question names the
// project by its slug and the repository by its name. Read but not bound: a
// submodule entry's sha, as the Go kit cannot bind a key that only some
// elements of an array have.
func githostPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, githostgoldenmasters.FS, "qits-githost-goservice")
	scans := contracts.OnOperation("requestScan")
	client := func(base string) *peers.Client {
		return &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{GithostURL: base}}
	}
	return gm.Pact(t, "qits-maintenance-goservice", nil,
		contracts.GoldenRow{
			Trigger:     scans,
			State:       "a project with a wrapper repository",
			OperationID: "listRepositoryRecords",
			Client:      peersGetClient,
			Consumes: []string{
				"repositories[].id", "repositories[].name", "repositories[].projectSlug", "repositories[].archetype",
				"repositories[].mainBranch", "repositories[].declared", "repositories[].archived",
			},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				list, err := client(base).ListRepositories(ctx)
				if err != nil {
					return err
				}
				for _, e := range list {
					if e.CatalogID == "" || e.Name == "" {
						return fmt.Errorf("a catalog row lost its id or its name: %+v", e)
					}
					if e.ProjectSlug != op.Params["projectSlug"] {
						return fmt.Errorf("a catalog row lost its project's slug: %+v", e)
					}
				}
				if len(list) == 0 {
					return errors.New("the catalog reads as empty")
				}
				return nil
			},
		},
		contracts.GoldenRow{
			Trigger:     scans,
			State:       "a wrapper repository with a submodule, asked for by its project's slug",
			OperationID: "getRootTree",
			Variant:     "entries",
			Client:      peersGetClient,
			Consumes:    []string{"entries[].path", "entries[].type"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				entries, err := client(base).ListTree(ctx, op.Params["projectSlug"], op.Params["repoName"], op.Params["rev"])
				if err == nil && (len(entries) != 2 || entries[0].Path == "" || entries[0].Type == "") {
					err = fmt.Errorf("the tree reads %+v", entries)
				}
				return err
			},
		},
		contracts.GoldenRow{
			Trigger:      scans,
			State:        "a repository with files on main, asked for by its name",
			OperationID:  "getRootTree",
			Variant:      "head",
			Client:       peersGetClient,
			ReadsHeaders: []string{"Git-Commit-Sha"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := client(base).HeadSha(ctx, op.Params["projectSlug"], op.Params["repoName"], op.Params["sha"])
				return err
			},
		},
		contracts.GoldenRow{
			Trigger:     scans,
			State:       "a repository with files on main, asked for by its name",
			OperationID: "getBlob",
			Client:      peersGetClient,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				b := client(base).ReadBlob(ctx, op.Params["projectSlug"], op.Params["repoName"], op.Params["rev"], op.Params["path"])
				if !b.Found {
					return fmt.Errorf("the file reads as missing: %+v", b)
				}
				return nil
			},
		},
		contracts.GoldenRow{
			Trigger:     scans,
			State:       "a repository whose main contains a commit, asked for by its name",
			OperationID: "containsCommit",
			Client:      peersGetClient,
			Consumes:    []string{"contains"},
			Exact:       []string{"contains"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				held, err := client(base).Contains(ctx, op.Params["projectSlug"], op.Params["repoName"], op.Params["commit"], op.Params["in"])
				if err == nil && !held {
					err = errors.New("main reads as without the commit")
				}
				return err
			},
		},
	)
}

// releasePact is what the keep-set reads of qits-release, a project's open requests
// (qits-5370), and what the bump dispatch and the memory-limit triggers (qits-3831)
// use of it: a repository's open requests, the ask for one, whose
// qualified id both store, and the memory-limit ask on it, of which only the status is read
// (202 taken, 409 why not).
//
// Not bound, for want of a recording of this listing: a request that is placed
// (its placement.node is null here) and a released one with its quality gates. The
// memory-limit ask names its request by the UUID the recording has in its path,
// where the service sends the qualified id (qits-4926); qits-release takes both.
func releasePact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, releasegoldenmasters.FS, "qits-release-service")
	client := func(base string) *peers.Client {
		return &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{ReleaseURL: base}}
	}
	dispatch, deployed := contracts.OnSchedule("bump.Dispatcher.Tick"), contracts.OnEvent("DeploymentActive")
	listing := func(trigger contracts.Trigger) contracts.GoldenRow {
		return contracts.GoldenRow{
			Trigger:     trigger,
			State:       "a folded release request with two branches",
			OperationID: "listRepositoryReleaseRequests",
			Client:      peersGetClient,
			Consumes: []string{"requests[].qualifiedId", "requests[].state", "requests[].createdAt", "requests[].placement.node",
				"requests[].pipeline.phases[].phase", "requests[].pipeline.phases[].state"},
			AnyLength: []string{"requests[].pipeline.phases"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				l := client(base).ListRequests(ctx, op.Params["repoId"])
				if !l.Readable || len(l.Requests) != 1 || l.Requests[0].ID == "" || !l.Requests[0].Open || l.Requests[0].Placed || l.Requests[0].OpenedAt.IsZero() {
					return fmt.Errorf("the listing reads %+v", l)
				}
				return nil
			},
		}
	}
	// The folds whose pins the keep-set holds (qits-5370).
	folds := func(operation string) contracts.GoldenRow {
		return contracts.GoldenRow{
			Trigger:     contracts.OnOperation(operation),
			State:       "a release request whose running build step counted a part of its tests",
			OperationID: "listProjectReleaseRequests",
			Client:      peersGetClient,
			Consumes:    []string{"requests[].qualifiedId", "requests[].repoName", "requests[].state", "requests[].mergedSha"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				l, err := client(base).ProjectRequests(ctx, op.Params["projectId"])
				if err != nil {
					return err
				}
				if len(l) != 1 || l[0].QualifiedID == "" || l[0].Repository == "" || l[0].State == "" || l[0].MergedSha == "" {
					return fmt.Errorf("the project's listing reads %+v", l)
				}
				return nil
			},
		}
	}
	asked := func(o bump.RequestOutcome) error {
		if o.Outcome != "REQUESTED" || o.RequestID == "" || o.Placement == "" {
			return fmt.Errorf("the ask reads %+v", o)
		}
		return nil
	}
	const bumpState, branchState = "a repository with a dependency bump to release", "a repository with a branch to release"
	ask := func(state string) (body struct {
		Branch   string           `json:"branch"`
		Priority string           `json:"priority"`
		Changes  []pending.Change `json:"changes,omitempty"`
		// Automatic is OpenMainOnly's mark (qits-5142).
		Automatic bool `json:"automatic,omitempty"`
	}) {
		op, err := gm.Operation(state, "createReleaseRequest")
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(op.Body, &body); err != nil {
			t.Fatal(err)
		}
		body.Priority = "LOWEST"
		return body
	}
	bumps, branch := ask(bumpState), ask(branchState)
	branch.Automatic = true
	bumpBody, _ := json.Marshal(bumps)
	branchBody, _ := json.Marshal(branch)
	return gm.Pact(t, "qits-maintenance-goservice", nil,
		listing(contracts.OnOperation("getBumpStanding")),
		listing(dispatch),
		listing(deployed),
		folds("listDependencyPins"),
		folds("listImagePins"),
		contracts.GoldenRow{
			Trigger:     dispatch,
			State:       bumpState,
			OperationID: "createReleaseRequest",
			Client:      peersPostJSONClient,
			Consumes:    []string{"request.qualifiedId", "placement.outcome"},
			Body:        bumpBody,
			BodyType:    "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return asked(client(base).RequestMainOnly(ctx, op.Params["repoId"], bumps.Branch, bumps.Changes))
			},
		},
		// The room for the bumps, on every node in whichever home (qits-5764, qits-6127).
		contracts.GoldenRow{
			Trigger:     contracts.OnOperation("getBumpStanding"),
			State:       "nodes that take release requests, one of them full and one away",
			OperationID: "listReleaseNodes",
			Client:      peersGetClient,
			Consumes: []string{
				"typicalMb", "beginMb",
				"nodes[].node", "nodes[].takesRequests", "nodes[].reason",
				"nodes[].atMost", "nodes[].fits", "nodes[].running", "nodes[].freeMb",
			},
			// A node that takes requests has no reason: each element as it is.
			KeepsElements: []string{"nodes"},
			Call: func(ctx context.Context, base string, _ contracts.Operation) error {
				r := client(base).ReadCIRoom(ctx)
				if !r.Readable || r.TypicalMB <= 0 || r.BeginMB <= 0 || len(r.Targets) != 3 {
					return fmt.Errorf("the room reads %+v", r)
				}
				full, takes, away := r.Targets[0], r.Targets[1], r.Targets[2]
				if full.TakesRequests || full.Reason == "" || full.Fits != 0 || full.AtMost == 0 || full.Running == 0 || full.FreeMB != 0 ||
					!takes.TakesRequests || takes.Reason != "" || takes.Fits == 0 || takes.FreeMB <= 0 ||
					away.TakesRequests || away.Reason == "" || away.AtMost != 0 || away.FreeMB != 0 {
					return fmt.Errorf("the nodes read %+v", r.Targets)
				}
				return nil
			},
		},
		// Per-repository learned historical build memory for bump packing (qits-6127).
		contracts.GoldenRow{
			Trigger:     contracts.OnOperation("getBumpStanding"),
			State:       "repositories with measured build memory",
			OperationID: "listRepositoryBuildMemory",
			Client:      peersGetClient,
			Consumes:    []string{"typicalMb", "repositories[*].repoId", "repositories[*].memoryMb"},
			AnyLength:   []string{"repositories"},
			Call: func(ctx context.Context, base string, _ contracts.Operation) error {
				bm := client(base).ReadBuildMemory(ctx)
				if !bm.Readable || bm.TypicalMB <= 0 || len(bm.ByRepoID) == 0 {
					return fmt.Errorf("the build memory reads %+v", bm)
				}
				return nil
			},
		},
		contracts.GoldenRow{
			Trigger:     deployed,
			State:       branchState,
			OperationID: "createReleaseRequest",
			Client:      peersPostJSONClient,
			Consumes:    []string{"request.qualifiedId", "placement.outcome"},
			Body:        branchBody,
			BodyType:    "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return asked(client(base).OpenMainOnly(ctx, op.Params["repoId"], branch.Branch))
			},
		},
		contracts.GoldenRow{
			Trigger:     deployed,
			State:       "a release request not yet asked for a memory limit",
			OperationID: "rerunReleaseRequestAutomation",
			Client:      peersPostClient,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				a := client(base).AskMemoryLimit(ctx, op.Params["repoId"], op.Params["requestId"])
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
	// The check names the project by its slug. No state that records createWork
	// has it as a parameter, and the door takes both.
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
	// The issue as the dispatch words it: a usual one, and the longest that it can be (qits-5844).
	issueSince := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
	issue := func(variant, title, text string) contracts.GoldenRow {
		body, err := json.Marshal(map[string]any{
			"archetype":   "ISSUE",
			"project":     matchers.FromProviderState(op.Expression("{projectId}"), op.Params["projectId"]),
			"title":       title,
			"description": text,
		})
		if err != nil {
			t.Fatal(err)
		}
		return contracts.GoldenRow{
			Trigger:     contracts.OnSchedule("bump.Dispatcher.Tick"),
			State:       createState,
			OperationID: "createWork",
			Variant:     variant,
			Client:      peersPostJSONClient,
			Consumes:    []string{"qualifiedId"},
			Body:        body,
			BodyType:    "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{ProjectsURL: base}}
				_, err := c.OpenIssue(ctx, op.Params["projectId"], title, text)
				return err
			},
		}
	}
	issueTitle, issueText := bump.StandstillIssue("qits-ci-service", 2, issueSince,
		"qits-release does not say which nodes have room", "qits-release answered 503")
	longTitle, longText := bump.StandstillIssue(strings.Repeat("long-name-", 9), 999, issueSince,
		"for the first, qits-release did not take its request", strings.Repeat("a longer answer ", 40))
	if n := utf8.RuneCountInString(longText); n != 280 {
		t.Fatalf("the longest text has %d characters, want the 280 that qits-projects takes", n)
	}
	dispatch := contracts.OnSchedule("bump.Dispatcher.Tick")
	return gm.Pact(t, "qits-maintenance-goservice", nil,
		contracts.GoldenRow{
			Trigger:     contracts.OnOperation("getBumpStanding"),
			State:       createState,
			OperationID: "listProjects",
			Client:      peersGetClient,
			Consumes:    []string{"entries[*].project.slug", "entries[*].project.name"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{ProjectsURL: base}}
				slugs, err := c.ProjectSlugs(ctx, "Contract project")
				if err == nil && (len(slugs) != 1 || slugs[0] == "") {
					err = fmt.Errorf("the projects read %q, want one slug", slugs)
				}
				return err
			},
		},
		contracts.GoldenRow{
			Trigger:     contracts.OnOperation("listLatestAdoption"),
			State:       createState,
			OperationID: "listProjects",
			Client:      peersGetClient,
			Consumes:    []string{"entries[*].project.slug", "entries[*].project.name"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{ProjectsURL: base}}
				slugs, err := c.ProjectSlugs(ctx, "Contract project")
				if err == nil && (len(slugs) != 1 || slugs[0] == "") {
					err = fmt.Errorf("the projects read %q, want one slug", slugs)
				}
				return err
			},
		},
		contracts.GoldenRow{
			Trigger:     contracts.OnOperation("listPactEdges"),
			State:       createState,
			OperationID: "listProjects",
			Client:      peersGetClient,
			Consumes:    []string{"entries[*].project.slug", "entries[*].project.name"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{ProjectsURL: base}}
				slugs, err := c.ProjectSlugs(ctx, "Contract project")
				if err == nil && (len(slugs) != 1 || slugs[0] == "") {
					err = fmt.Errorf("the projects read %q, want one slug", slugs)
				}
				return err
			},
		},
		contracts.GoldenRow{
			Trigger:     trigger,
			State:       createState,
			OperationID: "createWork",
			Client:      peersPostJSONClient,
			Consumes:    []string{"qualifiedId", "status"},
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
			State:       "a maintenance ticket in detail",
			OperationID: "getWork",
			Client:      peersGetClient,
			Consumes:    []string{"status", "ticketType"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{ProjectsURL: base}}
				info, err := c.Get(ctx, op.Params["qualifiedId"])
				if err == nil && (info.Status == "" || info.TicketType != "MAINTENANCE") {
					err = fmt.Errorf("the ticket reads %+v", info)
				}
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
		// The issue of bumps that stand still (qits-5844).
		issue("(an issue)", issueTitle, issueText),
		issue("(an issue of the longest text)", longTitle, longText),
		contracts.GoldenRow{
			Trigger:     dispatch,
			State:       "two projects with open issues",
			OperationID: "listWork",
			Client:      peersGetClient,
			Consumes:    []string{"entities[].title", "entities[].qualifiedId"},
			Call: func(ctx context.Context, base string, _ contracts.Operation) error {
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{ProjectsURL: base}}
				id, err := c.FindOpenIssue(ctx, "Decide the retention")
				if err == nil && id == "" {
					err = errors.New("the issue is not found by the start of its title")
				}
				return err
			},
		},
		contracts.GoldenRow{
			Trigger:     dispatch,
			State:       "a project with an open issue",
			OperationID: "setWorkStatus",
			Client:      peersPostJSONClient,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				var ask struct{ Reason string }
				if err := json.Unmarshal(op.Body, &ask); err != nil {
					return err
				}
				c := &peers.Client{HTTP: http.DefaultClient, Cfg: config.Config{ProjectsURL: base}}
				return c.ResolveIssue(ctx, op.Params["qualifiedId"], ask.Reason)
			},
		},
	)
}

func ownPacts(t *testing.T) []contracts.ConsumerPact {
	return contracts.Merge(t,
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
				{ConsumerID: bus.ConsumerBranchTracking, Names: []string{"SCMPublishCommit", "SCMRelease"}},
				{ConsumerID: bus.ConsumerReleaseFinalized, Names: []string{"ReleaseRequestStateChanged"}},
				{ConsumerID: bus.ConsumerReleaseReleased, Names: []string{"ReleaseRequestStateChanged"}},
				{ConsumerID: bus.ConsumerRepositoryLifecycle, Names: []string{"RepositoryArchived", "RepositoryRenamed", "RepositoryDeleted", "RepositoryUnarchived"}},
				{ConsumerID: bus.ConsumerCertificates, Names: []string{tlscert.EventIssued, tlscert.EventExpiring}},
				{ConsumerID: bus.ConsumerMemoryLimit, Names: []string{"DeploymentActive"}},
				{ConsumerID: bus.ConsumerReleaseLedger, Names: []string{"SCMRelease"}},
			},
		}),
		deploymentsPact(t),
		githostPact(t),
		systemPact(t),
		nodesControlPact(t),
		projectsPact(t),
		observabilityPact(t),
		releasePact(t),
		artifactsPact(t),
		// The events the durable listeners read (qits-5245).
		releaseEventsPact(t),
		githostEventsPact(t),
		deploymentEventsPact(t),
		certificateEventsPact(t),
	)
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
