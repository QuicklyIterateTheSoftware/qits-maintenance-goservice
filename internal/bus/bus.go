// Package bus wires the durable eventstream consumers of qits-maintenance
// (preserving the exact consumer IDs of qits-maintenance-service), the release
// ledger's own consumers (qits-4316) and the certificate-reload listener.
package bus

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// Exact consumer IDs matching qits-maintenance-service.
const (
	ConsumerInternalLatest      = "maintenance-internal-latest"
	ConsumerBranchTracking      = "maintenance-branch-tracking"
	ConsumerReleaseFinalized    = "maintenance-release-finalized"
	ConsumerReleaseReleased     = "maintenance-release-released"
	ConsumerRepositoryLifecycle = "maintenance-repository-lifecycle"
	ConsumerCertificates        = "maintenance-certificates"
	// ConsumerMemoryLimit hears every deploy, so the memory-limit check
	// runs after it (qits-3831).
	ConsumerMemoryLimit = "maintenance-memory-limit"
)

// MainMoveWait is how long after a move of main its scan is asked for, unless
// another scan covered the move meanwhile. A release's finalize follows its
// move of main by milliseconds and asks for its own scan.
const MainMoveWait = 30 * time.Second

// Deps are the services the eventstream listeners write through.
type Deps struct {
	Q              *store.Queries
	Graph          graph.Service
	Sbom           sbom.Service
	Scan           scan.Service
	Certificate    *tlscert.Holder
	GoModulePrefix string
	// OnDeploy hands a DeploymentActive to the memory-limit trigger
	// (qits-3831). It must not block: the check calls other services.
	OnDeploy func(application string, finishedAt time.Time)
	// Later runs a function once, MainMoveWait from now. What it still holds
	// when the process stops is dropped: the boot scan covers it.
	Later func(func(context.Context))
	Log   *slog.Logger
}

// Listeners returns all durable eventstream listeners for qits-maintenance-goservice.
func Listeners(d Deps) []eventstream.Listener {
	list := []eventstream.Listener{
		{
			ConsumerID: ConsumerInternalLatest,
			Names:      []string{"SoftwareRelease"},
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				return settleOrOwe(d, f, handleSoftwareRelease(ctx, d, f))
			},
		},
		{
			ConsumerID: ConsumerBranchTracking,
			Names:      []string{"SCMPublishCommit", "SCMRelease"},
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				return settleOrOwe(d, f, handleScmEvent(ctx, d, f))
			},
		},
		{
			ConsumerID: ConsumerReleaseLedger,
			Names:      []string{"SCMRelease"},
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				return settleOrOwe(d, f, handleReleaseLedger(ctx, d, f))
			},
		},
		{
			ConsumerID: ConsumerReleaseFinalized,
			Names:      []string{"ReleaseRequestStateChanged"},
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				return settleOrOwe(d, f, handleReleaseFinalized(ctx, d, f))
			},
		},
		{
			ConsumerID: ConsumerReleaseReleased,
			Names:      []string{"ReleaseRequestStateChanged"},
			// Release trains retired, and the consumer now records a
			// withdrawal on the request's memo (qits-4317). Its own consumer
			// rather than maintenance-release-finalized's, so a withdrawal the
			// store cannot record never holds up a finalize's adoption.
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				return settleOrOwe(d, f, handleReleaseWithdrawn(ctx, d, f))
			},
		},
		{
			ConsumerID: ConsumerRepositoryLifecycle,
			Names:      []string{"RepositoryArchived", "RepositoryRenamed", "RepositoryDeleted", "RepositoryUnarchived"},
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				return settleOrOwe(d, f, handleRepositoryLifecycle(ctx, d, f))
			},
		},
		{
			ConsumerID: ConsumerMemoryLimit,
			Names:      []string{"DeploymentActive"},
			Handle: func(_ context.Context, _ pgx.Tx, f eventstream.Frame) error {
				handleDeploymentActive(d, f)
				return nil
			},
		},
	}
	if d.Certificate != nil {
		list = append(list, eventstream.Listener{
			ConsumerID: ConsumerCertificates,
			Names:      []string{tlscert.EventIssued, tlscert.EventExpiring},
			Handle: func(_ context.Context, _ pgx.Tx, f eventstream.Frame) error {
				return d.Certificate.HandleEvent(f.Name, []byte(f.Payload))
			},
		})
	}
	return list
}

