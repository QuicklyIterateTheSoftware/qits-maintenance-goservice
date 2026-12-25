package contracts_test

// The message pacts of the durable listeners (qits-5245): per event each
// listener subscribes to, the payload paths its handler reads, from the
// payload the provider recorded, handed to the service's real listener
// (bus.Listeners) over a fresh migrated database, a scan service that only
// records a requested scan as its row, and fakes for the git host and the
// memory-limit trigger.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	certificatesgoldenmasters "qits.wohlben.eu/qits-certificates-golden-masters"
	deploymentsgoldenmasters "qits.wohlben.eu/qits-deployments-goservice-golden-masters"
	"qits.wohlben.eu/qits-eventstream-golib"
	githostgoldenmasters "qits.wohlben.eu/qits-githost-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bus"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
	releasegoldenmasters "qits.wohlben.eu/qits-release-golden-masters"
)

// listenerDeps are the listeners' dependencies over a fresh database: the
// real store, graph and SBOM services, a scan service without Submit (a
// requested scan is only its mt_scan row), the git host given, and Later run
// at once.
func listenerDeps(t *testing.T, git scan.RepoReader) (bus.Deps, *db.Pool) {
	t.Helper()
	pool := testkit.OpenDB(t)
	q := store.New(pool)
	g := graph.Service{Q: q}
	return bus.Deps{
		Q:              q,
		Graph:          g,
		Sbom:           sbom.Service{Q: q, Graph: g},
		Scan:           scan.Service{Q: q, Graph: g, GitHost: git},
		GoModulePrefix: "qits.wohlben.eu",
		Later:          func(fn func(context.Context)) { fn(context.Background()) },
		Log:            slog.New(slog.DiscardHandler),
	}, pool
}

// deliver hands the payload to the listener of consumer as the eventstream
// does.
func deliver(ctx context.Context, d bus.Deps, consumer, name string, payload []byte) error {
	for _, l := range bus.Listeners(d) {
		if l.ConsumerID == consumer {
			return l.Handle(ctx, nil, eventstream.Frame{ID: uuid.NewString(), Name: name, Payload: string(payload)})
		}
	}
	return fmt.Errorf("no listener %s", consumer)
}

// scansOf counts the scans requested of a repository.
func scansOf(ctx context.Context, pool *db.Pool, repo string) (int, error) {
	var n int
	err := pool.QueryRow(ctx, `SELECT count(*) FROM mt_scan WHERE repository = $1`, repo).Scan(&n)
	return n, err
}

func adoptionGeneration(ctx context.Context, pool *db.Pool) (int64, error) {
	var g int64
	err := pool.QueryRow(ctx, `SELECT generation FROM mt_adoption_generation WHERE id = 1`).Scan(&g)
	return g, err
}

// handleScanning delivers the payload and wants a scan of the repository the
// payload names at field.
func handleScanning(t *testing.T, consumer, name, field string) func(context.Context, []byte) error {
	return func(ctx context.Context, payload []byte) error {
		var sent map[string]any
		if err := json.Unmarshal(payload, &sent); err != nil {
			return err
		}
		repo, _ := sent[field].(string)
		d, pool := listenerDeps(t, nil)
		if err := deliver(ctx, d, consumer, name, payload); err != nil {
			return err
		}
		n, err := scansOf(ctx, pool, repo)
		if err == nil && n != 1 {
			err = fmt.Errorf("%s of %q requested %d scans of it, want 1", name, repo, n)
		}
		return err
	}
}

// handleBumping delivers the payload and wants the adoption generation bumped.
func handleBumping(t *testing.T, consumer, name string) func(context.Context, []byte) error {
	return func(ctx context.Context, payload []byte) error {
		d, pool := listenerDeps(t, nil)
		before, err := adoptionGeneration(ctx, pool)
		if err != nil {
			return err
		}
		if err := deliver(ctx, d, consumer, name, payload); err != nil {
			return err
		}
		after, err := adoptionGeneration(ctx, pool)
		if err == nil && after <= before {
			err = fmt.Errorf("%s left the adoption generation at %d", name, after)
		}
		return err
	}
}

