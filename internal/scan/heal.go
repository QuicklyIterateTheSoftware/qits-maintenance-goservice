package scan

import (
	"context"
	"path"
	"strings"
	"sync"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/manifest"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// RecordRelease reads a released tag from githost and records its mt_release +
// mt_release_pin rows so GET /maintenance/api/pins has a complete ledger.
func (s Service) RecordRelease(ctx context.Context, project, repo, tagVersion string) error {
	if s.GitHost == nil || project == "" || repo == "" || tagVersion == "" {
		return nil
	}
	rev := "refs/tags/" + tagVersion
	sha, err := s.GitHost.HeadSha(ctx, project, repo, rev)
	if err != nil {
		// Fall back to bare tag name if refs/tags/ fails.
		sha, err = s.GitHost.HeadSha(ctx, project, repo, tagVersion)
		if err != nil {
			return err
		}
	}
	tree, err := s.GitHost.ListTree(ctx, project, repo, sha)
	if err != nil {
		return err
	}

	var parsedPins []manifest.ParsedPin
	gitlinks := make(map[string]string)
	for _, te := range tree {
		if te.Type == "commit" && te.Sha != "" {
			gitlinks[te.Path] = te.Sha
		}
	}
	var rootProps map[string]manifest.PomProp
	if content, ok, err := s.GitHost.ReadBlob(ctx, project, repo, sha, "pom.xml"); err == nil && ok {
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
			if content, ok, err := s.GitHost.ReadBlob(ctx, project, repo, sha, te.Path); err == nil && ok {
				p, _ := manifest.ParsePom(te.Path, content, s.Ownership, rootProps)
				parsedPins = append(parsedPins, p...)
			}
		case base == "package.json":
			if content, ok, err := s.GitHost.ReadBlob(ctx, project, repo, sha, te.Path); err == nil && ok {
				lockPath := path.Join(path.Dir(te.Path), "package-lock.json")
				lockContent, _, _ := s.GitHost.ReadBlob(ctx, project, repo, sha, lockPath)
				parsedPins = append(parsedPins, manifest.ParsePackageJSON(te.Path, content, lockContent, s.Ownership)...)
			}
		case base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile."):
			if content, ok, err := s.GitHost.ReadBlob(ctx, project, repo, sha, te.Path); err == nil && ok {
				parsedPins = append(parsedPins, manifest.ParseDockerfile(te.Path, content, s.Ownership)...)
			}
		case base == "go.mod":
			if content, ok, err := s.GitHost.ReadBlob(ctx, project, repo, sha, te.Path); err == nil && ok {
				parsedPins = append(parsedPins, manifest.ParseGoMod(te.Path, content, s.Ownership)...)
			}
		case te.Path == ".gitmodules":
			if content, ok, err := s.GitHost.ReadBlob(ctx, project, repo, sha, te.Path); err == nil && ok {
				for _, gm := range manifest.ParseGitmodules(content) {
					if gsha, exists := gitlinks[gm.Path]; exists {
						parsedPins = append(parsedPins, manifest.ParsedPin{
							ManifestPath: ".gitmodules",
							Ecosystem:    version.EcosystemGitlink,
							Name:         gm.Name,
							Version:      gsha,
							Kind:         pending.KindInternal,
							Location:     "submodule:" + gm.Path,
						})
					}
				}
			}
		}
	}

	relID, err := s.Q.UpsertRelease(ctx, store.UpsertReleaseParams{
		ID:         uuid.NewString(),
		Repository: repo,
		Version:    tagVersion,
		Sha:        sha,
		OccurredAt: s.now(),
		OnMain:     false,
	})
	if err != nil {
		return err
	}
	if err := s.Q.DeleteReleasePins(ctx, relID); err != nil {
		return err
	}
	for _, p := range manifest.DedupePins(parsedPins) {
		if p.Kind != pending.KindInternal && !(p.Kind == pending.KindExternal && p.Ecosystem == version.EcosystemDocker) {
			continue
		}
		v := p.Version
		_ = s.Q.InsertReleasePin(ctx, store.InsertReleasePinParams{
			ID:        uuid.NewString(),
			ReleaseID: relID,
			Ecosystem: p.Ecosystem,
			Name:      p.Name,
			Version:   &v,
		})
	}
	return nil
}

// Healer implements inventory.ReleaseLedgerHeal by asynchronously reading
// unrecorded deployed release tags from githost into mt_release + mt_release_pin.
type Healer struct {
	Scan Service

	mu       sync.Mutex
	inFlight map[string]bool
	failed   map[string]bool
}

// NewHealer constructs a release-ledger healer backed by s.
func NewHealer(s Service) *Healer {
	return &Healer{
		Scan:     s,
		inFlight: make(map[string]bool),
		failed:   make(map[string]bool),
	}
}

// Request schedules one release-ledger heal for (project, repository, ver).
func (h *Healer) Request(project, repository, ver string) inventory.LedgerHealState {
	if project == "" {
		return inventory.HealUnaddressable
	}
	key := repository + " " + ver
	h.mu.Lock()
	if h.inFlight[key] {
		h.mu.Unlock()
		return inventory.HealInFlight
	}
	if h.failed[key] {
		h.mu.Unlock()
		return inventory.HealFailed
	}
	h.inFlight[key] = true
	h.mu.Unlock()

	if h.Scan.Submit != nil {
		h.Scan.Submit("heal release "+key, func(ctx context.Context) {
			err := h.Scan.RecordRelease(ctx, project, repository, ver)
			h.mu.Lock()
			delete(h.inFlight, key)
			if err != nil {
				h.failed[key] = true
				if h.Scan.Log != nil {
					h.Scan.Log.Warn("release ledger heal failed", "repository", repository, "version", ver, "error", err)
				}
			}
			h.mu.Unlock()
		})
		return inventory.HealInFlight
	}
	return inventory.HealInFlight
}