// handleDeploymentActive reads qits-deployments' DeploymentActive: the
// application deployed and, when the payload carries it, when the deploy
// finished (else when the event occurred).
func handleDeploymentActive(d Deps, f eventstream.Frame) {
	if d.OnDeploy == nil {
		return
	}
	var p struct {
		ApplicationName string `json:"applicationName"`
		FinishedAt      string `json:"finishedAt"`
	}
	if err := json.Unmarshal([]byte(f.Payload), &p); err != nil {
		return
	}
	app := strings.TrimSpace(p.ApplicationName)
	if app == "" {
		return
	}
	at := f.OccurredAt
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(p.FinishedAt)); err == nil {
		at = t
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	d.OnDeploy(app, at.UTC())
}

// settleOrOwe decides what a handler's error means for its event. The claim
// commits on the eventstream database while the handler writes to the
// maintenance database, so the two cannot share a transaction: a handler
// that fails returns its error, the claim rolls back and the event stays
// owed for the next sweep, and every write it made is idempotent so the
// redelivery converges. An error the database raised because the event's
// own data is invalid (SQLSTATE class 22, data exception, or 23, integrity
// violation) can never succeed, and owing it would block the listener at
// that event for good, so it is logged and the event settled. Malformed
// payloads never reach here: the handlers settle them themselves.
func settleOrOwe(d Deps, f eventstream.Frame, err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (strings.HasPrefix(pgErr.Code, "22") || strings.HasPrefix(pgErr.Code, "23")) {
		logger(d).Error("event settled: the database rejects its data",
			"event", f.ID, "name", f.Name, "sqlstate", pgErr.Code, "err", err)
		return nil
	}
	return err
}

func logger(d Deps) *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.Default()
}

func handleSoftwareRelease(ctx context.Context, d Deps, f eventstream.Frame) error {
	var p struct {
		PackageType string `json:"packageType"`
		PackageName string `json:"packageName"`
		Version     string `json:"version"`
		RepoName    string `json:"repoName"`
		Repository  string `json:"repository"` // its id, for an event without repoName
		ProjectID   string `json:"projectId"`  // the project's slug
		Section     string `json:"section"`
		RunID       string `json:"runId"`
	}
	if err := json.Unmarshal([]byte(f.Payload), &p); err != nil {
		return nil // Malformed payload is logged & settled, matching Java policy.
	}
	typ := strings.ToLower(strings.TrimSpace(p.PackageType))
	name := strings.TrimSpace(p.PackageName)
	ver := strings.TrimSpace(p.Version)
	if typ == "" || name == "" || ver == "" {
		return nil
	}
	if typ == version.EcosystemGo && d.GoModulePrefix != "" && !strings.HasPrefix(name, d.GoModulePrefix+"/") {
		name = d.GoModulePrefix + "/" + name
	}

	now := time.Now().UTC()
	occurred := f.OccurredAt
	if occurred.IsZero() {
		occurred = now
	}

	repo, err := repositoryOf(ctx, d, p.ProjectID, p.RepoName, p.Repository)
	if err != nil {
		return err
	}
	project, err := projectOf(ctx, d, p.ProjectID, repo.name)
	if err != nil {
		return err
	}
	origin := sbom.ReleaseOrigin{
		ProjectID: project,
		Section:   optStr(p.Section),
		RunID:     optUUID(p.RunID),
	}
	if sbom.Addressable(typ) {
		if _, err := d.Sbom.Announced(ctx, typ, name, ver, optStr(repo.name), occurred, origin); err != nil {
			return fmt.Errorf("announce %s %s %s: %w", typ, name, ver, err)
		}
	}

	// Record published artifact for finalization adoption gate (non-daemon ecosystems).
	if eco, ok := pending.KnownEcosystem(typ); ok && eco != version.EcosystemGitlink && len(repo.keys) > 0 {
		var adoptedAt *time.Time
		finalized, err := d.Q.ListFinalizedVersions(ctx, repo.keys)
		if err != nil {
			return fmt.Errorf("read the finalizations of %s: %w", repo.name, err)
		}
		// A release at or below a version its repository already finalized
		// is covered by that finalization and adopted at once; one above
		// every finalization waits for its own.
		if slices.ContainsFunc(finalized, func(fin string) bool { return atOrBelow(eco, ver, fin) }) {
			adoptedAt = &now
			if err := advanceLatestForward(ctx, d, eco, name, ver, "event:"+f.ID, now); err != nil {
				return err
			}
		}
		if err := d.Q.UpsertPublishedArtifact(ctx, store.UpsertPublishedArtifactParams{
			ID:          uuid.NewString(),
			Repository:  repo.keys[0],
			Ecosystem:   eco,
			Name:        name,
			Version:     ver,
			PublishedAt: occurred,
			AdoptedAt:   adoptedAt,
		}); err != nil {
			return fmt.Errorf("record published %s %s %s: %w", eco, name, ver, err)
		}
	}
	if _, err := d.Q.BumpAdoptionGeneration(ctx); err != nil {
		return fmt.Errorf("bump adoption generation: %w", err)
	}
	return nil
}