// releaseEventsPact is what the listeners read of qits-release's events, from
// its scenario release and its withdrawal: a repository by its name, a project by
// its slug, which projectId of the first two is (qits-4928). SoftwareRelease's runId is read but
// the payload never carries it, so it is not bound.
func releaseEventsPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, releasegoldenmasters.FS, "qits-release-service")
	return gm.EventPact(t, "qits-maintenance-goservice",
		contracts.GoldenEvent{
			Event: "SoftwareRelease", Scenario: "release", Listener: bus.ConsumerInternalLatest,
			Consumes: []string{"packageType", "packageName", "version", "repoName", "projectId", "section"},
			Handle:   handleBumping(t, bus.ConsumerInternalLatest, "SoftwareRelease"),
		},
		contracts.GoldenEvent{
			Event: "SCMRelease", Scenario: "release", Listener: bus.ConsumerBranchTracking,
			Consumes: []string{"repositoryName"},
			Handle:   handleScanning(t, bus.ConsumerBranchTracking, "SCMRelease", "repositoryName"),
		},
		contracts.GoldenEvent{
			Event: "SCMRelease", Scenario: "release", Listener: bus.ConsumerReleaseLedger,
			Consumes: []string{"projectId", "repositoryName", "version", "commitSha"},
			Handle:   handleLedger(t),
		},
		// The second ReleaseRequestStateChanged of the release is its FINALIZED.
		contracts.GoldenEvent{
			Event: "ReleaseRequestStateChanged", Scenario: "release", Occurrence: 2, Listener: bus.ConsumerReleaseFinalized,
			Consumes: []string{"state", "projectSlug", "repoName", "version"}, Exact: []string{"state"},
			Handle: handleScanning(t, bus.ConsumerReleaseFinalized, "ReleaseRequestStateChanged", "repoName"),
		},
		// maintenance-release-released records a WITHDRAWN (qits-4317).
		contracts.GoldenEvent{
			Event: "ReleaseRequestStateChanged", State: "a folded release request with two branches", OperationID: "withdrawReleaseRequest",
			Listener: bus.ConsumerReleaseReleased,
			Consumes: []string{"state", "releaseRequestQualifiedId", "detail", "changedAt"}, Exact: []string{"state"},
			Handle: handleWithdrawn(t),
		},
	)
}

// handleLedger delivers an SCMRelease to the ledger over a git host that holds
// an empty tree at every commit, and wants the release recorded at the
// payload's commit.
func handleLedger(t *testing.T) func(context.Context, []byte) error {
	return func(ctx context.Context, payload []byte) error {
		var sent struct{ RepositoryName, Version, CommitSha string }
		if err := json.Unmarshal(payload, &sent); err != nil {
			return err
		}
		git := &emptyGitHost{}
		d, pool := listenerDeps(t, git)
		if err := deliver(ctx, d, bus.ConsumerReleaseLedger, "SCMRelease", payload); err != nil {
			return err
		}
		var sha string
		if err := pool.QueryRow(ctx, `SELECT sha FROM mt_release WHERE repository = $1 AND version = $2`,
			sent.RepositoryName, sent.Version).Scan(&sha); err != nil {
			return fmt.Errorf("no release of %s %s recorded: %w", sent.RepositoryName, sent.Version, err)
		}
		if sha != sent.CommitSha || len(git.trees) != 1 || git.trees[0] != sent.CommitSha {
			return fmt.Errorf("the release was read at %v and recorded at %s, want %s", git.trees, sha, sent.CommitSha)
		}
		return nil
	}
}

