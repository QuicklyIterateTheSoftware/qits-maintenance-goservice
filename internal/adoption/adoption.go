// Package adoption answers "how far did this release get?" (getAdoptionByRelease)
// and "how far did each library's newest release get?" (listLatestAdoption) using
// PostgreSQL queries for downstream closure, SBOM/ledger/gitlink adoption matching,
// and persistent mt_latest_adoption caching (no in-process maps or full-table loads).
package adoption

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

const (
	StateAdopted = "ADOPTED"
	StatePending = "PENDING"
)

// PackageDTO is one released coordinate carried by a release.
type PackageDTO struct {
	Ecosystem string `json:"ecosystem"`
	Name      string `json:"name"`
}

// AdopterDTO is one downstream repository's adoption state.
type AdopterDTO struct {
	Repository       string     `json:"repository"`
	CatalogID        *string    `json:"catalogId"`
	RepositoryStatus *string    `json:"repositoryStatus"`
	Archetype        *string    `json:"archetype"`
	Depth            int        `json:"depth"`
	Via              []string   `json:"via"`
	State            string     `json:"state"`
	AdoptedVersion   *string    `json:"adoptedVersion"`
	AdoptedAt        *time.Time `json:"adoptedAt"`
}

// JourneyDTO is the wire shape of GET /maintenance/api/adoption/by-release.
type JourneyDTO struct {
	Repository string       `json:"repository"`
	CatalogID  *string      `json:"catalogId"`
	Version    string       `json:"version"`
	Packages   []PackageDTO `json:"packages"`
	Adopters   []AdopterDTO `json:"adopters"`
}

// LatestEntryDTO is one library's latest-release adoption summary.
type LatestEntryDTO struct {
	Repository string  `json:"repository"`
	CatalogID  *string `json:"catalogId"`
	Version    string  `json:"version"`
	Adopted    int     `json:"adopted"`
	Adopters   int     `json:"adopters"`
}

// LatestDTO is the wire shape of GET /maintenance/api/adoption/latest.
type LatestDTO struct {
	Repositories []LatestEntryDTO `json:"repositories"`
}

// Service implements adoption queries backed by PostgreSQL.
type Service struct {
	Q            *store.Queries
	Graph        graph.Service
	CacheEnabled bool
	Clock        func() time.Time
	Log          *slog.Logger
}

func (s Service) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}

type coord struct {
	ecosystem string
	name      string
}

type coordVersion struct {
	coord   coord
	version string
}

type requirement struct {
	coords  []coordVersion
	version string
}

type match struct {
	version    string
	occurredAt time.Time
}

// ByRelease computes how far (spelling, ver) traveled across its downstream closure.
func (s Service) ByRelease(ctx context.Context, spelling, ver string) (JourneyDTO, error) {
	closure, err := s.Graph.Downstream(ctx, spelling)
	if err != nil {
		return JourneyDTO{}, err
	}
	root := closure.Repository
	released, err := s.releaseCoordinateVersions(ctx, root, ver)
	if err != nil {
		return JourneyDTO{}, err
	}

	// Build a lightweight status lookup for the repositories in the closure (only those repos).
	repoStatuses, err := s.repositoryStatuses(ctx, closure.Downstream)
	if err != nil {
		return JourneyDTO{}, err
	}

	requirements := make(map[string]requirement, len(closure.Downstream)+1)
	requirements[root] = requirement{
		coords:  addressedBy(root, released, ver),
		version: ver,
	}

	adopters := make([]AdopterDTO, 0, len(closure.Downstream))
	for _, entry := range closure.Downstream {
		m, err := s.adopted(ctx, entry.Repository, entry.Via, requirements)
		if err != nil {
			return JourneyDTO{}, err
		}
		var statusPtr *string
		if st, ok := repoStatuses[entry.Repository]; ok && st != "" {
			sCopy := st
			statusPtr = &sCopy
		}
		if m == nil {
			adopters = append(adopters, AdopterDTO{
				Repository:       entry.Repository,
				CatalogID:        entry.CatalogID,
				RepositoryStatus: statusPtr,
				Archetype:        entry.Archetype,
				Depth:            int(entry.Depth),
				Via:              entry.Via,
				State:            StatePending,
				AdoptedVersion:   nil,
				AdoptedAt:        nil,
			})
			continue
		}
		// An in-between repository passes the library on only through what it published
		// at or after its adopting release m; the gitlink stays required at >= m.
		nextCoords, err := s.carriedCoordinateVersions(ctx, entry.Repository, m.version)
		if err != nil {
			return JourneyDTO{}, err
		}
		requirements[entry.Repository] = requirement{
			coords:  addressedBy(entry.Repository, nextCoords, m.version),
			version: m.version,
		}
		vCopy := m.version
		tCopy := m.occurredAt.UTC()
		adopters = append(adopters, AdopterDTO{
			Repository:       entry.Repository,
			CatalogID:        entry.CatalogID,
			RepositoryStatus: statusPtr,
			Archetype:        entry.Archetype,
			Depth:            int(entry.Depth),
			Via:              entry.Via,
			State:            StateAdopted,
			AdoptedVersion:   &vCopy,
			AdoptedAt:        &tCopy,
		})
	}

	packages := make([]PackageDTO, 0, len(released))
	for _, cv := range released {
		packages = append(packages, PackageDTO{
			Ecosystem: cv.coord.ecosystem,
			Name:      cv.coord.name,
		})
	}

	return JourneyDTO{
		Repository: root,
		CatalogID:  closure.CatalogID,
		Version:    ver,
		Packages:   packages,
		Adopters:   adopters,
	}, nil
}

