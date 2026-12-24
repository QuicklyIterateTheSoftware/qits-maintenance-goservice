// Package scan implements POST /maintenance/api/scans and the repository
// manifest + registry scan workflow, updating PostgreSQL-derived dependency edges,
// dependent summaries, and adoption generation counters on every write.
package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/manifest"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// CatalogEntry is one repository of qits-githost's catalog. Its project's slug
// and its name together say which it is: two projects can have a repository of
// one name.
type CatalogEntry struct {
	Name        string // "" when the catalog names none
	ProjectSlug string // "" when the catalog names none
	CatalogID   string
	Archetype   string
	MainBranch  string
	Declared    bool
	Archived    bool

	// project is the project's UUID, which the inventory's rows hold; "" when
	// the slug leads to none (Service.catalog).
	project string
}

// CatalogReader lists maintained repositories.
type CatalogReader interface {
	ListRepositories(ctx context.Context) ([]CatalogEntry, error)
}

// ProjectReader reads the UUID of every project qits-projects has, by its slug.
type ProjectReader interface {
	ProjectIDsBySlug(ctx context.Context) (map[string]string, error)
}

// TreeEntry is one entry in a git tree listing from githost.
type TreeEntry struct {
	Path string
	Type string // "blob" or "commit" (gitlink)
	Sha  string
}

// RepoReader reads refs, trees, blobs, and commit containment from githost.
type RepoReader interface {
	HeadSha(ctx context.Context, project, repo, branch string) (string, error)
	ListTree(ctx context.Context, project, repo, ref string) ([]TreeEntry, error)
	ReadBlob(ctx context.Context, project, repo, ref, filePath string) (string, bool, error)
	Contains(ctx context.Context, project, repo, commit, in string) (bool, error)
}

// RegistryLatest resolves the newest version of one coordinate from registries/mirrors.
// For docker, variant is the tag shape (version.DockerVariant) the latest must
// have, and an image with no tag of it answers no latest; other ecosystems ignore
// it (qits-4344, qits-4361).
type RegistryLatest interface {
	LookupLatest(ctx context.Context, ecosystem, kind, name, variant string) (latest, sourceURL string, err error)
}

// Service manages scans and manifest inventory refreshes.
type Service struct {
	Q          *store.Queries
	Graph      graph.Service
	Catalog    CatalogReader
	Projects   ProjectReader
	GitHost    RepoReader
	Registries RegistryLatest
	Ownership  manifest.OwnershipRules
	Submit     func(label string, fn func(context.Context))
	// TrySubmit, when set, is how Request queues a scan: false means the work
	// queue refused it, and the scan is closed FAILED rather than left RUNNING
	// (qits-4321). Without it Request uses Submit.
	TrySubmit func(label string, fn func(context.Context)) bool
	// Open, when set, tracks the scans this process requested and has not
	// ended, so FailOwnOpen can close them at shutdown (qits-4321).
	Open  *OpenScans
	Clock func() time.Time
	Log   *slog.Logger
}

// Scan endings written for a scan its process did not finish (qits-4321).
const (
	MessageInterruptedByRestart  = "interrupted by restart"
	MessageInterruptedByShutdown = "interrupted by shutdown"
	MessageWorkQueueFull         = "the work queue was full"
)

// endingTimeout bounds a scan ending written after the process context is gone.
const endingTimeout = 5 * time.Second

// ErrQueueFull is Request's error when the work queue refused the scan.
var ErrQueueFull = errors.New("the work queue is full; the scan was closed FAILED")

// OpenScans is the set of scans this process requested and has not ended. It
// is shared by pointer, since Service is passed by value.
type OpenScans struct {
	mu  sync.Mutex
	ids map[string]struct{}
}

// NewOpenScans makes an empty set.
func NewOpenScans() *OpenScans { return &OpenScans{ids: map[string]struct{}{}} }

func (o *OpenScans) add(id string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.ids[id] = struct{}{}
	o.mu.Unlock()
}

func (o *OpenScans) remove(id string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	delete(o.ids, id)
	o.mu.Unlock()
}

func (o *OpenScans) drain() []string {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]string, 0, len(o.ids))
	for id := range o.ids {
		out = append(out, id)
	}
	o.ids = map[string]struct{}{}
	return out
}

func (s Service) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}

// Request records a RUNNING mt_scan row and submits the scan asynchronously.
func (s Service) Request(ctx context.Context, scope, repository, trigger string) (string, error) {
	id := uuid.NewString()
	now := s.now()
	var repoPtr *string
	if r := strings.TrimSpace(repository); r != "" {
		repoPtr = &r
	}
	if err := s.Q.InsertScan(ctx, store.InsertScanParams{
		ID:         id,
		Scope:      scope,
		Repository: repoPtr,
		Trigger:    trigger,
		Status:     "RUNNING",
		StartedAt:  now,
	}); err != nil {
		return "", err
	}
	job := func(bgCtx context.Context) {
		s.executeScan(bgCtx, id, scope, strings.TrimSpace(repository))
	}
	switch {
	case s.TrySubmit != nil:
		s.Open.add(id)
		if !s.TrySubmit("scan "+scope, job) {
			s.Open.remove(id)
			s.failIfOpen(ctx, id, MessageWorkQueueFull)
			return id, ErrQueueFull
		}
	case s.Submit != nil:
		s.Open.add(id)
		s.Submit("scan "+scope, job)
	}
	return id, nil
}

func (s Service) executeScan(ctx context.Context, scanID, scope, onlyRepo string) {
	defer s.Open.remove(scanID)
	var errMsg string
	status := "SUCCEEDED"

	if err := s.run(ctx, scope, onlyRepo); err != nil {
		status = "FAILED"
		errMsg = err.Error()
		if ctx.Err() != nil {
			// The process is stopping: say so, not the raw "context canceled".
			errMsg = MessageInterruptedByShutdown
		}
		if s.Log != nil {
			s.Log.Warn("scan failed", "scanId", scanID, "scope", scope, "repository", onlyRepo, "error", err)
		}
	}
	fin := s.now()
	var msgPtr *string
	if errMsg != "" {
		msgPtr = &errMsg
	}
	// The ending is written even when the process context is cancelled, which
	// is every deploy's SIGTERM; otherwise the row stays RUNNING for good.
	endCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endingTimeout)
	defer cancel()
	if err := s.Q.UpdateScan(endCtx, store.UpdateScanParams{
		ID:         scanID,
		Status:     status,
		FinishedAt: &fin,
		Message:    msgPtr,
	}); err != nil && s.Log != nil {
		s.Log.Error("the scan's ending could not be written", "scanId", scanID, "status", status, "error", err)
	}
}

func (s Service) failIfOpen(ctx context.Context, id, message string) bool {
	endCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endingTimeout)
	defer cancel()
	fin := s.now()
	n, err := s.Q.FailScanIfOpen(endCtx, store.FailScanIfOpenParams{ID: id, FinishedAt: &fin, Message: &message})
	if err != nil {
		if s.Log != nil {
			s.Log.Error("an open scan could not be closed", "scanId", id, "message", message, "error", err)
		}
		return false
	}
	return n > 0
}