// handleWithdrawn delivers a WITHDRAWN for a request this service opened and
// wants the withdrawal on its memo, with the detail as its reason.
func handleWithdrawn(t *testing.T) func(context.Context, []byte) error {
	return func(ctx context.Context, payload []byte) error {
		var sent struct{ ReleaseRequestQualifiedID, Detail string }
		if err := json.Unmarshal(payload, &sent); err != nil {
			return err
		}
		d, pool := listenerDeps(t, nil)
		if _, err := pool.Exec(ctx, `INSERT INTO mt_release_request
			(request_id, repository, opened, purpose, branch, changes, opened_at, updated_at)
			VALUES ($1, 'contract-suite-app', true, 'MAIN_ONLY', 'main', '[]', now(), now())`, sent.ReleaseRequestQualifiedID); err != nil {
			return err
		}
		if err := deliver(ctx, d, bus.ConsumerReleaseReleased, "ReleaseRequestStateChanged", payload); err != nil {
			return err
		}
		var reason *string
		if err := pool.QueryRow(ctx, `SELECT withdrawn_reason FROM mt_release_request WHERE request_id = $1 AND withdrawn_at IS NOT NULL`,
			sent.ReleaseRequestQualifiedID).Scan(&reason); err != nil {
			return fmt.Errorf("the withdrawal of %s was not recorded: %w", sent.ReleaseRequestQualifiedID, err)
		}
		if reason == nil || *reason != sent.Detail {
			return fmt.Errorf("the withdrawal of %s reads reason %v, want %q", sent.ReleaseRequestQualifiedID, reason, sent.Detail)
		}
		return nil
	}
}

// emptyGitHost holds an empty tree at every commit and records which it was
// asked for.
type emptyGitHost struct {
	mu    sync.Mutex
	trees []string
}

func (g *emptyGitHost) HeadSha(context.Context, string, string, string) (string, error) {
	return "", fmt.Errorf("not asked here: %w", scan.ErrNotHeld)
}

func (g *emptyGitHost) ListTree(_ context.Context, _, _, ref string) ([]scan.TreeEntry, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.trees = append(g.trees, ref)
	return nil, nil
}

func (g *emptyGitHost) ReadBlob(context.Context, string, string, string, string) (string, bool, error) {
	return "", false, nil
}

func (g *emptyGitHost) Contains(context.Context, string, string, string, string) (bool, error) {
	return false, nil
}

// githostEventsPact is what the listeners read of qits-githost's events: the
// move of main a commit is, and the repository lifecycle.
func githostEventsPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, githostgoldenmasters.FS, "qits-githost-goservice")
	lifecycle := bus.ConsumerRepositoryLifecycle
	names := []string{"projectId", "oldName", "newName"}
	return gm.EventPact(t, "qits-maintenance-goservice",
		// A commit on main is scanned after MainMoveWait (run at once here).
		contracts.GoldenEvent{
			Event: "SCMPublishCommit", State: "a repository with files on main", OperationID: "commitFiles",
			Listener: bus.ConsumerBranchTracking,
			Consumes: []string{"repoName", "branch"}, Exact: []string{"branch"},
			Handle: handleScanning(t, bus.ConsumerBranchTracking, "SCMPublishCommit", "repoName"),
		},
		contracts.GoldenEvent{
			Event: "RepositoryArchived", Scenario: "a-repository-is-archived", Listener: lifecycle,
			Consumes: names, Handle: handleScanning(t, lifecycle, "RepositoryArchived", "newName"),
		},
		contracts.GoldenEvent{
			Event: "RepositoryRenamed", State: "a project with a wrapper repository", OperationID: "renameProjectRepository",
			Listener: lifecycle,
			Consumes: names, Handle: handleScanning(t, lifecycle, "RepositoryRenamed", "newName"),
		},
		contracts.GoldenEvent{
			Event: "RepositoryUnarchived", Scenario: "a-repository-is-unarchived", Listener: lifecycle,
			Consumes: names, Handle: handleScanning(t, lifecycle, "RepositoryUnarchived", "newName"),
		},
		contracts.GoldenEvent{
			Event: "RepositoryDeleted", State: "a project with a wrapper repository", OperationID: "deleteProjectRepository",
			Listener: lifecycle,
			Consumes: []string{"projectId", "repositoryId", "name"},
			Handle:   handleDeleted(t),
		},
	)
}