// Latest returns latest-release adoption summaries for libraries (all projects when project == "").
// Uses PostgreSQL mt_latest_adoption keyed by project and guarded by mt_adoption_generation
// rather than an in-process map.
func (s Service) Latest(ctx context.Context, project string) (LatestDTO, error) {
	project = strings.TrimSpace(project)
	var gen int64
	if s.CacheEnabled {
		var err error
		gen, err = s.Q.GetAdoptionGeneration(ctx)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return LatestDTO{}, err
		}
		cached, err := s.Q.GetLatestAdoption(ctx, project)
		if err == nil && cached.InputsGeneration == gen {
			var dto LatestDTO
			if err := json.Unmarshal([]byte(cached.Answer), &dto); err == nil {
				if dto.Repositories == nil {
					dto.Repositories = []LatestEntryDTO{}
				}
				return dto, nil
			}
		}
	}

	dto, err := s.computeLatest(ctx, project)
	if err != nil {
		return LatestDTO{}, err
	}
	if s.CacheEnabled && s.projectKnown(ctx, project) {
		if raw, err := json.Marshal(dto); err == nil {
			_ = s.Q.UpsertLatestAdoption(ctx, store.UpsertLatestAdoptionParams{
				Project:          project,
				Answer:           string(raw),
				ComputedAt:       s.now(),
				InputsGeneration: gen,
			})
		}
	}
	return dto, nil
}

// projectKnown reports whether the inventory knows project ("" is the whole
// estate). A project nobody scanned is answered but never kept, so a read of
// an arbitrary ?project= cannot grow mt_latest_adoption.
func (s Service) projectKnown(ctx context.Context, project string) bool {
	if project == "" {
		return true
	}
	repos, err := s.Q.ListRepositories(ctx)
	if err != nil {
		return false
	}
	for _, r := range repos {
		if r.Project != nil && *r.Project == project {
			return true
		}
	}
	return false
}

// RefreshAll recomputes and persists mt_latest_adoption in PostgreSQL for "" (all)
// and every project present among libraries.
func (s Service) RefreshAll(ctx context.Context) error {
	gen, err := s.Q.GetAdoptionGeneration(ctx)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	libs, err := s.Q.ListLibraryNewestReleases(ctx, "")
	if err != nil {
		return err
	}
	projects := map[string]bool{"": true}
	for _, lib := range libs {
		if lib.Project != "" {
			projects[lib.Project] = true
		}
	}
	for proj := range projects {
		dto, err := s.computeLatest(ctx, proj)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(dto)
		if err != nil {
			return err
		}
		if err := s.Q.UpsertLatestAdoption(ctx, store.UpsertLatestAdoptionParams{
			Project:          proj,
			Answer:           string(raw),
			ComputedAt:       s.now(),
			InputsGeneration: gen,
		}); err != nil {
			return err
		}
	}
	return nil
}

// MarkStale increments mt_adoption_generation so mt_latest_adoption rows refresh on next read/tick.
func (s Service) MarkStale(ctx context.Context) error {
	_, err := s.Q.BumpAdoptionGeneration(ctx)
	return err
}

func (s Service) computeLatest(ctx context.Context, project string) (LatestDTO, error) {
	candidates, err := s.Q.ListLibraryNewestReleases(ctx, project)
	if err != nil {
		return LatestDTO{}, err
	}
	entries := make([]LatestEntryDTO, 0, len(candidates))
	for _, c := range candidates {
		journey, err := s.ByRelease(ctx, c.Repository, c.Version)
		if err != nil {
			return LatestDTO{}, err
		}
		if len(journey.Adopters) == 0 {
			continue
		}
		adoptedCount := 0
		for _, a := range journey.Adopters {
			if a.State == StateAdopted {
				adoptedCount++
			}
		}
		entries = append(entries, LatestEntryDTO{
			Repository: journey.Repository,
			CatalogID:  journey.CatalogID,
			Version:    journey.Version,
			Adopted:    adoptedCount,
			Adopters:   len(journey.Adopters),
		})
	}
	return LatestDTO{Repositories: entries}, nil
}

