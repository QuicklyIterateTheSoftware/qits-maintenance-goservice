package bus

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// The release ledger's consumers (qits-4316). The ledger has its own consumer
// so that a release whose tree cannot be read yet, which stays owed, never
// stops maintenance-branch-tracking's main-push scans behind it.
const (
	ConsumerReleaseLedger = "maintenance-release-ledger"
	// ConsumerReleaseLedgerBackfill replays every SCMRelease from the start
	// of the log once, to record the releases announced since the Go cutover
	// that no ledger row holds.
	//
	// TODO(qits-4326): remove this consumer, LedgerBackfill and the
	// mt_release_ledger_owed table once its watermark has reached the head of
	// the log and the table is empty.
	ConsumerReleaseLedgerBackfill = "maintenance-release-ledger-backfill"
)

// BackfillSince bounds the backfill to releases announced since the Go
// cutover (qits-4039, first Go release 2026.1217.174603). The retired Java
// service recorded every release before it, and reading the trees of
// releases older than that would only find the tags of retired repositories.
var BackfillSince = time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)

// scmRelease is qits-release-service's SCMRelease payload, the fields read here.
type scmRelease struct {
	ProjectID      string `json:"projectId"`
	Repository     string `json:"repository"`
	RepositoryName string `json:"repositoryName"`
	Version        string `json:"version"`
	CommitSha      string `json:"commitSha"`
}

// announcedRelease is an SCMRelease resolved to what the ledger records.
type announcedRelease struct {
	project, repository, version, sha string
	at                                time.Time
}

// releaseOf reads an SCMRelease. ok is false for a frame that names no
// (repository, version), which is settled. The project is the inventory's
// own for the repository, else the payload's, and may be empty. An error is
// the store's, worth asking again.
func releaseOf(ctx context.Context, q *store.Queries, f eventstream.Frame) (announcedRelease, bool, error) {
	var p scmRelease
	if err := json.Unmarshal([]byte(f.Payload), &p); err != nil {
		return announcedRelease{}, false, nil
	}
	repo := strings.TrimSpace(p.RepositoryName)
	if id := strings.TrimSpace(p.Repository); repo == "" && id != "" {
		// repository is the catalog's row id.
		names, err := q.ListRepositoryNamesByCatalogID(ctx, id)
		if err != nil {
			return announcedRelease{}, false, err
		}
		if len(names) == 1 {
			repo = names[0]
		}
	}
	ver := strings.TrimSpace(p.Version)
	if repo == "" || ver == "" {
		return announcedRelease{}, false, nil
	}
	project := strings.TrimSpace(p.ProjectID)
	row, err := q.GetRepository(ctx, repo)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return announcedRelease{}, false, err
	case row.Project != nil && strings.TrimSpace(*row.Project) != "":
		project = strings.TrimSpace(*row.Project)
	}
	at := f.OccurredAt
	if at.IsZero() {
		at = time.Now()
	}
	return announcedRelease{project: project, repository: repo, version: ver, sha: strings.TrimSpace(p.CommitSha), at: at.UTC()}, true, nil
}

// handleReleaseLedger records the release an SCMRelease announced: its row at
// the event's time and the pins its released tree declares, read at the
// commit the event carries (qits-4316, Java ScmEventListener.onReleaseLedger).
// A git host that could not be asked keeps the event owed; a commit or tag it
// does not hold is logged and settled.
func handleReleaseLedger(ctx context.Context, d Deps, f eventstream.Frame) error {
	rel, ok, err := releaseOf(ctx, d.Q, f)
	if err != nil || !ok {
		return err
	}
	if rel.project == "" {
		d.logger().Warn("a release names no project its tree can be read under; no release is recorded",
			"event", f.ID, "repository", rel.repository, "version", rel.version)
		return nil
	}
	err = d.Scan.RecordResolvedRelease(ctx, rel.project, rel.repository, rel.version, rel.sha, rel.at)
	if errors.Is(err, scan.ErrNotHeld) {
		d.logger().Warn("the git host does not hold the release; no release is recorded",
			"event", f.ID, "repository", rel.repository, "version", rel.version, "sha", rel.sha, "error", err)
		return nil
	}
	if err != nil {
		return err
	}
	_, err = d.Q.BumpAdoptionGeneration(ctx)
	return err
}

func (d Deps) logger() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.Default()
}

// LedgerBackfill records, once, the releases announced since the Go cutover
// that the ledger does not hold (qits-4316). Its consumer replays SCMRelease
// from the start of the log and does only database work in the sweep: a held
// release gets its time moved back to its event's (the heal stamps the moment
// it read the tag), and one not held is written to mt_release_ledger_owed.
// The scan work queue then reads the owed trees one at a time, so the
// catch-up never waits on the git host and the queue is never flooded.
//
// TODO(qits-4326): remove with ConsumerReleaseLedgerBackfill.
type LedgerBackfill struct {
	Q    *store.Queries
	Scan scan.Service
	// Since skips releases announced before it; zero reads every one.
	Since time.Time
	Log   *slog.Logger

	mu       sync.Mutex
	draining bool
	dirty    bool
	failed   map[string]bool
}

