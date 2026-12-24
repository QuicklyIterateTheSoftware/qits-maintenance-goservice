package scan

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/manifest"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// ErrNotHeld says the git host answered that it does not hold a revision: a
// tag or a commit it lacks. The same question gets the same answer for ever,
// so a release that names one is logged and settled rather than retried.
var ErrNotHeld = errors.New("the git host does not hold that revision")

// ErrNoGitHost says the service was built without a git host to read from.
var ErrNoGitHost = errors.New("no git host is configured to read released trees from")

// RecordRelease reads a released tag from githost and records its mt_release +
// mt_release_pin rows so GET /maintenance/api/pins has a complete ledger. It
// is the heal's path: it has no event, so the release's time is now.
func (s Service) RecordRelease(ctx context.Context, project, repo, tagVersion string) error {
	if s.GitHost == nil || project == "" || repo == "" || tagVersion == "" {
		return nil
	}
	project, err := s.gitProject(ctx, project)
	if err != nil {
		return err
	}
	return s.recordTaggedRelease(ctx, project, repo, tagVersion, s.now())
}

// RecordResolvedRelease records the release an SCMRelease announced: the
// row, at the event's time, and the pins of the tree at sha (qits-4316). The
// tree is read at the commit the release carries and never at the tag a
// second time (Java qits-1733). A blank sha falls back to reading the tag.
//
// The failure split is the caller's to act on: an error wrapping ErrNotHeld
// means the git host lacks the commit or tag and asking again cannot help;
// any other error (an unreachable git host, a tree or a listed manifest it
// would not serve, the database) is worth asking again. Nothing is written
// unless the row and every pin are.
func (s Service) RecordResolvedRelease(ctx context.Context, project, repo, ver, sha string, occurredAt time.Time) error {
	if s.GitHost == nil {
		return ErrNoGitHost
	}
	project, repo, ver, sha = strings.TrimSpace(project), strings.TrimSpace(repo), strings.TrimSpace(ver), strings.TrimSpace(sha)
	if project == "" || repo == "" || ver == "" {
		return fmt.Errorf("a release needs a project, a repository and a version (got %q, %q, %q)", project, repo, ver)
	}
	project, err := s.gitProject(ctx, project)
	if err != nil {
		return err
	}
	if occurredAt.IsZero() {
		occurredAt = s.now()
	}
	if sha == "" {
		return s.recordTaggedRelease(ctx, project, repo, ver, occurredAt.UTC())
	}
	return s.recordReleaseAt(ctx, project, repo, ver, sha, occurredAt.UTC())
}

// gitProject is store.Queries.GitProject; without a store the project as given.
func (s Service) gitProject(ctx context.Context, project string) (string, error) {
	if s.Q == nil {
		return project, nil
	}
	return s.Q.GitProject(ctx, project)
}

// recordTaggedRelease resolves refs/tags/<version>, then the bare tag name,
// and records the release at the commit it names. A git host that could not
// be asked about the full ref is the answer, even when the bare name is not
// held: only two "not held" answers make the release one the host lacks.
func (s Service) recordTaggedRelease(ctx context.Context, project, repo, tagVersion string, occurredAt time.Time) error {
	sha, err := s.GitHost.HeadSha(ctx, project, repo, "refs/tags/"+tagVersion)
	if err != nil {
		bare, bareErr := s.GitHost.HeadSha(ctx, project, repo, tagVersion)
		if bareErr != nil {
			if !errors.Is(err, ErrNotHeld) {
				return err
			}
			return bareErr
		}
		sha = bare
	}
	return s.recordReleaseAt(ctx, project, repo, tagVersion, sha, occurredAt)
}

