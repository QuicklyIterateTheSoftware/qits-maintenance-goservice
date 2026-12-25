package bus

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// ConsumerReleaseLedger records the releases SCMRelease announces
// (qits-4316). The ledger has its own consumer so that a release whose tree
// cannot be read yet, which stays owed, never stops
// maintenance-branch-tracking's main-push scans behind it.
const ConsumerReleaseLedger = "maintenance-release-ledger"

// scmRelease is qits-release-service's SCMRelease payload, the fields read here.
// projectId is the project's slug. repository is the repository's id: it is read
// only of an event without a repositoryName, which is of before qits-4876.
type scmRelease struct {
	ProjectID      string `json:"projectId"`
	Repository     string `json:"repository"`
	RepositoryName string `json:"repositoryName"`
	Version        string `json:"version"`
	CommitSha      string `json:"commitSha"`
}

// announcedRelease is an SCMRelease resolved to what the ledger records.
//
// otherProject is the project a release names when the inventory's row of that
// name is another project's repository.
type announcedRelease struct {
	otherProject                      string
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
	project, other := strings.TrimSpace(p.ProjectID), ""
	row, err := q.GetRepository(ctx, repo)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return announcedRelease{}, false, err
	case row.Project != nil && strings.TrimSpace(*row.Project) != "":
		differs, err := differentProjects(ctx, q, *row.Project, project)
		if err != nil {
			return announcedRelease{}, false, err
		}
		if differs {
			other = project
		}
		project = strings.TrimSpace(*row.Project)
	}
	at := f.OccurredAt
	if at.IsZero() {
		at = time.Now()
	}
	return announcedRelease{otherProject: other, project: project, repository: repo, version: ver, sha: strings.TrimSpace(p.CommitSha), at: at.UTC()}, true, nil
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
	if rel.otherProject != "" {
		logger(d).Warn("a release of another project's repository, whose name the inventory holds for its own project's; no release is recorded",
			"event", f.ID, "repository", rel.repository, "version", rel.version, "project", rel.otherProject)
		return nil
	}
	if rel.project == "" {
		logger(d).Warn("a release names no project its tree can be read under; no release is recorded",
			"event", f.ID, "repository", rel.repository, "version", rel.version)
		return nil
	}
	err = d.Scan.RecordResolvedRelease(ctx, rel.project, rel.repository, rel.version, rel.sha, rel.at)
	if errors.Is(err, scan.ErrNotHeld) {
		logger(d).Warn("the git host does not hold the release; no release is recorded",
			"event", f.ID, "repository", rel.repository, "version", rel.version, "sha", rel.sha, "error", err)
		return nil
	}
	if err != nil {
		return err
	}
	_, err = d.Q.BumpAdoptionGeneration(ctx)
	return err
}
