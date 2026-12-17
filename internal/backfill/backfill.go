// Package backfill performs a one-time, idempotent HTTP backfill from legacy
// Java qits-maintenance into qits_maintenance_goservice on first boot when
// mt_artifact is empty (qits-4039 cutover).
package backfill

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/adoption"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// JavaReader fetches authenticated GET JSON responses from the legacy Java origin.
type JavaReader interface {
	FetchJavaJSON(ctx context.Context, path string) (int, []byte, error)
}

// Deps are the services used during the one-time cutover backfill.
type Deps struct {
	Q        *store.Queries
	Java     JavaReader
	Deployed inventory.DeployedReader
	Sbom     sbom.Service
	Scan     scan.Service
	Adoption adoption.Service
	Log      *slog.Logger
}

// RunIfEmpty populates an empty or partial qits_maintenance_goservice database once
// from legacy Java qits-maintenance, githost, registries, and qits-artifacts SBOMs.
// Gates on both mt_repository (<10) and mt_artifact (<100) so eventstream rows
// written before cutover never suppress the one-time historical backfill.
func RunIfEmpty(ctx context.Context, d Deps) {
	if d.Q == nil || d.Java == nil {
		return
	}
	repos, err := d.Q.ListRepositories(ctx)
	if err != nil {
		if d.Log != nil {
			d.Log.Warn("backfill: could not list mt_repository", "error", err)
		}
		return
	}
	arts, err := d.Q.CountArtifacts(ctx)
	if err != nil {
		if d.Log != nil {
			d.Log.Warn("backfill: could not count mt_artifact", "error", err)
		}
		return
	}
	if len(repos) >= 10 && arts >= 100 {
		return
	}

	if d.Log != nil {
		d.Log.Info("backfill: starting one-time cutover backfill from legacy Java",
			"existingRepos", len(repos), "existingArtifacts", arts)
	}

	if err := d.Scan.RunNow(ctx, "ALL", ""); err != nil && d.Log != nil {
		d.Log.Warn("backfill: initial estate scan had errors", "error", err)
	}

	artCount, sbomIngested := backfillArtifacts(ctx, d)
	bumpCount := backfillBumps(ctx, d)
	backfillSbomCheck(ctx, d)
	healed := backfillDeployedReleases(ctx, d)

	if err := d.Scan.Graph.RefreshEdges(ctx); err != nil && d.Log != nil {
		d.Log.Warn("backfill: refresh edges failed", "error", err)
	}
	if err := d.Scan.Graph.RefreshSummary(ctx); err != nil && d.Log != nil {
		d.Log.Warn("backfill: refresh summary failed", "error", err)
	}
	_, _ = d.Q.BumpAdoptionGeneration(ctx)
	_ = d.Adoption.RefreshAll(ctx)
	if d.Log != nil {
		d.Log.Info("backfill: cutover backfill finished",
			"artifacts", artCount,
			"sbomsIngested", sbomIngested,
			"bumps", bumpCount,
			"deployedReleasesHealed", healed)
	}
}