// eventRepository is the repository a release event is about, as the rows hold it.
type eventRepository struct {
	// name is what mt_artifact holds: the name the inventory has for it now,
	// else the one the event gave. A repository whose name another project's has
	// in the inventory is "<project>/<name>".
	name string
	// keys are what mt_published_artifact and mt_finalized_release may hold it
	// by; a row is written under the first. None for an event that names none.
	keys []string
}

// repositoryOf finds the repository qits-release names by its project's slug and
// its name (qits-4928). The rows keep the key they always had, its id at the git
// host, but the inventory says it, not the event: a rename between a release's
// events changes nothing then, and the version before this one, which takes the
// id from the event, finds the rows of this one. A repository the inventory does
// not hold yet has "<project>/<name>" for a key; that one is read beside the id
// once a scan has found it. id is the event's own: it names only a repository
// that has no name there, or an event of before qits-4876, and beside a name it
// finds the rows the version before this one wrote under it.
func repositoryOf(ctx context.Context, d Deps, project, name, id string) (eventRepository, error) {
	name, id = strings.TrimSpace(name), strings.TrimSpace(id)
	var keys []string
	switch {
	case name == "" && id == "":
		return eventRepository{}, nil
	case name == "":
		name, keys = id, []string{id}
	default:
		project, err := d.Q.GitProject(ctx, strings.TrimSpace(project))
		if err != nil {
			return eventRepository{}, fmt.Errorf("read the projects' slugs: %w", err)
		}
		qualified := name
		if project != "" {
			qualified = project + "/" + name
		}
		keys = []string{qualified}
		row, err := d.Q.GetRepository(ctx, name)
		if errors.Is(err, pgx.ErrNoRows) {
			return eventRepository{name: name, keys: withKey(keys, id)}, nil
		}
		if err != nil {
			return eventRepository{}, fmt.Errorf("read the row of %s: %w", name, err)
		}
		if row.Project != nil {
			if differs, err := differentProjects(ctx, d.Q, *row.Project, project); err != nil || differs {
				return eventRepository{name: qualified, keys: withKey(keys, id)}, err
			}
		}
		if row.CatalogID != nil && strings.TrimSpace(*row.CatalogID) != "" {
			keys = []string{strings.TrimSpace(*row.CatalogID), qualified}
		}
		keys = withKey(keys, id)
	}
	resolved, err := d.Q.ResolveCanonicalRepository(ctx, name)
	switch {
	case err == nil:
		if resolved.Repository != "" {
			name = resolved.Repository
		}
	case !errors.Is(err, pgx.ErrNoRows):
		return eventRepository{}, fmt.Errorf("resolve repository %s: %w", name, err)
	}
	return eventRepository{name: name, keys: keys}, nil
}