// FailInterrupted closes FAILED "interrupted by restart" every REQUESTED or
// RUNNING scan started before bootTime: a process that is gone left it open,
// and nothing else would ever end it (qits-4321, Java RestartRecovery). The
// cut-off keeps it off any scan this process opened. A start-first deploy's
// predecessor may still be running one of them; its own ending, written
// unconditionally, overwrites this one a few seconds later.
func (s Service) FailInterrupted(ctx context.Context, bootTime time.Time) (int64, error) {
	fin := s.now()
	msg := MessageInterruptedByRestart
	return s.Q.FailInterruptedScans(ctx, store.FailInterruptedScansParams{
		FinishedAt: &fin, Message: &msg, StartedBefore: bootTime.UTC(),
	})
}

// FailInterruptedAtBoot is FailInterrupted, logged; it never stops the boot.
func (s Service) FailInterruptedAtBoot(ctx context.Context, bootTime time.Time) {
	n, err := s.FailInterrupted(ctx, bootTime)
	switch {
	case err != nil:
		if s.Log != nil {
			s.Log.Error("the scans a previous process left open could not be closed", "error", err)
		}
	case n > 0:
		if s.Log != nil {
			s.Log.Warn("closed the scans a previous process left open", "count", n, "message", MessageInterruptedByRestart)
		}
	}
}

// FailOwnOpen closes FAILED "interrupted by shutdown" every scan this process
// requested and has not ended: one still queued when the work queue stopped, or
// one whose own ending could not be written. A scan that has ended keeps its
// ending. Call it at shutdown with a context the shutdown does not cancel.
func (s Service) FailOwnOpen(ctx context.Context) int {
	closed := 0
	for _, id := range s.Open.drain() {
		if s.failIfOpen(ctx, id, MessageInterruptedByShutdown) {
			closed++
		}
	}
	if closed > 0 && s.Log != nil {
		s.Log.Warn("closed the scans this process left open at shutdown", "count", closed, "message", MessageInterruptedByShutdown)
	}
	return closed
}

func (s Service) run(ctx context.Context, scope, onlyRepo string) error {
	var undecided error
	if s.Catalog != nil && s.GitHost != nil {
		entries, err := s.catalog(ctx)
		if err != nil {
			return err
		}
		for _, name := range names(entries) {
			if onlyRepo != "" && name != onlyRepo {
				continue
			}
			entry, err := s.entryOf(ctx, entries, name)
			if err != nil {
				if s.Log != nil {
					s.Log.Warn("a repository was not scanned; its row is left as it was", "repository", name, "error", err)
				}
				if onlyRepo != "" {
					undecided = fmt.Errorf("%s was not scanned: %w", name, err)
				}
				continue
			}
			s.scanRepository(ctx, entry, entries)
		}
		if onlyRepo == "" {
			s.markUnlistedAbsent(ctx, entries)
		}
	}

	if s.Registries != nil {
		var kinds []string
		switch strings.ToUpper(scope) {
		case "INTERNAL":
			kinds = []string{pending.KindInternal}
		case "EXTERNAL":
			kinds = []string{pending.KindExternal}
		default:
			kinds = []string{pending.KindInternal, pending.KindExternal}
		}
		rows, err := s.Q.ListDistinctPinsForLatestRefresh(ctx, store.ListDistinctPinsForLatestRefreshParams{
			Kinds:      kinds,
			Repository: onlyRepo,
		})
		if err != nil {
			return err
		}
		for _, r := range rows {
			variant := ""
			if strings.EqualFold(r.Ecosystem, version.EcosystemDocker) {
				// A Docker repository lists every shape of an image's tags side by
				// side, and the latest is ranked only within the shape its pins
				// have (qits-4344, qits-4361).
				variant = version.MajorityDockerVariant(r.PinnedVersions)
			}
			latest, src, err := s.Registries.LookupLatest(ctx, r.Ecosystem, r.Kind, r.Name, variant)
			if err == nil && s.unfinalized(ctx, r.Ecosystem, r.Kind, r.Name, latest) {
				// The registry holds a version whose release request has not
				// finalized: the latest stays where the adoption left it, and
				// the finalize moves it (bus.handleReleaseFinalized).
				continue
			}
			now := s.now()
			var latPtr, srcPtr, errPtr *string
			if err != nil {
				e := err.Error()
				errPtr = &e
			} else if latest != "" {
				latPtr = &latest
				if src != "" {
					srcPtr = &src
				}
			}
			_ = s.Q.UpsertLatest(ctx, store.UpsertLatestParams{
				ID:        uuid.NewString(),
				Ecosystem: r.Ecosystem,
				Name:      r.Name,
				Latest:    latPtr,
				CheckedAt: now,
				SourceUrl: srcPtr,
				Error:     errPtr,
			})
		}
		if err := s.noteFloatingDockerNames(ctx, kinds, onlyRepo); err != nil {
			return err
		}
	}

	// Refresh PostgreSQL-backed graph & derived tables after every scan (qits-4039 AC #5).
	if err := s.Graph.RefreshEdges(ctx); err != nil && s.Log != nil {
		s.Log.Warn("failed refreshing mt_dependency_edge after scan", "error", err)
	}
	if err := s.Graph.RefreshSummary(ctx); err != nil && s.Log != nil {
		s.Log.Warn("failed refreshing mt_artifact_dependent_summary after scan", "error", err)
	}
	_, _ = s.Q.BumpAdoptionGeneration(ctx)
	return undecided
}

// catalog is the git host's list, with the UUID of each entry's project.
func (s Service) catalog(ctx context.Context) ([]CatalogEntry, error) {
	entries, err := s.Catalog.ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	ids := s.projectIDs(ctx)
	entries = slices.Clone(entries)
	for i := range entries {
		entries[i].project = ids[entries[i].ProjectSlug]
	}
	s.saveProjects(ctx, entries)
	return entries, nil
}

// projectIDs is the UUID of every project by its slug: what qits-projects
// answers now, and what earlier scans stored for a slug it does not name or
// while it cannot be asked. A slug stored for two projects says nothing.
func (s Service) projectIDs(ctx context.Context) map[string]string {
	ids := map[string]string{}
	stored, err := s.Q.ProjectSlugs(ctx)
	if err != nil && s.Log != nil {
		s.Log.Warn("the stored slugs of the projects could not be read", "error", err)
	}
	for _, slug := range stored {
		ids[slug] = stored.ID(slug)
	}
	if s.Projects != nil {
		now, err := s.Projects.ProjectIDsBySlug(ctx)
		if err != nil && s.Log != nil {
			s.Log.Warn("the projects could not be read; the scan uses the slugs stored earlier", "error", err)
		}
		maps.Copy(ids, now)
	}
	delete(ids, "")
	return ids
}

// names is every name the catalog lists, once, in its order.
func names(entries []CatalogEntry) []string {
	var out []string
	seen := map[string]bool{"": true}
	for _, e := range entries {
		if !seen[e.Name] {
			seen[e.Name] = true
			out = append(out, e.Name)
		}
	}
	return out
}