func backfillArtifacts(ctx context.Context, d Deps) (int, int) {
	status, body, err := d.Java.FetchJavaJSON(ctx, "/maintenance/api/artifacts")
	if err != nil || status < 200 || status >= 300 {
		if d.Log != nil {
			d.Log.Warn("backfill: could not list Java artifacts", "status", status, "error", err)
		}
		return 0, 0
	}
	var arts []struct {
		Ecosystem string `json:"ecosystem"`
		Name      string `json:"name"`
	}
	if err := json.Unmarshal(body, &arts); err != nil {
		return 0, 0
	}

	total, queued := 0, 0
	for _, a := range arts {
		q := url.Values{}
		q.Set("ecosystem", a.Ecosystem)
		q.Set("name", a.Name)
		vst, vbody, verr := d.Java.FetchJavaJSON(ctx, "/maintenance/api/artifacts/versions?"+q.Encode())
		if verr != nil || vst < 200 || vst >= 300 {
			continue
		}
		var vers []struct {
			Version    string     `json:"version"`
			Repository *string    `json:"repository"`
			OccurredAt time.Time  `json:"occurredAt"`
			SbomStatus string     `json:"sbomStatus"`
			SbomError  *string    `json:"sbomError"`
			IngestedAt *time.Time `json:"ingestedAt"`
		}
		if err := json.Unmarshal(vbody, &vers); err != nil {
			continue
		}
		ingestedForArt := 0
		for _, v := range vers {
			if ctx.Err() != nil {
				return total, queued
			}
			artID, err := d.Q.UpsertArtifact(ctx, store.UpsertArtifactParams{
				ID:         uuid.NewString(),
				Ecosystem:  strings.ToLower(strings.TrimSpace(a.Ecosystem)),
				Name:       a.Name,
				Version:    v.Version,
				Repository: v.Repository,
				OccurredAt: v.OccurredAt.UTC(),
			})
			if err != nil {
				continue
			}
			total++
			switch strings.ToUpper(strings.TrimSpace(v.SbomStatus)) {
			case "MISSING":
				_ = d.Q.MarkArtifactMissing(ctx, artID)
			case "FAILED":
				msg := ""
				if v.SbomError != nil {
					msg = *v.SbomError
				}
				_ = d.Q.MarkArtifactFailed(ctx, store.MarkArtifactFailedParams{
					ID:        artID,
					SbomError: &msg,
				})
			case "INGESTED":
				// Ingest the newest version of each artifact right away in this
				// goroutine so dependent summaries & transitives are immediately warm;
				// older versions stay PENDING for the periodic SBOM sweep.
				if ingestedForArt < 1 {
					d.Sbom.Ingest(ctx, artID)
					ingestedForArt++
					queued++
				}
			}
		}
	}
	return total, queued
}

func backfillBumps(ctx context.Context, d Deps) int {
	status, body, err := d.Java.FetchJavaJSON(ctx, "/maintenance/api/repositories")
	if err != nil || status < 200 || status >= 300 {
		return 0
	}
	var repos []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &repos); err != nil {
		return 0
	}

	total := 0
	for _, r := range repos {
		q := url.Values{}
		q.Set("repository", r.Name)
		q.Set("limit", "50")
		bst, bbody, berr := d.Java.FetchJavaJSON(ctx, "/maintenance/api/bumps?"+q.Encode())
		if berr != nil || bst < 200 || bst >= 300 {
			continue
		}
		var bumps []struct {
			ID               string          `json:"id"`
			Repository       string          `json:"repository"`
			Group            string          `json:"group"`
			Mode             string          `json:"mode"`
			Branch           string          `json:"branch"`
			Environment      string          `json:"environment"`
			Trigger          string          `json:"trigger"`
			CIEventID        *string         `json:"ciEventId"`
			CIRunID          *string         `json:"ciRunId"`
			CIRunStatus      *string         `json:"ciRunStatus"`
			Status           string          `json:"status"`
			Changes          json.RawMessage `json:"changes"`
			StartedAt        time.Time       `json:"startedAt"`
			FinishedAt       *time.Time      `json:"finishedAt"`
			Message          *string         `json:"message"`
			ResultSha        *string         `json:"resultSha"`
			ReleaseRequestID *string         `json:"releaseRequestId"`
			ReleaseState     *string         `json:"releaseState"`
			ReleaseDetail    *string         `json:"releaseDetail"`
			ReleaseStateAt   *time.Time      `json:"releaseStateAt"`
			BaseRef          *string         `json:"baseRef"`
			ReplaceHead      *string         `json:"replaceHead"`
			Failure          *struct {
				StepIndex *int32  `json:"stepIndex"`
				Image     *string `json:"image"`
				ExitCode  *int32  `json:"exitCode"`
				Excerpt   *string `json:"excerpt"`
			} `json:"failure"`
		}
		if err := json.Unmarshal(bbody, &bumps); err != nil {
			continue
		}
		for _, b := range bumps {
			if _, err := uuid.Parse(b.ID); err != nil {
				continue
			}
			chStr := string(b.Changes)
			if chStr == "" || chStr == "null" {
				chStr = "[]"
			}
			var stepIdx, stepExit *int32
			var stepImg, excerpt *string
			if b.Failure != nil {
				stepIdx = b.Failure.StepIndex
				stepImg = b.Failure.Image
				stepExit = b.Failure.ExitCode
				excerpt = b.Failure.Excerpt
			}
			mode := b.Mode
			if mode == "" {
				mode = "GROUP"
			}
			if err := d.Q.InsertBumpIfAbsent(ctx, store.InsertBumpIfAbsentParams{
				ID:               b.ID,
				Repository:       b.Repository,
				GroupName:        b.Group,
				Mode:             mode,
				Branch:           b.Branch,
				Environment:      b.Environment,
				Trigger:          b.Trigger,
				CiEventID:        b.CIEventID,
				CiRunID:          b.CIRunID,
				CiRunStatus:      b.CIRunStatus,
				Status:           b.Status,
				Changes:          &chStr,
				StartedAt:        b.StartedAt.UTC(),
				FinishedAt:       b.FinishedAt,
				Message:          b.Message,
				ResultSha:        b.ResultSha,
				ReleaseRequestID: b.ReleaseRequestID,
				ReleaseState:     b.ReleaseState,
				ReleaseDetail:    b.ReleaseDetail,
				ReleaseStateAt:   b.ReleaseStateAt,
				BaseRef:          b.BaseRef,
				ReplaceHead:      b.ReplaceHead,
				FailedStepIndex:  stepIdx,
				FailedStepImage:  stepImg,
				FailedStepExit:   stepExit,
				FailureExcerpt:   excerpt,
			}); err == nil {
				total++
			}
		}
	}
	return total
}