func (s Service) repositoryStatuses(ctx context.Context, entries []graph.DownstreamEntry) (map[string]string, error) {
	out := make(map[string]string, len(entries))
	if len(entries) == 0 {
		return out, nil
	}
	repos, err := s.Q.ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range repos {
		out[r.Name] = r.Status
	}
	return out, nil
}

// coordinateHistory is every registry coordinate (excluding gitlink) a repository
// published, each with its distinct versions in the ecosystem's own ascending order.
type coordinateHistory struct {
	coords []coordinateVersions
}

type coordinateVersions struct {
	coord    coord
	order    int      // index of the coordinate's first row, for a deterministic order
	distinct []string // ascending in the ecosystem's own order
	// firstSeen[i] is the earliest row index among distinct[0..i], as Java orders the
	// at-or-before answer.
	firstSeen []int
}

// history loads what repo published and reports whether ver is a version of repo at
// all (an artifact or a ledger release). An unknown ver answers nil.
func (s Service) history(ctx context.Context, repo, ver string) (*coordinateHistory, error) {
	if strings.TrimSpace(repo) == "" || strings.TrimSpace(ver) == "" {
		return nil, nil
	}
	spellings, err := s.Q.ListRepositorySpellings(ctx, repo)
	if err != nil {
		return nil, err
	}
	if len(spellings) == 0 {
		spellings = []string{repo}
	}
	artifacts, err := s.Q.ListArtifactsByRepositorySpellings(ctx, spellings)
	if err != nil {
		return nil, err
	}

	known := false
	type rowEntry struct {
		version string
		index   int
	}
	byCoord := make(map[coord][]rowEntry)
	var coordOrder []coord

	for i, a := range artifacts {
		if a.Version == ver {
			known = true
		}
		eco, ok := pending.KnownEcosystem(a.Ecosystem)
		if !ok || eco == version.EcosystemGitlink || strings.TrimSpace(a.Version) == "" {
			continue
		}
		c := coord{ecosystem: eco, name: a.Name}
		if _, exists := byCoord[c]; !exists {
			coordOrder = append(coordOrder, c)
		}
		byCoord[c] = append(byCoord[c], rowEntry{version: a.Version, index: i})
	}
	if !known {
		hasRel, err := s.Q.HasReleaseVersion(ctx, store.HasReleaseVersionParams{
			Repository: repo,
			Version:    ver,
		})
		if err != nil {
			return nil, err
		}
		if !hasRel {
			return nil, nil
		}
	}

	h := &coordinateHistory{}
	for _, c := range coordOrder {
		rows := byCoord[c]
		sort.SliceStable(rows, func(i, j int) bool {
			return version.Compare(c.ecosystem, rows[i].version, rows[j].version) < 0
		})
		var distinct []string
		var first []int
		for _, r := range rows {
			if n := len(distinct); n > 0 && version.Compare(c.ecosystem, distinct[n-1], r.version) == 0 {
				if r.index < first[n-1] {
					first[n-1] = r.index
				}
				continue
			}
			distinct = append(distinct, r.version)
			first = append(first, r.index)
		}
		firstSeen := make([]int, len(first))
		for i := range first {
			if i == 0 || first[i] < firstSeen[i-1] {
				firstSeen[i] = first[i]
			} else {
				firstSeen[i] = firstSeen[i-1]
			}
		}
		h.coords = append(h.coords, coordinateVersions{
			coord: c, order: firstSeen[len(firstSeen)-1], distinct: distinct, firstSeen: firstSeen,
		})
	}
	return h, nil
}

// releaseCoordinateVersions is the ROOT's requirement and mirrors Java
// ReleaseCoordinates.versionsOf: each registry coordinate (excluding gitlink) at the
// newest version published at or before ver, preserving firstSeen order. Publish-if-
// changed means a package unchanged since an earlier release is still what ver
// shipped of it, so the root counts it. Returns empty if ver is unknown.
func (s Service) releaseCoordinateVersions(ctx context.Context, repo, ver string) ([]coordVersion, error) {
	h, err := s.history(ctx, repo, ver)
	if err != nil || h == nil {
		return nil, err
	}
	type foundCoord struct {
		firstSeen int
		cv        coordVersion
	}
	var found []foundCoord
	for _, cv := range h.coords {
		c, distinct := cv.coord, cv.distinct
		// Binary search for newest version <= ver.
		low, high, at := 0, len(distinct)-1, -1
		for low <= high {
			mid := (low + high) / 2
			if version.Compare(c.ecosystem, distinct[mid], ver) <= 0 {
				at = mid
				low = mid + 1
			} else {
				high = mid - 1
			}
		}
		if at < 0 {
			continue
		}
		found = append(found, foundCoord{
			firstSeen: cv.firstSeen[at],
			cv:        coordVersion{coord: c, version: distinct[at]},
		})
	}
	sort.SliceStable(found, func(i, j int) bool {
		return found[i].firstSeen < found[j].firstSeen
	})
	out := make([]coordVersion, len(found))
	for i, f := range found {
		out[i] = f.cv
	}
	return out, nil
}

