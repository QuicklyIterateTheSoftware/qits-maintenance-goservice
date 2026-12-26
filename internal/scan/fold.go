package scan

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/manifest"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// FoldPins implements inventory.FoldReader: what a release of the commit sha
// would pin, as a scan of main at that commit would store it, with the npm pins
// its gitlinked submodules hold (qits-5370). It reads the manifests of every
// ecosystem, as the release ledger does: maintenance.yml's ignore: stops bumps,
// but the release still needs those packages. It is an error when anything
// cannot be read, so that no caller takes a part for the whole.
func (s Service) FoldPins(ctx context.Context, project, repository, sha string) ([]inventory.FoldPin, error) {
	if s.GitHost == nil {
		return nil, ErrNoGitHost
	}
	parsed, err := s.pinsAt(ctx, project, repository, sha)
	if err != nil {
		return nil, err
	}
	var out []inventory.FoldPin
	var catalog []CatalogEntry
	for _, p := range manifest.DedupePins(parsed) {
		if keptArtifact(p) {
			out = append(out, inventory.FoldPin{
				Ecosystem: p.Ecosystem, Name: p.Name, Version: p.Version, Kind: p.Kind, ManifestPath: p.ManifestPath,
			})
		}
		if p.Ecosystem != version.EcosystemGitlink {
			continue
		}
		if catalog == nil {
			if s.Catalog == nil {
				return nil, errors.New("no catalog is configured to find its submodules in")
			}
			if catalog, err = s.Catalog.ListRepositories(ctx); err != nil {
				return nil, fmt.Errorf("the catalog could not be listed: %w", err)
			}
		}
		gitlinkPath, subSha := strings.TrimPrefix(p.Location, "submodule:"), strings.TrimSpace(p.Version)
		sub, ok, err := submoduleOf(catalog, project, p.Name)
		if err != nil {
			return nil, fmt.Errorf("the repository of its submodule %s is not clear: %w", gitlinkPath, err)
		}
		if !ok || subSha == "" || gitlinkPath == "" {
			// As for main: nothing of ours is built from it.
			continue
		}
		tree, err := s.gitlinkTree(ctx, repository, sub, subSha)
		if err != nil {
			return nil, fmt.Errorf("its submodule %s at %s could not be read: %w", gitlinkPath, subSha, err)
		}
		for _, tp := range tree {
			if s.Ownership.Classify(version.EcosystemNPM, tp.Name) != pending.KindInternal {
				continue
			}
			out = append(out, inventory.FoldPin{
				Ecosystem: version.EcosystemNPM, Name: tp.Name, Version: tp.Version, Kind: pending.KindInternal,
				ManifestPath: gitlinkPath + "/" + tp.ManifestPath, GitlinkPath: gitlinkPath, GitlinkSha: subSha,
			})
		}
	}
	return out, nil
}

// pinsAt is every pin of the repository's manifests at the commit sha.
func (s Service) pinsAt(ctx context.Context, project, repo, sha string) ([]manifest.ParsedPin, error) {
	tree, err := s.GitHost.ListTree(ctx, project, repo, sha)
	if err != nil {
		return nil, err
	}
	gitlinks := make(map[string]string)
	for _, te := range tree {
		if te.Type == "commit" && te.Sha != "" {
			gitlinks[te.Path] = te.Sha
		}
	}
	return s.readManifests(ctx, project, repo, sha, tree, gitlinks, nil)
}

// keptArtifact says that the GC keeps what p names: an internal artifact, or an
// external Docker image, which the mirror holds.
func keptArtifact(p manifest.ParsedPin) bool {
	return (p.Kind == pending.KindInternal && p.Ecosystem != version.EcosystemGitlink) ||
		(p.Kind == pending.KindExternal && p.Ecosystem == version.EcosystemDocker)
}