// withKey is keys and id, when it is one and not among them.
func withKey(keys []string, id string) []string {
	if id == "" || slices.Contains(keys, id) {
		return keys
	}
	return append(keys, id)
}

func handleReleaseFinalized(ctx context.Context, d Deps, f eventstream.Frame) error {
	var p struct {
		State       string `json:"state"`
		ProjectSlug string `json:"projectSlug"`
		RepoName    string `json:"repoName"`
		Version     string `json:"version"`
		// What names both in an event without the names (before qits-4876).
		ProjectID string `json:"projectId"`
		RepoID    string `json:"repoId"`
	}
	if err := json.Unmarshal([]byte(f.Payload), &p); err != nil {
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(p.State), "FINALIZED") {
		return nil
	}
	repo, err := repositoryOf(ctx, d, cmp.Or(strings.TrimSpace(p.ProjectSlug), p.ProjectID), p.RepoName, p.RepoID)
	if err != nil {
		return err
	}
	ver := strings.TrimSpace(p.Version)
	if len(repo.keys) > 0 && ver != "" {
		now := time.Now().UTC()
		if err := d.Q.UpsertFinalizedRelease(ctx, store.UpsertFinalizedReleaseParams{
			ID:          uuid.NewString(),
			Repository:  repo.keys[0],
			Version:     ver,
			FinalizedAt: now,
		}); err != nil {
			return fmt.Errorf("record finalized release %s %s: %w", repo.name, ver, err)
		}
		waiting, err := d.Q.ListUnadoptedPublishedByRepository(ctx, repo.keys)
		if err != nil {
			return fmt.Errorf("list waiting artifacts of %s: %w", repo.name, err)
		}
		if err := adoptUpTo(ctx, d, waiting, ver, "event:"+f.ID, now); err != nil {
			return err
		}
		if _, err := d.Q.BumpAdoptionGeneration(ctx); err != nil {
			return fmt.Errorf("bump adoption generation: %w", err)
		}
	}
	// A finalize is what moves main: the release tag is merged into it then,
	// so rescan the repository for its main pins (and the GC keeps read from
	// them) to follow. The merge's own SCMPublishCommit finds this scan and
	// asks for none (scanMovedMain).
	// Requested last, after the durable writes, so a redelivery requests at
	// most one more scan.
	if name := strings.TrimSpace(p.RepoName); name != "" {
		if _, err := d.Scan.Request(ctx, "INTERNAL", name, "EVENT"); err != nil {
			return fmt.Errorf("request a scan of %s: %w", name, err)
		}
	}
	return nil
}