// entryOf is the entry the inventory's row name stands for. The inventory has
// one row a name, so of the repositories several projects have under one name
// the row's own project keeps it, whatever becomes of the others; without a row
// it is the first one that is in use. It is an error, and nothing may be
// written, while the project of any of them is unknown, or while the row's own
// repository is listed without a name.
func (s Service) entryOf(ctx context.Context, entries []CatalogEntry, name string) (CatalogEntry, error) {
	var named []CatalogEntry
	nameless := map[string]bool{}
	for _, e := range entries {
		if e.Name == "" && e.CatalogID != "" {
			nameless[e.CatalogID] = true
		}
		if e.Name != name {
			continue
		}
		if e.project == "" {
			return CatalogEntry{}, fmt.Errorf("the project with the slug %q is unknown", e.ProjectSlug)
		}
		named = append(named, e)
	}
	if len(named) == 1 && len(nameless) == 0 {
		return named[0], nil
	}
	row, err := s.Q.GetRepository(ctx, name)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return CatalogEntry{}, fmt.Errorf("its row could not be read: %w", err)
	}
	if row.CatalogID != nil && nameless[*row.CatalogID] {
		return CatalogEntry{}, errors.New("the catalog lists the repository its row stands for without a name")
	}
	if len(named) == 1 {
		return named[0], nil
	}
	chosen := slices.IndexFunc(named, func(e CatalogEntry) bool { return row.Project != nil && *row.Project == e.project })
	if chosen < 0 {
		chosen = max(0, slices.IndexFunc(named, func(e CatalogEntry) bool { return e.Declared && !e.Archived }))
	}
	if s.Log != nil {
		s.Log.Warn("several projects have a repository of this name; the inventory holds one of them",
			"repository", name, "project", named[chosen].ProjectSlug, "projects", len(named))
	}
	return named[chosen], nil
}

// FloatingTagNote is the mt_latest error the latest refresh records for a
// Docker image every pin of which names a floating tag (debian:bookworm-slim,
// builder-image:jdk-25): such tags carry no version, so there is nothing to
// rank and no registry is asked. The row says the image was visited and why it
// has no latest, where its absence read as "never checked" (qits-4345).
const FloatingTagNote = "floating tag: the pinned tags carry no version to rank, so no latest is looked up"

// noteFloatingDockerNames writes the FloatingTagNote row for each Docker name
// in scope whose every pin, in any repository, is UNRESOLVED because its tag is
// not readable. Its pins stay UNRESOLVED, so the note never makes one pending.
// A floating pin carries no kind, so the scope is decided by what its name
// would be classified as: an image of the platform's own under INTERNAL, a
// third-party one under EXTERNAL, both under ALL. A name with any readable pin
// is not listed and keeps the ranked lookup (qits-4344).
func (s Service) noteFloatingDockerNames(ctx context.Context, kinds []string, onlyRepo string) error {
	rows, err := s.Q.ListFloatingDockerNamesForLatestRefresh(ctx, onlyRepo)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if !slices.Contains(kinds, s.Ownership.Classify(version.EcosystemDocker, r.Name)) || !allFloating(r.PinnedVersions) {
			continue
		}
		note := FloatingTagNote
		_ = s.Q.UpsertLatest(ctx, store.UpsertLatestParams{
			ID:        uuid.NewString(),
			Ecosystem: r.Ecosystem,
			Name:      r.Name,
			CheckedAt: s.now(),
			Error:     &note,
		})
	}
	return nil
}

// allFloating says that no tag in tags is a readable Docker version.
func allFloating(tags []string) bool {
	for _, t := range tags {
		if version.Readable(version.EcosystemDocker, t) {
			return false
		}
	}
	return len(tags) > 0
}

// unfinalized says that latest is an INTERNAL version a release published
// whose request has not finalized yet. The registry holds every published
// version, finalized or not, so the scan must not move the latest to it: that
// would hand consumers a release its request may still reject. A Go registry
// lists v0.YYYYMMDD.N, which the release recorded in its calver spelling.
func (s Service) unfinalized(ctx context.Context, eco, kind, name, latest string) bool {
	latest = strings.TrimSpace(latest)
	if latest == "" || !strings.EqualFold(kind, pending.KindInternal) {
		return false
	}
	versions := []string{latest}
	if calver, ok := version.CalverFromGo(latest); ok {
		versions = append(versions, calver)
	}
	held, err := s.Q.IsUnfinalizedPublishedVersion(ctx, store.IsUnfinalizedPublishedVersionParams{
		Ecosystem: strings.ToLower(strings.TrimSpace(eco)),
		Name:      name,
		Versions:  versions,
	})
	return err == nil && held
}

// saveProjects keeps the slug of every project the catalog names, whichever
// repository is scanned. A failed write costs the scan nothing: the slugs stay
// as they were until the next one.
func (s Service) saveProjects(ctx context.Context, entries []CatalogEntry) {
	slugs := make(map[string]string)
	for _, e := range entries {
		if e.project != "" {
			slugs[e.project] = e.ProjectSlug
		}
	}
	if len(slugs) == 0 {
		return
	}
	var p store.UpsertProjectsParams
	for _, id := range slices.Sorted(maps.Keys(slugs)) {
		p.Ids = append(p.Ids, id)
		p.Slugs = append(p.Slugs, slugs[id])
	}
	if err := s.Q.UpsertProjects(ctx, p); err != nil && s.Log != nil {
		s.Log.Warn("the projects' slugs could not be stored", "error", err)
	}
}

// unlistedMessage is the message on a row a full scan marks ABSENT.
const unlistedMessage = "the catalog no longer lists this repository"

// markUnlistedAbsent marks ABSENT every live row the catalog no longer lists,
// and drops its pins and groups. A missed RepositoryDeleted or
// RepositoryArchived event leaves such a row behind, and it then blocks
// archives for ever. The catalog lists every project's rows, and only the
// scan writes rows, so a row it does not list is gone. An empty list is
// never believed: it would retire every row. An entry without a name stands
// for the rows that hold its id; if that cannot be told, none is marked.
func (s Service) markUnlistedAbsent(ctx context.Context, entries []CatalogEntry) {
	if len(entries) == 0 {
		return
	}
	listed := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Name != "" {
			listed = append(listed, e.Name)
			continue
		}
		var held []string
		err := errors.New("it has no id either")
		if e.CatalogID != "" {
			held, err = s.Q.ListRepositoryNamesByCatalogID(ctx, e.CatalogID)
		}
		if err != nil {
			if s.Log != nil {
				s.Log.Warn("the catalog lists a repository without a name; no repository is marked absent", "error", err)
			}
			return
		}
		listed = append(listed, held...)
	}
	msg := unlistedMessage
	gone, err := s.Q.MarkUnlistedRepositoriesAbsent(ctx, store.MarkUnlistedRepositoriesAbsentParams{
		Message: &msg,
		Listed:  listed,
	})
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("could not mark unlisted repositories absent", "error", err)
		}
		return
	}
	for _, name := range gone {
		_ = s.Q.DeletePinsByRepository(ctx, name)
		_ = s.Q.DeleteGitlinkPinsByRepository(ctx, name)
		_ = s.Q.DeleteGroupsByRepository(ctx, name)
		_ = s.Q.DeleteDeploymentFilesByRepository(ctx, name)
		if s.Log != nil {
			s.Log.Info("repository marked absent: the catalog no longer lists it", "repository", name)
		}
	}
}