// recordReleaseAt reads the tree at sha and writes the release row and its
// pins in one transaction: a release row without its pins is what blinds the
// heal, so either both land or neither does.
func (s Service) recordReleaseAt(ctx context.Context, project, repo, ver, sha string, occurredAt time.Time) error {
	tree, err := s.GitHost.ListTree(ctx, project, repo, sha)
	if err != nil {
		return err
	}
	gitlinks := make(map[string]string)
	for _, te := range tree {
		if te.Type == "commit" && te.Sha != "" {
			gitlinks[te.Path] = te.Sha
		}
	}
	// A manifest the tree lists but githost does not serve fails the record
	// rather than storing a release with fewer pins than it carries.
	parsedPins, err := s.readManifests(ctx, project, repo, sha, tree, gitlinks, nil)
	if err != nil {
		return err
	}
	return s.Q.InTx(ctx, func(q *store.Queries) error {
		relID, err := q.UpsertRelease(ctx, store.UpsertReleaseParams{
			ID:         uuid.NewString(),
			Repository: repo,
			Version:    ver,
			Sha:        sha,
			OccurredAt: occurredAt,
			OnMain:     false,
		})
		if err != nil {
			return err
		}
		if err := q.DeleteReleasePins(ctx, relID); err != nil {
			return err
		}
		for _, p := range manifest.DedupePins(parsedPins) {
			if p.Kind != pending.KindInternal && !(p.Kind == pending.KindExternal && p.Ecosystem == version.EcosystemDocker) {
				continue
			}
			v := p.Version
			if err := q.InsertReleasePin(ctx, store.InsertReleasePinParams{
				ID:        uuid.NewString(),
				ReleaseID: relID,
				Ecosystem: p.Ecosystem,
				Name:      p.Name,
				Version:   &v,
			}); err != nil {
				return fmt.Errorf("record the pin %s %s of %s %s: %w", p.Ecosystem, p.Name, repo, ver, err)
			}
		}
		return nil
	})
}

// The heal's retry schedule (qits-4325, the retired Java service's): a failed
// heal is asked again after FirstHealRetry, and every LaterHealRetry after that
// until it succeeds.
const (
	FirstHealRetry = 15 * time.Minute
	LaterHealRetry = 6 * time.Hour
)

// Healer implements inventory.ReleaseLedgerHealer by asynchronously reading
// unrecorded deployed release tags from githost into mt_release + mt_release_pin.
//
// A pair is remembered from the moment it is queued: while it is in flight a
// second request queues nothing; once recorded it is forgotten; once failed it
// answers FAILED with the moment it is asked again, and the first request from
// that moment queues it again. The schedule is this process's memory: a restart
// forgets it, which costs one tag read per missing pair.
type Healer struct {
	Scan Service
	// FirstRetry and LaterRetry are the waits after the first failure and
	// after each one that follows; zero means FirstHealRetry and LaterHealRetry.
	FirstRetry time.Duration
	LaterRetry time.Duration

	mu       sync.Mutex
	inFlight map[string]bool
	failed   map[string]healFailure
}

// healFailure is a pair's failed heals so far and when it is asked again.
type healFailure struct {
	count   int
	retryAt time.Time
}

// NewHealer constructs a release-ledger healer backed by s.
func NewHealer(s Service) *Healer {
	return &Healer{
		Scan:     s,
		inFlight: make(map[string]bool),
		failed:   make(map[string]healFailure),
	}
}

// retryAfter is the wait after a pair's n-th consecutive failure.
func (h *Healer) retryAfter(n int) time.Duration {
	if n <= 1 {
		if h.FirstRetry > 0 {
			return h.FirstRetry
		}
		return FirstHealRetry
	}
	if h.LaterRetry > 0 {
		return h.LaterRetry
	}
	return LaterHealRetry
}

// Request schedules one release-ledger heal for (project, repository, ver),
// unless one is in flight or the last one failed and is not due again yet.
func (h *Healer) Request(project, repository, ver string) inventory.LedgerHeal {
	if project == "" {
		return inventory.LedgerHeal{State: inventory.HealUnaddressable}
	}
	key := repository + " " + ver
	h.mu.Lock()
	if h.inFlight[key] {
		h.mu.Unlock()
		return inventory.LedgerHeal{State: inventory.HealInFlight}
	}
	if f, ok := h.failed[key]; ok && h.Scan.now().Before(f.retryAt) {
		h.mu.Unlock()
		return inventory.LedgerHeal{State: inventory.HealFailed, RetryAt: f.retryAt}
	}
	h.inFlight[key] = true
	h.mu.Unlock()

	if h.Scan.Submit != nil {
		h.Scan.Submit("heal release "+key, func(ctx context.Context) {
			err := h.Scan.RecordRelease(ctx, project, repository, ver)
			h.mu.Lock()
			defer h.mu.Unlock()
			delete(h.inFlight, key)
			if err == nil {
				delete(h.failed, key)
				return
			}
			f := h.failed[key]
			f.count++
			f.retryAt = h.Scan.now().Add(h.retryAfter(f.count))
			h.failed[key] = f
			if h.Scan.Log != nil {
				h.Scan.Log.Warn("release ledger heal failed", "repository", repository, "version", ver,
					"error", err, "failures", f.count, "asked_again_from", f.retryAt)
			}
		})
	}
	return inventory.LedgerHeal{State: inventory.HealInFlight}
}