// handleReleaseWithdrawn records qits-release's WITHDRAWN on the memo of a
// request this service opened or asked (qits-4317): its reason (the event's
// detail) is what tells an empty fold, which holds the same pending set for
// the nothing-found hold, from a person's withdrawal, which frees the
// repository (bump.Dispatcher.isHeld). qits-release's repository listing never
// answers a withdrawn request, so this event is the only place the dispatcher
// can learn of one. A request with no memo is not ours and is settled; the
// first withdrawal recorded wins, so a redelivery changes nothing.
func handleReleaseWithdrawn(ctx context.Context, d Deps, f eventstream.Frame) error {
	var p struct {
		State       string `json:"state"`
		QualifiedID string `json:"releaseRequestQualifiedId"`
		Detail      string `json:"detail"`
		ChangedAt   string `json:"changedAt"`
	}
	if err := json.Unmarshal([]byte(f.Payload), &p); err != nil {
		return nil
	}
	request := strings.TrimSpace(p.QualifiedID)
	if !strings.EqualFold(strings.TrimSpace(p.State), "WITHDRAWN") || request == "" {
		return nil
	}
	at := f.OccurredAt
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(p.ChangedAt)); err == nil {
		at = t
	}
	if at.IsZero() {
		at = time.Now()
	}
	at = at.UTC()
	reason := optStr(p.Detail)
	if _, err := d.Q.MarkReleaseRequestWithdrawn(ctx, store.MarkReleaseRequestWithdrawnParams{
		RequestID:       request,
		WithdrawnAt:     &at,
		WithdrawnReason: reason,
		UpdatedAt:       time.Now().UTC(),
	}); err != nil {
		return fmt.Errorf("record the withdrawal of release request %s: %w", request, err)
	}
	return nil
}

// handleScmEvent rescans a repository a release or a move of main changed. The
// release's ledger row and pins are maintenance-release-ledger's to record
// (handleReleaseLedger), never a bare row here: a row without its pins is
// what blinds the heal (qits-4316).
func handleScmEvent(ctx context.Context, d Deps, f eventstream.Frame) error {
	var p struct {
		RepositoryName string `json:"repositoryName"` // SCMRelease
		RepoName       string `json:"repoName"`       // SCMPublishCommit
		Branch         string `json:"branch"`
	}
	if err := json.Unmarshal([]byte(f.Payload), &p); err != nil {
		return nil
	}
	switch f.Name {
	case "SCMRelease":
		if repo := strings.TrimSpace(p.RepositoryName); repo != "" {
			return requestScan(ctx, d, repo)
		}
	case "SCMPublishCommit":
		repo := strings.TrimSpace(p.RepoName)
		if repo == "" {
			return nil
		}
		main, err := mainBranchOf(ctx, d, repo)
		if err != nil {
			return err
		}
		if p.Branch == main {
			scanMovedMain(d, f, repo)
		}
	}
	return nil
}

// mainBranchOf is the repository's main branch as the last scan stored it, and
// "main" for one no scan has seen.
func mainBranchOf(ctx context.Context, d Deps, repo string) (string, error) {
	row, err := d.Q.GetRepository(ctx, repo)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("read the row of %s: %w", repo, err)
	}
	if row.MainBranch == nil || *row.MainBranch == "" {
		return "main", nil
	}
	return *row.MainBranch, nil
}

// scanMovedMain asks for a scan of a repository whose main moved, once
// MainMoveWait has passed without another scan covering the move. That leaves
// a release to its finalize's scan and gives several moves in a row one scan,
// while a new repository's first commit, the wrapper's commit that adds it and
// a direct push are scanned here (qits-5105). A scan that cannot be asked for
// is tried again after the same wait, since the event is settled by then.
func scanMovedMain(d Deps, f eventstream.Frame, repo string) {
	d.Later(func(ctx context.Context) {
		covered, err := d.Q.ScannedSince(ctx, store.ScannedSinceParams{Since: f.OccurredAt, Repository: repo})
		if err == nil && !covered {
			err = requestScan(ctx, d, repo)
		}
		if settleOrOwe(d, f, err) != nil {
			logger(d).Warn("the scan of a moved main could not be requested; trying again",
				"repository", repo, "error", err)
			scanMovedMain(d, f, repo)
		}
	})
}