// ScanOne scans a single catalog entry's manifests and refreshes its inventory tables.
func (s Service) ScanOne(ctx context.Context, entry CatalogEntry) {
	entry.project = s.projectIDs(ctx)[entry.ProjectSlug]
	var listed []CatalogEntry
	if s.Catalog != nil {
		if entries, err := s.catalog(ctx); err == nil {
			listed = entries
		} else if s.Log != nil {
			s.Log.Warn("the catalog could not be listed; the gitlinked npm pins are left as they were", "repository", entry.Name, "error", err)
		}
	}
	s.scanRepository(ctx, entry, listed)
	_ = s.Graph.RefreshEdges(ctx)
	_ = s.Graph.RefreshSummary(ctx)
	_, _ = s.Q.BumpAdoptionGeneration(ctx)
}

// scanRepository scans one catalog entry at its main head. catalog is the
// whole catalog listing, which is how a gitlinked submodule finds its
// project; nil leaves the repository's gitlinked npm pins as they were.
func (s Service) scanRepository(ctx context.Context, entry CatalogEntry, catalog []CatalogEntry) {
	now := s.now()
	branch := entry.MainBranch
	if branch == "" {
		branch = "main"
	}
	if entry.Archived {
		_ = s.Q.UpsertRepository(ctx, store.UpsertRepositoryParams{
			Name:            entry.Name,
			Project:         optStr(entry.project),
			CatalogID:       optStr(entry.CatalogID),
			Archetype:       optStr(entry.Archetype),
			MainBranch:      optStr(branch),
			LastScanAt:      &now,
			Status:          "ARCHIVED",
			DependencyBumps: false,
		})
		_ = s.Q.DeletePinsByRepository(ctx, entry.Name)
		_ = s.Q.DeleteGitlinkPinsByRepository(ctx, entry.Name)
		_ = s.Q.DeleteGroupsByRepository(ctx, entry.Name)
		_ = s.Q.DeleteDeploymentFilesByRepository(ctx, entry.Name)
		return
	}
	if !entry.Declared {
		_ = s.Q.UpsertRepository(ctx, store.UpsertRepositoryParams{
			Name:            entry.Name,
			Project:         optStr(entry.project),
			CatalogID:       optStr(entry.CatalogID),
			Archetype:       optStr(entry.Archetype),
			MainBranch:      optStr(branch),
			LastScanAt:      &now,
			Status:          "UNDECLARED",
			DependencyBumps: false,
		})
		_ = s.Q.DeletePinsByRepository(ctx, entry.Name)
		_ = s.Q.DeleteGitlinkPinsByRepository(ctx, entry.Name)
		_ = s.Q.DeleteGroupsByRepository(ctx, entry.Name)
		_ = s.Q.DeleteDeploymentFilesByRepository(ctx, entry.Name)
		return
	}

	headSha, err := s.GitHost.HeadSha(ctx, entry.ProjectSlug, entry.Name, branch)
	if err != nil {
		msg := err.Error()
		_ = s.Q.UpsertRepository(ctx, store.UpsertRepositoryParams{
			Name:            entry.Name,
			Project:         optStr(entry.project),
			CatalogID:       optStr(entry.CatalogID),
			Archetype:       optStr(entry.Archetype),
			MainBranch:      optStr(branch),
			LastScanAt:      &now,
			Status:          "UNREACHABLE",
			Message:         &msg,
			DependencyBumps: true,
		})
		return
	}

	tree, err := s.GitHost.ListTree(ctx, entry.ProjectSlug, entry.Name, headSha)
	if err != nil {
		msg := err.Error()
		_ = s.Q.UpsertRepository(ctx, store.UpsertRepositoryParams{
			Name:            entry.Name,
			Project:         optStr(entry.project),
			CatalogID:       optStr(entry.CatalogID),
			Archetype:       optStr(entry.Archetype),
			MainBranch:      optStr(branch),
			LastScanAt:      &now,
			HeadSha:         optStr(headSha),
			Status:          "UNREACHABLE",
			Message:         &msg,
			DependencyBumps: true,
		})
		return
	}

	var pactProviders []string
	providerClaims := []string{entry.Name}
	gitlinks := make(map[string]string) // path -> sha

	for _, te := range tree {
		if te.Type == "commit" && te.Sha != "" {
			gitlinks[te.Path] = te.Sha
		}
	}

	// Read .config/qits/release.yml and .config/qits/maintenance.yml if present.
	if content, ok, err := s.GitHost.ReadBlob(ctx, entry.ProjectSlug, entry.Name, headSha, ".config/qits/release.yml"); err == nil && ok {
		pactProviders = manifest.ParseReleasePacts(content).Providers
		providerClaims = manifest.ParseReleaseProviders(content, entry.Name).Names()
	}
	// A maintenance.yml githost fails to serve reads as none, as it always has.
	maintCfg, _, perr := s.maintenanceConfig(ctx, entry.ProjectSlug, entry.Name, headSha)
	if perr != nil {
		// A file that cannot be read says nothing about holds or ignore, so
		// no bump may trust the row: CONFIG_ERROR, with pins, groups, pact
		// edges, claims and deployment files as the last good scan left
		// them. dependency_bumps, its reason and holds are kept too (the
		// query does not write them), so fixing the file restores the row.
		msg := perr.Error()
		_ = s.Q.MarkRepositoryConfigError(ctx, store.MarkRepositoryConfigErrorParams{
			Name:       entry.Name,
			Project:    optStr(entry.project),
			CatalogID:  optStr(entry.CatalogID),
			Archetype:  optStr(entry.Archetype),
			MainBranch: optStr(branch),
			LastScanAt: &now,
			HeadSha:    optStr(headSha),
			Message:    &msg,
		})
		return
	}
	ignored := ignoredEcosystems(maintCfg)

	// Parse manifests from tree. A manifest the tree lists but githost does
	// not serve leaves the repository UNREACHABLE with its pins as they were:
	// replacing them with what could be read would drop pins (and the GC keeps
	// read from them) for a blip on one blob.
	parsedPins, err := s.readManifests(ctx, entry.ProjectSlug, entry.Name, headSha, tree, gitlinks, ignored)
	if err != nil {
		msg := err.Error()
		_ = s.Q.UpsertRepository(ctx, store.UpsertRepositoryParams{
			Name:            entry.Name,
			Project:         optStr(entry.project),
			CatalogID:       optStr(entry.CatalogID),
			Archetype:       optStr(entry.Archetype),
			MainBranch:      optStr(branch),
			LastScanAt:      &now,
			HeadSha:         optStr(headSha),
			Status:          "UNREACHABLE",
			Message:         &msg,
			DependencyBumps: true,
		})
		return
	}

	depBumps := true
	if maintCfg.DependencyBumps != nil {
		depBumps = *maintCfg.DependencyBumps
	}
	holds := maintCfg.Holds
	if holds == nil {
		holds = []string{}
	}
	rawHolds, _ := json.Marshal(holds)
	holdsJSON := string(rawHolds)
	_ = s.Q.UpsertRepository(ctx, store.UpsertRepositoryParams{
		Name:                  entry.Name,
		Project:               optStr(entry.project),
		CatalogID:             optStr(entry.CatalogID),
		Archetype:             optStr(entry.Archetype),
		MainBranch:            optStr(branch),
		LastScanAt:            &now,
		HeadSha:               optStr(headSha),
		Status:                "OK",
		DependencyBumps:       depBumps,
		DependencyBumpsReason: optStr(maintCfg.BumpsReason),
		Holds:                 &holdsJSON,
	})

	// Replace pins, main pins, groups, and pact edges for this repository.
	_ = s.Q.DeletePinsByRepository(ctx, entry.Name)
	_ = s.Q.DeleteMainPinsByRepository(ctx, entry.Name)
	for _, p := range manifest.DedupePins(parsedPins) {
		_ = s.Q.InsertPin(ctx, store.InsertPinParams{
			ID:           uuid.NewString(),
			Repository:   entry.Name,
			ManifestPath: p.ManifestPath,
			Ecosystem:    p.Ecosystem,
			Name:         p.Name,
			Version:      p.Version,
			Range:        p.Range,
			Kind:         p.Kind,
			Location:     p.Location,
		})
		if (p.Kind == pending.KindInternal && p.Ecosystem != version.EcosystemGitlink) ||
			(p.Kind == pending.KindExternal && p.Ecosystem == version.EcosystemDocker) {
			_ = s.Q.InsertMainPin(ctx, store.InsertMainPinParams{
				ID:           uuid.NewString(),
				Repository:   entry.Name,
				Sha:          headSha,
				Ecosystem:    p.Ecosystem,
				Name:         p.Name,
				Version:      p.Version,
				ManifestPath: p.ManifestPath,
				Kind:         p.Kind,
			})
		}
	}

	if catalog != nil {
		s.recordGitlinkNpmPins(ctx, entry, parsedPins, catalog)
	}

	_ = s.Q.DeleteGroupsByRepository(ctx, entry.Name)
	intKind := pending.KindInternal
	extKind := pending.KindExternal
	_ = s.Q.InsertGroup(ctx, store.InsertGroupParams{
		ID: uuid.NewString(), Repository: entry.Name, Name: "dependencies",
		Ordinal: 0, Patterns: "[]", Source: "DEFAULT", Kind: &intKind,
	})
	_ = s.Q.InsertGroup(ctx, store.InsertGroupParams{
		ID: uuid.NewString(), Repository: entry.Name, Name: "external",
		Ordinal: 1, Patterns: "[]", Source: "DEFAULT", Kind: &extKind,
	})

	_ = s.Q.DeletePactEdgesByConsumer(ctx, entry.Name)
	for _, prov := range pactProviders {
		_ = s.Q.InsertPactEdge(ctx, store.InsertPactEdgeParams{
			ID:                 uuid.NewString(),
			ConsumerRepository: entry.Name,
			ProviderRepository: prov,
		})
	}

	// The provider names this repository serves (qits-4195): a pact edge for a
	// name another live repository claims does not block archiving the target.
	_ = s.Q.DeleteProviderClaimsByRepository(ctx, entry.Name)
	for _, name := range providerClaims {
		_ = s.Q.InsertProviderClaim(ctx, store.InsertProviderClaimParams{
			ID:           uuid.NewString(),
			Repository:   entry.Name,
			ProviderName: name,
		})
	}

	s.recordDeploymentFiles(ctx, entry, headSha, tree, maintCfg.MemoryLimit)

	s.markReleasesOnMain(ctx, entry, headSha)

	s.recordGitlinkLatest(ctx, entry, branch, headSha)
}