func backfillSbomCheck(ctx context.Context, d Deps) {
	status, body, err := d.Java.FetchJavaJSON(ctx, "/maintenance/api/sbom-check")
	if err != nil || status < 200 || status >= 300 || len(body) == 0 {
		return
	}
	var hdr struct {
		RanAt time.Time `json:"ranAt"`
		Filed bool      `json:"filed"`
	}
	if err := json.Unmarshal(body, &hdr); err != nil || hdr.RanAt.IsZero() {
		return
	}
	_ = d.Q.InsertSbomCheckRun(ctx, store.InsertSbomCheckRunParams{
		ID:     uuid.NewString(),
		RanAt:  hdr.RanAt.UTC(),
		Filed:  hdr.Filed,
		Report: string(body),
	})
}

func backfillDeployedReleases(ctx context.Context, d Deps) int {
	if d.Deployed == nil {
		return 0
	}
	byApp, err := d.Deployed.ByApplication(ctx)
	if err != nil || len(byApp) == 0 {
		return 0
	}
	repos, err := d.Q.ListRepositories(ctx)
	if err != nil {
		return 0
	}
	projByRepo := make(map[string]string, len(repos))
	for _, r := range repos {
		if r.Project != nil && *r.Project != "" {
			projByRepo[r.Name] = *r.Project
		}
	}
	appProds, err := d.Q.ListApplicationProducers(ctx)
	if err != nil {
		return 0
	}
	repoByApp := make(map[string][]string)
	for _, ap := range appProds {
		app := inventory.ApplicationOf(ap.PackageName)
		if app != "" && ap.Repository != "" {
			repoByApp[app] = append(repoByApp[app], ap.Repository)
		}
	}
	seen := make(map[string]bool)
	healed := 0
	for app, vers := range byApp {
		for _, repo := range repoByApp[app] {
			proj := projByRepo[repo]
			if proj == "" {
				continue
			}
			for _, ver := range vers {
				k := repo + " " + ver
				if seen[k] {
					continue
				}
				seen[k] = true
				if err := d.Scan.RecordRelease(ctx, proj, repo, ver); err == nil {
					healed++
				}
			}
		}
	}
	return healed
}