// handleRepositoryLifecycle reads qits-githost's payloads: RepositoryArchived,
// RepositoryUnarchived and RepositoryRenamed carry oldName and newName,
// RepositoryDeleted carries repositoryId and, when the row had one, name. All
// carry projectId, which is the project's slug, or its id while qits-githost
// knows no slug. The old name's row is retired only when it is that project's:
// another project can have a repository of the same name.
func handleRepositoryLifecycle(ctx context.Context, d Deps, f eventstream.Frame) error {
	var p struct {
		ProjectID    string `json:"projectId"`
		RepositoryID string `json:"repositoryId"`
		Name         string `json:"name"`
		NewName      string `json:"newName"`
		OldName      string `json:"oldName"`
	}
	if err := json.Unmarshal([]byte(f.Payload), &p); err != nil {
		return nil
	}
	switch f.Name {
	case "RepositoryArchived":
		if old := strings.TrimSpace(p.OldName); old != "" {
			if err := retireOwn(ctx, d, p.ProjectID, old, "ARCHIVED"); err != nil {
				return err
			}
		}
		if nw := strings.TrimSpace(p.NewName); nw != "" {
			return requestScan(ctx, d, nw)
		}
	case "RepositoryDeleted":
		var names []string
		if name := strings.TrimSpace(p.Name); name != "" {
			return retireOwn(ctx, d, p.ProjectID, name, "ABSENT")
		} else if id := strings.TrimSpace(p.RepositoryID); id != "" {
			var err error
			if names, err = d.Q.ListRepositoryNamesByCatalogID(ctx, id); err != nil {
				return fmt.Errorf("list the rows of catalog repository %s: %w", id, err)
			}
		}
		if len(names) > 0 {
			return retire(ctx, d, names, "ABSENT")
		}
	case "RepositoryUnarchived":
		// Unarchiving renames archived_<x> back to <x>. The archived_ row is
		// retired as ABSENT, like any name the catalog no longer lists, and
		// the restored name is scanned at once: the scan rebuilds its row,
		// pins and groups from the catalog, since a row is keyed by its name
		// and is not renamed back. qits-githost publishes a RepositoryRenamed
		// with the same names right after, which repeats both steps
		// harmlessly.
		if old := strings.TrimSpace(p.OldName); old != "" {
			if err := retireOwn(ctx, d, p.ProjectID, old, "ABSENT"); err != nil {
				return err
			}
		}
		if nw := strings.TrimSpace(p.NewName); nw != "" {
			return requestScan(ctx, d, nw)
		}
	case "RepositoryRenamed":
		if old := strings.TrimSpace(p.OldName); old != "" {
			own, err := isOwn(ctx, d, p.ProjectID, old)
			if err != nil {
				return err
			}
			if own {
				if err := d.Q.SetRepositoryStatus(ctx, store.SetRepositoryStatusParams{Name: old, Status: "ABSENT"}); err != nil {
					return fmt.Errorf("mark %s absent: %w", old, err)
				}
			}
		}
		if nw := strings.TrimSpace(p.NewName); nw != "" {
			return requestScan(ctx, d, nw)
		}
	}
	return nil
}

func requestScan(ctx context.Context, d Deps, repo string) error {
	if _, err := d.Scan.Request(ctx, "INTERNAL", repo, "EVENT"); err != nil {
		return fmt.Errorf("request a scan of %s: %w", repo, err)
	}
	return nil
}

// isOwn reports whether an event about project's repository name is about the
// inventory's row of that name. Only a row known to be another project's is not.
func isOwn(ctx context.Context, d Deps, project, name string) (bool, error) {
	row, err := d.Q.GetRepository(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the row of %s: %w", name, err)
	}
	if row.Project == nil {
		return true, nil
	}
	differs, err := differentProjects(ctx, d.Q, *row.Project, project)
	if differs {
		logger(d).Warn("an event names another project's repository; the row of that name is left as it is",
			"repository", name, "project", project)
	}
	return !differs, err
}

// retireOwn retires the row of project's repository name.
func retireOwn(ctx context.Context, d Deps, project, name, status string) error {
	own, err := isOwn(ctx, d, project, name)
	if err != nil || !own {
		return err
	}
	return retire(ctx, d, []string{name}, status)
}