// recordDeploymentFiles replaces the repository's mt_deployment_file rows with
// its deployment files at headSha (qits-3831): the application each deploys,
// its declared memory limit, and the floor and opt-out maintenance.yml sets
// for it. A file that cannot be read keeps a row naming the problem.
func (s Service) recordDeploymentFiles(ctx context.Context, entry CatalogEntry, headSha string, tree []TreeEntry, cfg manifest.MemoryLimitConfig) {
	_ = s.Q.DeleteDeploymentFilesByRepository(ctx, entry.Name)
	now := s.now()
	enabled := cfg.Enabled == nil || *cfg.Enabled
	for _, te := range tree {
		if te.Type != "blob" {
			continue
		}
		if _, ok := memlimit.IsDeploymentFile(te.Path); !ok {
			continue
		}
		content, ok, err := s.GitHost.ReadBlob(ctx, entry.ProjectSlug, entry.Name, headSha, te.Path)
		var f memlimit.DeploymentFile
		switch {
		case err != nil:
			f = memlimit.ParseDeploymentFile(entry.Name, te.Path, "")
			f.Problem = te.Path + " could not be read: " + err.Error()
		case !ok:
			continue
		default:
			f = memlimit.ParseDeploymentFile(entry.Name, te.Path, content)
		}
		problems := []string{}
		if f.Problem != "" {
			problems = append(problems, f.Problem)
		}
		if cfg.Problem != "" {
			problems = append(problems, cfg.Problem)
		}
		floor := cfg.FloorFor(f.Application)
		if floor != "" {
			if _, err := memlimit.ParseSize(floor); err != nil {
				problems = append(problems, "the memory-limit floor in .config/qits/maintenance.yml is skipped: "+err.Error())
				if s.Log != nil {
					s.Log.Warn("memory-limit floor skipped", "repository", entry.Name, "application", f.Application, "floor", floor, "error", err)
				}
				floor = ""
			}
		}
		var problem *string
		if len(problems) > 0 {
			p := strings.Join(problems, "; ")
			problem = &p
		}
		_ = s.Q.InsertDeploymentFile(ctx, store.InsertDeploymentFileParams{
			ID:                 uuid.NewString(),
			Repository:         entry.Name,
			Path:               te.Path,
			Application:        f.Application,
			Memory:             optStr(f.Memory),
			HeadSha:            optStr(headSha),
			Floor:              optStr(floor),
			MemoryLimitEnabled: enabled,
			MemoryLimitReason:  optStr(cfg.Reason),
			Problem:            problem,
			ScannedAt:          now,
		})
	}
}

// markReleasesOnMain flips mt_release.on_main to TRUE for any release whose
// commit is already at or reachable from main's headSha (matching Java
// ScanService.java). Must run after mt_main_pin is replaced for headSha so
// main's pins are already stored before retiring release ledger rows.
func (s Service) markReleasesOnMain(ctx context.Context, entry CatalogEntry, headSha string) {
	rels, err := s.Q.ListReleasesByRepository(ctx, entry.Name)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("failed to list releases for on_main check", "repository", entry.Name, "error", err)
		}
		return
	}
	for _, rel := range rels {
		if rel.OnMain {
			continue
		}
		if pending.SameGitlinkSha(rel.Sha, headSha) {
			if err := s.Q.MarkReleaseOnMain(ctx, store.MarkReleaseOnMainParams{
				Repository: entry.Name,
				Version:    rel.Version,
			}); err != nil && s.Log != nil {
				s.Log.Warn("failed to mark release on_main", "repository", entry.Name, "version", rel.Version, "error", err)
			}
			continue
		}
		contained, err := s.GitHost.Contains(ctx, entry.ProjectSlug, entry.Name, rel.Sha, headSha)
		if err != nil {
			if s.Log != nil {
				s.Log.Debug("release kept off main: githost contains failed", "repository", entry.Name, "version", rel.Version, "error", err)
			}
			continue
		}
		if contained {
			if err := s.Q.MarkReleaseOnMain(ctx, store.MarkReleaseOnMainParams{
				Repository: entry.Name,
				Version:    rel.Version,
			}); err != nil && s.Log != nil {
				s.Log.Warn("failed to mark release on_main", "repository", entry.Name, "version", rel.Version, "error", err)
			}
		}
	}
}