// carriedCoordinateVersions is the requirement an IN-BETWEEN repository passes on from
// its adopting release m (qits-4331). m is the earliest release of the repository that
// carries the library, so a package it last published before m was built by a release
// that did not carry it, and pinning that package proves nothing. Each registry
// coordinate (excluding gitlink) is therefore required at the oldest version published
// at or after m, and a coordinate with nothing published since m is left out. The root
// keeps the at-or-before rule (releaseCoordinateVersions). The retired Java
// AdoptionEvaluator applied the root's rule at every hop and so had the same flaw; this
// is a fix, not a parity regression. Returns empty if m is unknown.
func (s Service) carriedCoordinateVersions(ctx context.Context, repo, m string) ([]coordVersion, error) {
	h, err := s.history(ctx, repo, m)
	if err != nil || h == nil {
		return nil, err
	}
	type foundCoord struct {
		order int
		cv    coordVersion
	}
	var found []foundCoord
	for _, cv := range h.coords {
		c, distinct := cv.coord, cv.distinct
		at := sort.Search(len(distinct), func(i int) bool {
			return version.Compare(c.ecosystem, distinct[i], m) >= 0
		})
		if at == len(distinct) {
			continue
		}
		found = append(found, foundCoord{
			order: cv.order,
			cv:    coordVersion{coord: c, version: distinct[at]},
		})
	}
	sort.SliceStable(found, func(i, j int) bool {
		return found[i].order < found[j].order
	})
	out := make([]coordVersion, len(found))
	for i, f := range found {
		out[i] = f.cv
	}
	return out, nil
}

func addressedBy(repo string, published []coordVersion, ver string) []coordVersion {
	out := make([]coordVersion, 0, len(published)+1)
	out = append(out, published...)
	if strings.TrimSpace(repo) != "" {
		out = append(out, coordVersion{
			coord:   coord{ecosystem: version.EcosystemGitlink, name: repo},
			version: ver,
		})
	}
	return out
}

func (s Service) adopted(ctx context.Context, repo string, via []string, requirements map[string]requirement) (*match, error) {
	var earliest *match
	for _, parent := range via {
		req, ok := requirements[parent]
		if !ok || req.version == "" {
			continue
		}
		for _, cv := range req.coords {
			m, err := s.carrying(ctx, repo, cv.coord, cv.version)
			if err != nil {
				return nil, err
			}
			earliest = earlierMatch(earliest, m)
		}
	}
	return earliest, nil
}

func (s Service) carrying(ctx context.Context, repo string, c coord, requiredVersion string) (*match, error) {
	if c.ecosystem == version.EcosystemGitlink {
		row, err := s.Q.EarliestGitlinkAdoption(ctx, store.EarliestGitlinkAdoptionParams{
			Repository:       repo,
			ParentRepository: c.name,
			RequiredVersion:  requiredVersion,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return &match{version: row.Version, occurredAt: row.OccurredAt}, nil
	}

	var best *match
	sbomRow, err := s.Q.EarliestSbomAdoption(ctx, store.EarliestSbomAdoptionParams{
		Repository:      repo,
		Ecosystem:       c.ecosystem,
		Name:            c.name,
		RequiredVersion: requiredVersion,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if err == nil && !sbomRow.OccurredAt.IsZero() {
		best = earlierMatch(best, &match{version: sbomRow.Version, occurredAt: sbomRow.OccurredAt})
	}

	pinRow, err := s.Q.EarliestReleasePinAdoption(ctx, store.EarliestReleasePinAdoptionParams{
		Repository:      repo,
		Ecosystem:       c.ecosystem,
		Name:            c.name,
		RequiredVersion: requiredVersion,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if err == nil && !pinRow.OccurredAt.IsZero() {
		best = earlierMatch(best, &match{version: pinRow.Version, occurredAt: pinRow.OccurredAt})
	}
	return best, nil
}

func earlierMatch(left, right *match) *match {
	if right == nil {
		return left
	}
	if left == nil {
		return right
	}
	if right.occurredAt.Before(left.occurredAt) {
		return right
	}
	return left
}