// differentProjects reports whether named, a project's slug or UUID as an event
// spells it, is known to be another project than the one the rows hold under
// key. What cannot be told is not different, but a UUID no scan has heard of is:
// its event must not retire the row of a project that is known.
func differentProjects(ctx context.Context, q *store.Queries, key, named string) (bool, error) {
	key, named = strings.TrimSpace(key), strings.TrimSpace(named)
	if key == "" || named == "" || key == named {
		return false, nil
	}
	slugs, err := q.ProjectSlugs(ctx)
	if err != nil {
		return false, fmt.Errorf("read the projects' slugs: %w", err)
	}
	other, isUUID := canonicalUUID(named)
	own := slugs.Of(key)
	if own == nil {
		id, held := canonicalUUID(key)
		return held && isUUID && id != other, nil
	}
	if isUUID {
		slug := slugs.Of(other)
		return slug == nil || *slug != *own, nil
	}
	return named != *own, nil
}

// retire gives each row the status and drops its pins and groups, as the
// scan does for an archived or undeclared repository. Every step is
// idempotent, so a redelivery after a failure partway finishes the job.
func retire(ctx context.Context, d Deps, names []string, status string) error {
	for _, name := range names {
		if err := d.Q.SetRepositoryStatus(ctx, store.SetRepositoryStatusParams{Name: name, Status: status}); err != nil {
			return fmt.Errorf("mark %s %s: %w", name, status, err)
		}
		for _, step := range []struct {
			what string
			drop func(context.Context, string) error
		}{
			{"pins", d.Q.DeletePinsByRepository},
			{"gitlink pins", d.Q.DeleteGitlinkPinsByRepository},
			{"groups", d.Q.DeleteGroupsByRepository},
			{"deployment files", d.Q.DeleteDeploymentFilesByRepository},
			{"memory-limit state", d.Q.DeleteMemoryLimitStateByRepository},
		} {
			if err := step.drop(ctx, name); err != nil {
				return fmt.Errorf("drop the %s of %s: %w", step.what, name, err)
			}
		}
	}
	if err := d.Graph.RefreshEdges(ctx); err != nil {
		return fmt.Errorf("refresh dependency edges: %w", err)
	}
	if _, err := d.Q.BumpAdoptionGeneration(ctx); err != nil {
		return fmt.Errorf("bump adoption generation: %w", err)
	}
	return nil
}

// adoptUpTo adopts, of a repository's waiting artifacts, those at or below
// the finalized version in their own ecosystem's order. The latest of each
// package moves to the highest of them, and every one of them is marked
// adopted: a lower one is superseded and covered by the same finalization, and
// left waiting it would keep its version unfinalized for the scan gate
// (IsUnfinalizedPublishedVersion) for good. A package's latest is advanced
// before its rows are marked, so a redelivery after a failure in between finds
// them still waiting and finishes, while the latest only moves forward.
func adoptUpTo(ctx context.Context, d Deps, waiting []store.MtPublishedArtifact, finalized, sourceURL string, now time.Time) error {
	type pkg struct{ ecosystem, name string }
	var order []pkg
	covered := map[pkg][]store.MtPublishedArtifact{}
	for _, r := range waiting {
		if !atOrBelow(r.Ecosystem, r.Version, finalized) {
			continue
		}
		k := pkg{r.Ecosystem, r.Name}
		if _, seen := covered[k]; !seen {
			order = append(order, k)
		}
		covered[k] = append(covered[k], r)
	}
	for _, k := range order {
		rows := covered[k]
		highest := rows[0].Version
		for _, r := range rows[1:] {
			if version.Newer(k.ecosystem, highest, r.Version) {
				highest = r.Version
			}
		}
		if err := advanceLatestForward(ctx, d, k.ecosystem, k.name, highest, sourceURL, now); err != nil {
			return err
		}
		for _, r := range rows {
			if err := d.Q.MarkPublishedArtifactAdopted(ctx, store.MarkPublishedArtifactAdoptedParams{
				ID:        r.ID,
				AdoptedAt: &now,
			}); err != nil {
				return fmt.Errorf("adopt %s %s %s: %w", r.Ecosystem, r.Name, r.Version, err)
			}
		}
	}
	return nil
}