// maintenanceConfigPath is a repository's own maintenance configuration.
const maintenanceConfigPath = ".config/qits/maintenance.yml"

// maintenanceConfig reads maintenance.yml at ref. readErr is githost failing
// to serve it; an absent file is the zero config and no error. parseErr is a
// file that is there and cannot be read.
func (s Service) maintenanceConfig(ctx context.Context, project, repo, ref string) (cfg manifest.MaintenanceFile, readErr, parseErr error) {
	content, ok, err := s.GitHost.ReadBlob(ctx, project, repo, ref, maintenanceConfigPath)
	if err != nil {
		return manifest.MaintenanceFile{}, err, nil
	}
	if !ok {
		return manifest.MaintenanceFile{}, nil, nil
	}
	parsed, perr := manifest.ParseMaintenanceConfig(content)
	if perr != nil {
		return manifest.MaintenanceFile{}, nil, perr
	}
	return parsed, nil, nil
}

// ignoredEcosystems is maintenance.yml's ignore: as a set.
func ignoredEcosystems(cfg manifest.MaintenanceFile) map[string]bool {
	ignored := make(map[string]bool, len(cfg.Ignore))
	for _, e := range cfg.Ignore {
		ignored[e] = true
	}
	return ignored
}

// submoduleOf finds the repository a gitlink of a repository of project names:
// the project's own of that name, else the only one another project has, which
// the gitlinked commit then proves. ok false is a repository this platform does
// not catalogue. An error is a catalog that does not tell: several other
// projects have the name, or an entry without a name may be the one.
func submoduleOf(entries []CatalogEntry, project, name string) (sub CatalogEntry, ok bool, err error) {
	var others []CatalogEntry
	nameless := false
	for _, e := range entries {
		switch {
		case e.Name == "":
			nameless = true
		case e.Name == name && e.ProjectSlug == project:
			return e, true, nil
		case e.Name == name:
			others = append(others, e)
		}
	}
	switch {
	case len(others) > 1:
		return CatalogEntry{}, false, fmt.Errorf("%d other projects have a repository %s", len(others), name)
	case nameless:
		return CatalogEntry{}, false, fmt.Errorf("the catalog lists a repository without a name, which may be %s", name)
	case len(others) == 1:
		return others[0], true, nil
	}
	return CatalogEntry{}, false, nil
}

// gitlinkTreePin is one npm pin of a submodule's tree, as mt_gitlink_tree
// stores it (and inventory's releasePins reads it).
type gitlinkTreePin struct {
	Name         string `json:"name"`
	Version      string `json:"version"`
	ManifestPath string `json:"manifestPath"`
}