func (b *LedgerBackfill) logger() *slog.Logger {
	if b.Log != nil {
		return b.Log
	}
	return slog.Default()
}

func (b *LedgerBackfill) handle(ctx context.Context, f eventstream.Frame) error {
	rel, ok, err := releaseOf(ctx, b.Q, f)
	if err != nil || !ok {
		return err
	}
	if rel.at.Before(b.Since) {
		return nil
	}
	held, err := b.Q.HasReleaseVersion(ctx, store.HasReleaseVersionParams{Repository: rel.repository, Version: rel.version})
	if err != nil {
		return err
	}
	if held {
		_, err := b.Q.LowerReleaseOccurredAt(ctx, store.LowerReleaseOccurredAtParams{
			Repository: rel.repository, Version: rel.version, OccurredAt: rel.at,
		})
		return err
	}
	if rel.project == "" {
		b.logger().Warn("ledger backfill: a release names no project its tree can be read under; skipped",
			"event", f.ID, "repository", rel.repository, "version", rel.version)
		return nil
	}
	if err := b.Q.OweReleaseLedger(ctx, store.OweReleaseLedgerParams{
		Repository: rel.repository,
		Version:    rel.version,
		Project:    rel.project,
		Sha:        rel.sha,
		OccurredAt: rel.at,
		OwedAt:     time.Now().UTC(),
	}); err != nil {
		return err
	}
	b.Kick()
	return nil
}

// Kick makes sure the owed releases are being read: it queues one step on
// the scan work queue unless a drain is already under way. Call it at boot
// to resume what a previous process left owed.
func (b *LedgerBackfill) Kick() {
	if b.Scan.Submit == nil {
		return
	}
	b.mu.Lock()
	if b.draining {
		b.dirty = true
		b.mu.Unlock()
		return
	}
	b.draining = true
	b.mu.Unlock()
	b.Scan.Submit("release ledger backfill", b.step)
}

func (b *LedgerBackfill) step(ctx context.Context) {
	if b.RecordNext(ctx) {
		b.Scan.Submit("release ledger backfill", b.step)
		return
	}
	b.mu.Lock()
	if b.dirty {
		b.dirty = false
		b.mu.Unlock()
		b.Scan.Submit("release ledger backfill", b.step)
		return
	}
	b.draining = false
	b.mu.Unlock()
}

// RecordNext records the oldest owed release this process has not failed on,
// and reports whether it found one. A recorded release, or one the git host
// does not hold, is no longer owed; any other failure is counted on the row
// and left for the next boot, so one unreadable repository never stops the
// rest.
func (b *LedgerBackfill) RecordNext(ctx context.Context) bool {
	owed, err := b.Q.ListReleaseLedgerOwed(ctx)
	if err != nil {
		b.logger().Warn("ledger backfill: could not list the owed releases", "error", err)
		return false
	}
	for _, o := range owed {
		key := o.Repository + " " + o.Version
		b.mu.Lock()
		skip := b.failed[key]
		b.mu.Unlock()
		if skip {
			continue
		}
		err := b.Scan.RecordResolvedRelease(ctx, o.Project, o.Repository, o.Version, o.Sha, o.OccurredAt)
		settle := store.SettleReleaseLedgerOwedParams{Repository: o.Repository, Version: o.Version}
		switch {
		case err == nil:
			b.logger().Info("ledger backfill: recorded a release", "repository", o.Repository, "version", o.Version, "occurredAt", o.OccurredAt)
			if err := b.Q.SettleReleaseLedgerOwed(ctx, settle); err != nil {
				b.logger().Warn("ledger backfill: could not settle a recorded release", "repository", o.Repository, "version", o.Version, "error", err)
				b.fail(key)
			}
			_, _ = b.Q.BumpAdoptionGeneration(ctx)
		case errors.Is(err, scan.ErrNotHeld):
			b.logger().Warn("ledger backfill: the git host does not hold the release; skipped",
				"repository", o.Repository, "version", o.Version, "sha", o.Sha, "error", err)
			if err := b.Q.SettleReleaseLedgerOwed(ctx, settle); err != nil {
				b.fail(key)
			}
		default:
			b.logger().Warn("ledger backfill: the release could not be recorded; asked again at the next boot",
				"repository", o.Repository, "version", o.Version, "error", err)
			b.fail(key)
			msg := err.Error()
			_ = b.Q.FailReleaseLedgerOwed(ctx, store.FailReleaseLedgerOwedParams{
				Repository: o.Repository, Version: o.Version, LastError: &msg,
			})
		}
		return true
	}
	return false
}

func (b *LedgerBackfill) fail(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failed == nil {
		b.failed = make(map[string]bool)
	}
	b.failed[key] = true
}