// atOrBelow reports whether v is at or below ceiling in the ecosystem's
// order. A version either side the ecosystem cannot rank only matches its
// exact spelling.
func atOrBelow(ecosystem, v, ceiling string) bool {
	if v == ceiling {
		return true
	}
	if !version.Readable(ecosystem, v) || !version.Readable(ecosystem, ceiling) {
		return false
	}
	return version.Compare(ecosystem, v, ceiling) <= 0
}

// advanceLatestForward moves the latest of a package to newVer unless it
// already holds that version or a newer one. It never moves backward, so a
// redelivery writes nothing new.
func advanceLatestForward(ctx context.Context, d Deps, eco, name, newVer, sourceURL string, now time.Time) error {
	existing, err := d.Q.GetLatest(ctx, store.GetLatestParams{Lower: eco, Name: name})
	switch {
	case err == nil:
		if existing.Latest != nil && !version.Newer(eco, *existing.Latest, newVer) {
			return nil
		}
	case !errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("read latest of %s %s: %w", eco, name, err)
	}
	if err := d.Q.UpsertLatest(ctx, store.UpsertLatestParams{
		ID:        uuid.NewString(),
		Ecosystem: eco,
		Name:      name,
		Latest:    &newVer,
		CheckedAt: now,
		SourceUrl: optStr(sourceURL),
		Error:     nil,
	}); err != nil {
		return fmt.Errorf("advance latest of %s %s to %s: %w", eco, name, newVer, err)
	}
	return nil
}

// projectOf answers the key a release's project is stored under, as a scan
// stores it (store.ProjectSlugs). mt_artifact.project_id keys the SBOM tickets,
// so a slug release and a UUID release of one package would otherwise file two. A
// UUID the event carries is kept, even for a repository this inventory does not
// hold; a slug a scan has stored leads to its key; anything else is resolved
// through the repository's own row, which holds it. A project that does not resolve is
// stored as none, and the SBOM check falls back to the repository then.
func projectOf(ctx context.Context, d Deps, raw, repository string) (*string, error) {
	if id, ok := canonicalUUID(raw); ok {
		return &id, nil
	}
	if named := strings.TrimSpace(raw); named != "" {
		slugs, err := d.Q.ProjectSlugs(ctx)
		if err != nil {
			return nil, fmt.Errorf("read the projects' slugs: %w", err)
		}
		if key := slugs.Key(named); key != "" {
			return &key, nil
		}
	}
	if repository == "" {
		return nil, nil
	}
	row, err := d.Q.GetRepository(ctx, repository)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("resolve the project of %s: %w", repository, err)
	}
	if row.Project == nil {
		return nil, nil
	}
	if differs, err := differentProjects(ctx, d.Q, *row.Project, raw); err != nil || differs {
		return nil, err
	}
	return optStr(*row.Project), nil
}

// canonicalUUID reads s as a UUID in its 36-character form and answers it in
// lower case.
func canonicalUUID(s string) (string, bool) {
	t := strings.TrimSpace(s)
	if len(t) != 36 {
		return "", false
	}
	id, err := uuid.Parse(t)
	if err != nil {
		return "", false
	}
	return id.String(), true
}

// optUUID keeps a run id only when it is a UUID: mt_artifact.run_id is a uuid
// column, and a run id that is not one would fail the whole insert and lose
// the artifact row with it. The id is dropped, the release is still recorded.
func optUUID(s string) *string {
	t := optStr(s)
	if t == nil {
		return nil
	}
	if _, err := uuid.Parse(*t); err != nil {
		return nil
	}
	return t
}

func optStr(s string) *string {
	t := strings.TrimSpace(s)
	if t == "" {
		return nil
	}
	return &t
}