// recordGitlinkNpmPins replaces repository's mt_gitlink_pin rows with the
// INTERNAL npm pins its gitlinked submodules' lockfiles hold at the gitlinked
// commits (Java GitlinkNpmPins, qits-740): what the artifact GC keeps for the
// code a gitlink builds in. Each gitlink pin whose submodule the catalog lists
// is read at its sha, honouring the submodule's own maintenance.yml ignore:.
// A commit's tree never changes, so one read per (submodule, sha) is cached in
// mt_gitlink_tree for good, an empty one too. A tree that cannot be read is
// not cached: that gitlink keeps the rows it reached before, and the next scan
// asks again. The rows are replaced in one transaction, so a /pins read never
// sees the keep-set with a hole in it.
func (s Service) recordGitlinkNpmPins(ctx context.Context, entry CatalogEntry, pins []manifest.ParsedPin, catalog []CatalogEntry) {
	repository := entry.Name
	var rows []store.InsertGitlinkPinParams
	var previous []store.MtGitlinkPin
	previousRead := false
	for _, pin := range pins {
		if pin.Ecosystem != version.EcosystemGitlink {
			continue
		}
		gitlinkPath := strings.TrimPrefix(pin.Location, "submodule:")
		submodule, sha := pin.Name, strings.TrimSpace(pin.Version)
		sub, ok, unclear := submoduleOf(catalog, entry.ProjectSlug, submodule)
		if (!ok && unclear == nil) || sha == "" || gitlinkPath == "" {
			// Not a repository this platform catalogues: there is no
			// project to address it under, and nothing of ours is built from it.
			continue
		}
		var tree []gitlinkTreePin
		if unclear == nil {
			tree, ok = s.gitlinkTree(ctx, repository, gitlinkPath, sub, sha)
		} else if s.Log != nil {
			s.Log.Warn("a gitlinked submodule's repository is not clear; the npm pins it reached last time are kept",
				"repository", repository, "gitlink", gitlinkPath, "submodule", submodule, "error", unclear)
		}
		if !ok {
			if !previousRead {
				prev, err := s.Q.ListGitlinkPinsByRepository(ctx, repository)
				if err != nil {
					if s.Log != nil {
						s.Log.Warn("the previous gitlinked npm pins could not be read; they are left as they were", "repository", repository, "error", err)
					}
					return
				}
				previous, previousRead = prev, true
			}
			for _, kept := range previous {
				if kept.GitlinkPath == gitlinkPath {
					rows = append(rows, store.InsertGitlinkPinParams{
						GitlinkPath: kept.GitlinkPath, Submodule: kept.Submodule, Sha: kept.Sha,
						Ecosystem: kept.Ecosystem, Name: kept.Name, Version: kept.Version, ManifestPath: kept.ManifestPath,
					})
				}
			}
			continue
		}
		for _, tp := range tree {
			if s.Ownership.Classify(version.EcosystemNPM, tp.Name) != pending.KindInternal {
				continue
			}
			rows = append(rows, store.InsertGitlinkPinParams{
				GitlinkPath: gitlinkPath, Submodule: submodule, Sha: sha,
				Ecosystem: version.EcosystemNPM, Name: tp.Name, Version: tp.Version,
				ManifestPath: gitlinkPath + "/" + tp.ManifestPath,
			})
		}
	}
	err := s.Q.InTx(ctx, func(q *store.Queries) error {
		if err := q.DeleteGitlinkPinsByRepository(ctx, repository); err != nil {
			return err
		}
		for _, r := range rows {
			r.ID = uuid.NewString()
			r.Repository = repository
			if err := q.InsertGitlinkPin(ctx, r); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil && s.Log != nil {
		s.Log.Warn("the gitlinked npm pins could not be written; they are left as they were", "repository", repository, "error", err)
	}
}

// gitlinkTree is the submodule's npm pins at sha: cached, or read and cached.
// False is a tree that could not be read, which is not cached.
func (s Service) gitlinkTree(ctx context.Context, repository, gitlinkPath string, sub CatalogEntry, sha string) ([]gitlinkTreePin, bool) {
	cached, err := s.Q.GetGitlinkTree(ctx, store.GetGitlinkTreeParams{Submodule: sub.Name, Sha: sha})
	switch {
	case err == nil:
		var out []gitlinkTreePin
		if jerr := json.Unmarshal([]byte(cached.Pins), &out); jerr == nil {
			return out, true
		}
		// A cache row that cannot be read is read again from the tree.
	case !errors.Is(err, pgx.ErrNoRows):
		if s.Log != nil {
			s.Log.Warn("the gitlink tree cache could not be read", "repository", repository, "gitlink", gitlinkPath, "submodule", sub.Name, "sha", sha, "error", err)
		}
		return nil, false
	}
	unreadable := func(err error) ([]gitlinkTreePin, bool) {
		if s.Log != nil {
			s.Log.Warn("a gitlinked submodule's tree could not be read; the npm pins it reached last time are kept",
				"repository", repository, "gitlink", gitlinkPath, "submodule", sub.Name, "sha", sha, "error", err)
		}
		return nil, false
	}
	if sub.ProjectSlug == "" {
		return unreadable(errors.New("the catalog names no project for it"))
	}
	tree, err := s.GitHost.ListTree(ctx, sub.ProjectSlug, sub.Name, sha)
	if err != nil {
		return unreadable(err)
	}
	cfg, readErr, parseErr := s.maintenanceConfig(ctx, sub.ProjectSlug, sub.Name, sha)
	if readErr != nil {
		return unreadable(readErr)
	}
	if parseErr != nil && s.Log != nil {
		s.Log.Warn("a gitlinked submodule's maintenance.yml cannot be read; nothing is ignored",
			"repository", repository, "submodule", sub.Name, "sha", sha, "error", parseErr)
	}
	// Only npm is kept, so no other manifest is read.
	ignored := ignoredEcosystems(cfg)
	for _, eco := range []string{version.EcosystemMaven, version.EcosystemDocker, version.EcosystemGo, version.EcosystemGitlink} {
		ignored[eco] = true
	}
	parsed, err := s.readManifests(ctx, sub.ProjectSlug, sub.Name, sha, tree, nil, ignored)
	if err != nil {
		return unreadable(err)
	}
	out := []gitlinkTreePin{}
	for _, p := range parsed {
		if p.Ecosystem != version.EcosystemNPM || p.Kind == pending.KindUnresolved || p.Kind == pending.KindReactor {
			continue
		}
		out = append(out, gitlinkTreePin{Name: p.Name, Version: p.Version, ManifestPath: p.ManifestPath})
	}
	raw, _ := json.Marshal(out)
	if err := s.Q.UpsertGitlinkTree(ctx, store.UpsertGitlinkTreeParams{
		ID: uuid.NewString(), Submodule: sub.Name, Sha: sha, Pins: string(raw), ReadAt: s.now(),
	}); err != nil && s.Log != nil {
		s.Log.Warn("the gitlink tree could not be cached", "submodule", sub.Name, "sha", sha, "error", err)
	}
	return out, true
}

// recordGitlinkLatest sets the repository's gitlink mt_latest row to the
// ledger release its main head headSha carries (Java MainHeadLatest, qits-1257
// and qits-1823). It runs for every OK repository, since any repository may be
// gitlinked by another; it is the only writer of gitlink latest rows.
//
// The ledger labels a known commit, it never finds the newest release: the
// release whose sha is the head, the highest version where two tags name one
// commit. The row is overwritten rather than moved forward, because repairing
// a row that names a release main never received is a move backwards. A head
// that carries no release the ledger knows leaves the row as it was.
//
// A head that labels OLDER than the row may be a stale read of main, so the git
// host is asked whether the branch (by name, resolved afresh) contains the
// row's commit: yes keeps the row, no overwrites it, and no answer keeps it
// until a later scan decides.
//
// Deliberate difference from Java: there is no event-time writer. Java wrote
// this row on a main push as well, to get ahead of its scan debounce; here
// every SCMRelease and finalize requests its own scan, with no debounce, and
// any other move of main one after bus.MainMoveWait, so the scan is the one
// writer. Java's boot reconcile is the boot scan (RequestAtBoot). Store errors
// are logged and the scan goes on, as for the surrounding scan writes.
func (s Service) recordGitlinkLatest(ctx context.Context, entry CatalogEntry, branch, headSha string) {
	rels, err := s.Q.ListReleasesByRepository(ctx, entry.Name)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("failed to list releases for the gitlink latest", "repository", entry.Name, "error", err)
		}
		return
	}
	found := ""
	for _, rel := range rels {
		if rel.Version == "" || !pending.SameGitlinkSha(rel.Sha, headSha) {
			continue
		}
		if found == "" || version.Newer(version.EcosystemGitlink, found, rel.Version) {
			found = rel.Version
		}
	}

	row, err := s.Q.GetLatest(ctx, store.GetLatestParams{Lower: version.EcosystemGitlink, Name: entry.Name})
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		if s.Log != nil {
			s.Log.Warn("failed to read the gitlink latest", "repository", entry.Name, "error", err)
		}
		return
	}
	rowLatest, rowSha := "", ""
	if exists && row.Latest != nil {
		rowLatest = *row.Latest
	}
	if exists && row.SourceUrl != nil {
		rowSha, _ = pending.ReadGitlinkSha(*row.SourceUrl)
	}

	if found == "" {
		if s.Log != nil {
			s.Log.Debug("the main head carries no release the ledger knows; the gitlink latest is left as it was",
				"repository", entry.Name, "head", headSha, "latest", rowLatest)
		}
		return
	}
	if rowLatest == found && rowSha != "" && pending.SameGitlinkSha(rowSha, headSha) {
		return
	}
	if rowLatest != "" && rowSha != "" && version.Newer(version.EcosystemGitlink, found, rowLatest) {
		if s.staleHead(ctx, entry, branch, headSha, found, rowLatest, rowSha) {
			return
		}
	}
	src := pending.FormatGitlinkSha(headSha)
	if err := s.Q.UpsertLatest(ctx, store.UpsertLatestParams{
		ID:        uuid.NewString(),
		Ecosystem: version.EcosystemGitlink,
		Name:      entry.Name,
		Latest:    &found,
		CheckedAt: s.now(),
		SourceUrl: &src,
	}); err != nil {
		if s.Log != nil {
			s.Log.Warn("failed to write the gitlink latest", "repository", entry.Name, "version", found, "error", err)
		}
		return
	}
	if s.Log != nil {
		s.Log.Info("the gitlink latest is the release the main head carries",
			"repository", entry.Name, "version", found, "head", headSha, "was", rowLatest)
	}
}