// handleDeleted delivers a RepositoryDeleted for a repository the inventory
// holds and wants its row ABSENT.
func handleDeleted(t *testing.T) func(context.Context, []byte) error {
	return func(ctx context.Context, payload []byte) error {
		var sent struct{ Name, RepositoryID string }
		if err := json.Unmarshal(payload, &sent); err != nil {
			return err
		}
		d, pool := listenerDeps(t, nil)
		if _, err := pool.Exec(ctx, `INSERT INTO mt_repository (name, catalog_id, archetype, status, dependency_bumps)
			VALUES ($1, $2, 'SERVICE', 'OK', true)`, sent.Name, sent.RepositoryID); err != nil {
			return err
		}
		if err := deliver(ctx, d, bus.ConsumerRepositoryLifecycle, "RepositoryDeleted", payload); err != nil {
			return err
		}
		var status string
		if err := pool.QueryRow(ctx, `SELECT status FROM mt_repository WHERE name = $1`, sent.Name).Scan(&status); err != nil {
			return err
		}
		if status != "ABSENT" {
			return fmt.Errorf("the deleted %s reads %s", sent.Name, status)
		}
		return nil
	}
}

// deploymentEventsPact is what the memory-limit listener reads of
// qits-deployments' DeploymentActive: the application and when its deploy
// finished. It needs no database: it only hands both to the trigger.
func deploymentEventsPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, deploymentsgoldenmasters.FS, "qits-deployments-goservice")
	return gm.EventPact(t, "qits-maintenance-goservice", contracts.GoldenEvent{
		Event: "DeploymentActive", Scenario: "a-release-is-deployed", Listener: bus.ConsumerMemoryLimit,
		Consumes: []string{"applicationName", "finishedAt"},
		Handle: func(ctx context.Context, payload []byte) error {
			var sent struct {
				ApplicationName string
				FinishedAt      time.Time
			}
			if err := json.Unmarshal(payload, &sent); err != nil {
				return err
			}
			var got []string
			d := bus.Deps{OnDeploy: func(app string, at time.Time) {
				if at.Equal(sent.FinishedAt) {
					got = append(got, app)
				}
			}}
			if err := deliver(ctx, d, bus.ConsumerMemoryLimit, "DeploymentActive", payload); err != nil {
				return err
			}
			if len(got) != 1 || got[0] != sent.ApplicationName {
				return fmt.Errorf("the deploy of %s at %s triggered %v", sent.ApplicationName, sent.FinishedAt, got)
			}
			return nil
		},
	})
}

// certificateEventsPact is what the certificate listener reads of the two
// qits-certificates events it subscribes to, through the tlscert.Holder behind
// it (kind, serial and names of CertificateIssued; kind, serial and
// currentSerial of CertificateExpiring). kind is bound exactly: the holder
// ignores any kind but "public". It writes
// pacts/qits-maintenance-goservice_qits-certificates-service.json, beside the
// tlscert kit's file, which Merge cannot join to it (another Via).
func certificateEventsPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, certificatesgoldenmasters.FS, "qits-certificates-service")
	return gm.EventPact(t, "qits-maintenance-goservice",
		contracts.GoldenEvent{
			Event: tlscert.EventIssued, Scenario: "a-public-certificate-is-issued", Listener: bus.ConsumerCertificates,
			Consumes: []string{"kind", "serial", "names"}, Exact: []string{"kind"},
			Handle: handleCertificateEvent(t, tlscert.EventIssued),
		},
		contracts.GoldenEvent{
			Event: tlscert.EventExpiring, Scenario: "a-holder-keeps-a-superseded-certificate", Listener: bus.ConsumerCertificates,
			Consumes: []string{"kind", "serial", "currentSerial"}, Exact: []string{"kind"},
			Handle: handleCertificateEvent(t, tlscert.EventExpiring),
		},
	)
}

// handleCertificateEvent gives the payload to the certificate listener over a
// holder that starts with the placeholder and never runs: HandleEvent only
// asks Run to fetch, so the URL is never dialled.
func handleCertificateEvent(t *testing.T, name string) func(context.Context, []byte) error {
	return func(ctx context.Context, payload []byte) error {
		holder, err := tlscert.New(tlscert.Options{
			URL:               "https://certificates.invalid/certificates/api/public-certificate",
			Tokens:            noTokens{},
			ServedHosts:       []string{"maintenance.qits.example.test"},
			StartWithoutFiles: true,
			Log:               slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		return deliver(ctx, bus.Deps{Certificate: holder}, bus.ConsumerCertificates, name, payload)
	}
}

// noTokens is a TokenSource for a holder that never fetches.
type noTokens struct{}

func (noTokens) Token(context.Context) (string, error) { return "", nil }