// staleHead says that a head labelling headVersion, older than the row's
// rowLatest at rowSha, is a stale read and the row stays (qits-1823): the
// branch contains the row's commit, or that cannot be asked or answered.
func (s Service) staleHead(ctx context.Context, entry CatalogEntry, branch, headSha, headVersion, rowLatest, rowSha string) bool {
	contained, err := s.GitHost.Contains(ctx, entry.ProjectSlug, entry.Name, rowSha, branch)
	switch {
	case err != nil:
		if s.Log != nil {
			s.Log.Warn("the main head labels older than the gitlink latest and whether main contains the row's commit could not be read; the row is kept",
				"repository", entry.Name, "head", headSha, "headVersion", headVersion, "latest", rowLatest, "latestSha", rowSha, "error", err)
		}
		return true
	case contained:
		if s.Log != nil {
			s.Log.Warn("the main head labels older than the gitlink latest, which main already contains: the head read was stale and the row is kept",
				"repository", entry.Name, "head", headSha, "headVersion", headVersion, "latest", rowLatest, "latestSha", rowSha)
		}
		return true
	}
	if s.Log != nil {
		s.Log.Info("the gitlink latest is not on main; it moves back to the release the main head carries",
			"repository", entry.Name, "latest", rowLatest, "latestSha", rowSha, "headVersion", headVersion, "head", headSha)
	}
	return false
}

// readManifests reads every manifest the tree lists at ref and parses its pins.
// A listed manifest that githost fails to serve, or answers absent, is an
// error naming every such path; a manifest of an ignored ecosystem (maintenance.yml
// `ignore:`) is not read at all, so it cannot fail the scan; a root pom.xml or package-lock.json the tree
// does not list is simply absent.
func (s Service) readManifests(ctx context.Context, project, repo, ref string, tree []TreeEntry, gitlinks map[string]string, ignored map[string]bool) ([]manifest.ParsedPin, error) {
	listed := make(map[string]bool, len(tree))
	for _, te := range tree {
		if te.Type == "blob" {
			listed[te.Path] = true
		}
	}
	var unserved []string
	read := func(p string) (string, bool) {
		content, ok, err := s.GitHost.ReadBlob(ctx, project, repo, ref, p)
		switch {
		case err != nil:
			unserved = append(unserved, p+" ("+err.Error()+")")
			return "", false
		case !ok:
			if listed[p] {
				unserved = append(unserved, p+" (listed but not served)")
			}
			return "", false
		}
		return content, true
	}

	var parsedPins []manifest.ParsedPin
	var rootProps map[string]manifest.PomProp
	if ignored[version.EcosystemMaven] {
		// not read: neither the root pom nor its properties are needed
	} else if content, ok := read("pom.xml"); ok {
		var p []manifest.ParsedPin
		p, rootProps = manifest.ParsePom("pom.xml", content, s.Ownership, nil)
		parsedPins = append(parsedPins, p...)
	}
	for _, te := range tree {
		if te.Type != "blob" || NotAManifest(te.Path) {
			continue
		}
		base := path.Base(te.Path)
		switch {
		case base == "pom.xml" && te.Path != "pom.xml":
			if ignored[version.EcosystemMaven] {
				continue
			}
			if content, ok := read(te.Path); ok {
				p, _ := manifest.ParsePom(te.Path, content, s.Ownership, rootProps)
				parsedPins = append(parsedPins, p...)
			}
		case manifest.IsGradleCatalog(te.Path):
			if ignored[version.EcosystemMaven] {
				continue
			}
			if content, ok := read(te.Path); ok {
				parsedPins = append(parsedPins, manifest.ParseGradleCatalog(te.Path, content, s.Ownership)...)
			}
		case base == "package.json":
			if ignored[version.EcosystemNPM] {
				continue
			}
			if content, ok := read(te.Path); ok {
				lockContent := ""
				if lockPath := path.Join(path.Dir(te.Path), "package-lock.json"); listed[lockPath] {
					lockContent, _ = read(lockPath)
				}
				parsedPins = append(parsedPins, manifest.ParsePackageJSON(te.Path, content, lockContent, s.Ownership)...)
			}
		case IsDockerfile(base):
			if ignored[version.EcosystemDocker] {
				continue
			}
			if content, ok := read(te.Path); ok {
				parsedPins = append(parsedPins, manifest.ParseDockerfile(te.Path, content, s.Ownership)...)
			}
		case base == "go.mod":
			if ignored[version.EcosystemGo] {
				continue
			}
			if content, ok := read(te.Path); ok {
				parsedPins = append(parsedPins, manifest.ParseGoMod(te.Path, content, s.Ownership)...)
			}
		case te.Path == ".gitmodules":
			if ignored[version.EcosystemGitlink] {
				continue
			}
			if content, ok := read(te.Path); ok {
				for _, gm := range manifest.ParseGitmodules(content) {
					if sha, exists := gitlinks[gm.Path]; exists {
						parsedPins = append(parsedPins, manifest.ParsedPin{
							ManifestPath: gm.Path,
							Ecosystem:    version.EcosystemGitlink,
							Name:         gm.Name,
							Version:      sha,
							Kind:         pending.KindInternal,
							Location:     "submodule:" + gm.Path,
						})
					}
				}
			}
		}
	}
	if len(unserved) > 0 {
		return nil, fmt.Errorf("githost did not serve %s", strings.Join(unserved, ", "))
	}
	return parsedPins, nil
}

func optStr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

// IsDockerfile says that a file name is a Dockerfile the scan reads for pins:
// Dockerfile, Dockerfile.<x> and <x>.Dockerfile, case-sensitive (qits-3999). The
// retired Java service read <name>.Dockerfile, such as qits-build-images-oci's
// root release-tools.Dockerfile, which the Go scan missed, so qits/qits-release
// had no dependents and no bump.
func IsDockerfile(base string) bool {
	if base == "Dockerfile" {
		return true
	}
	return (strings.HasPrefix(base, "Dockerfile.") && len(base) > len("Dockerfile.")) ||
		(strings.HasSuffix(base, ".Dockerfile") && len(base) > len(".Dockerfile"))
}

// NotAManifest says that a file below a test tree or in vendored code is no
// manifest of the repository, whatever its name: a scan takes no pin from it
// (qits-4066). qits-bootstrap-cli keeps snapshots of the estate's Dockerfiles in
// src/test/resources/estate/, and a bump that moves a snapshot breaks it. The
// Java service read Dockerfiles only at the root and in docker/, and skipped
// vendor/ and testdata/ for go.mod.
func NotAManifest(p string) bool {
	segments := strings.Split(p, "/")
	for i, seg := range segments[:len(segments)-1] {
		switch seg {
		case "testdata", "vendor", "node_modules":
			return true
		case "src":
			if i+1 < len(segments)-1 && segments[i+1] == "test" {
				return true
			}
		}
	}
	return false
}

// RequestAtBoot asks for an INTERNAL scan of every repository when the service
// starts (qits-4066). A scan runs only on a repository's own events, so the
// pins stored by an older parser stay as they were until the repository moves.
// A parser fix then does not reach them, and every bump of such a pin fails.
// The boot scan rewrites them all with the parser that is now running.
func (s Service) RequestAtBoot(ctx context.Context) (string, error) {
	return s.Request(ctx, "INTERNAL", "", "BOOT")
}
