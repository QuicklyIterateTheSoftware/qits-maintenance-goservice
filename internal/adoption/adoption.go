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
	"slices"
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
	// Computing lets one caller of Latest at a time compute a stale answer, and the
	// others find it in the cache. Make it with a capacity of one; nil does not wait.
	Computing chan struct{}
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
	out, err := s.journeys(ctx, []release{{repository: spelling, version: ver}})
	if err != nil {
		return JourneyDTO{}, err
	}
	return out[0], nil
}

// release is a version of a repository, in any of its spellings.
type release struct {
	repository string
	version    string
}

// journey is one release on its way downstream.
type journey struct {
	dto          JourneyDTO
	entries      []graph.DownstreamEntry
	requirements map[string]requirement
}

// journeys computes how far each release traveled. The journeys advance together, one
// depth at a time: what an adopter must carry depends only on the depth above it (its
// via), so a whole depth of all journeys is asked for at once (qits-4801).
func (s Service) journeys(ctx context.Context, releases []release) ([]JourneyDTO, error) {
	histories := histories{q: s.Q, byRepository: map[string]*repositoryHistory{}}
	all := make([]*journey, 0, len(releases))
	var statuses map[string]string
	deepest := 0
	for _, rel := range releases {
		closure, err := s.Graph.Downstream(ctx, rel.repository)
		if err != nil {
			return nil, err
		}
		root := closure.Repository
		released, err := histories.releaseCoordinateVersions(ctx, root, rel.version)
		if err != nil {
			return nil, err
		}
		if len(closure.Downstream) > 0 {
			if statuses == nil {
				if statuses, err = s.repositoryStatuses(ctx); err != nil {
					return nil, err
				}
			}
			// The closure is ordered by depth.
			deepest = max(deepest, int(closure.Downstream[len(closure.Downstream)-1].Depth))
		}
		packages := make([]PackageDTO, 0, len(released))
		for _, cv := range released {
			packages = append(packages, PackageDTO{Ecosystem: cv.coord.ecosystem, Name: cv.coord.name})
		}
		all = append(all, &journey{
			dto: JourneyDTO{
				Repository: root,
				CatalogID:  closure.CatalogID,
				Version:    rel.version,
				Packages:   packages,
				Adopters:   make([]AdopterDTO, 0, len(closure.Downstream)),
			},
			entries: closure.Downstream,
			requirements: map[string]requirement{root: {
				coords:  addressedBy(root, released, rel.version),
				version: rel.version,
			}},
		})
	}

	for depth := 1; depth <= deepest; depth++ {
		var asks []ask
		for _, j := range all {
			for _, entry := range j.at(depth) {
				asks = append(asks, j.asks(entry)...)
			}
		}
		found, err := s.evidence(ctx, asks)
		if err != nil {
			return nil, err
		}
		for _, j := range all {
			for _, entry := range j.at(depth) {
				if err := j.advance(ctx, entry, statuses[entry.Repository], found, &histories); err != nil {
					return nil, err
				}
			}
		}
	}

	out := make([]JourneyDTO, 0, len(all))
	for _, j := range all {
		out = append(out, j.dto)
	}
	return out, nil
}

// at returns the entries of one depth.
func (j *journey) at(depth int) []graph.DownstreamEntry {
	from := sort.Search(len(j.entries), func(i int) bool { return int(j.entries[i].Depth) >= depth })
	to := sort.Search(len(j.entries), func(i int) bool { return int(j.entries[i].Depth) > depth })
	return j.entries[from:to]
}

// asks returns what entry may carry to have adopted the release: every coordinate its
// upstreams require. Any one of them is enough.
func (j *journey) asks(entry graph.DownstreamEntry) []ask {
	var out []ask
	for _, parent := range entry.Via {
		req, ok := j.requirements[parent]
		if !ok || req.version == "" {
			continue
		}
		for _, cv := range req.coords {
			out = append(out, ask{repository: entry.Repository, required: cv})
		}
	}
	return out
}

// advance adds entry as an adopter, and what it passes on when it adopted.
func (j *journey) advance(ctx context.Context, entry graph.DownstreamEntry, status string, found map[ask]*match, h *histories) error {
	adopter := AdopterDTO{
		Repository: entry.Repository,
		CatalogID:  entry.CatalogID,
		Archetype:  entry.Archetype,
		Depth:      int(entry.Depth),
		Via:        entry.Via,
		State:      StatePending,
	}
	if status != "" {
		adopter.RepositoryStatus = &status
	}
	var m *match
	for _, a := range j.asks(entry) {
		m = earlierMatch(m, found[a])
	}
	if m != nil {
		// An in-between repository passes the library on only through what it published
		// at or after its adopting release m; the gitlink stays required at >= m.
		nextCoords, err := h.carriedCoordinateVersions(ctx, entry.Repository, m.version)
		if err != nil {
			return err
		}
		j.requirements[entry.Repository] = requirement{
			coords:  addressedBy(entry.Repository, nextCoords, m.version),
			version: m.version,
		}
		at := m.occurredAt.UTC()
		adopter.State, adopter.AdoptedVersion, adopter.AdoptedAt = StateAdopted, &m.version, &at
	}
	j.dto.Adopters = append(j.dto.Adopters, adopter)
	return nil
}

// Latest returns latest-release adoption summaries for libraries (all projects when project == "").
// Uses PostgreSQL mt_latest_adoption keyed by project and guarded by mt_adoption_generation
// rather than an in-process map.
func (s Service) Latest(ctx context.Context, project string) (LatestDTO, error) {
	project = strings.TrimSpace(project)
	var gen int64
	if s.CacheEnabled {
		var dto LatestDTO
		var fresh bool
		var err error
		if dto, gen, fresh, err = s.cachedLatest(ctx, project); err != nil || fresh {
			return dto, err
		}
		if s.Computing != nil {
			select {
			case s.Computing <- struct{}{}:
				defer func() { <-s.Computing }()
			case <-ctx.Done():
				return LatestDTO{}, ctx.Err()
			}
			// Whoever computed while this caller waited has stored the answer.
			if dto, gen, fresh, err = s.cachedLatest(ctx, project); err != nil || fresh {
				return dto, err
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

// cachedLatest reads the stored answer and reports whether it is of the current
// generation of the inputs, which it returns too.
func (s Service) cachedLatest(ctx context.Context, project string) (dto LatestDTO, gen int64, fresh bool, err error) {
	gen, err = s.Q.GetAdoptionGeneration(ctx)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return LatestDTO{}, 0, false, err
	}
	cached, err := s.Q.GetLatestAdoption(ctx, project)
	if err != nil || cached.InputsGeneration != gen || json.Unmarshal([]byte(cached.Answer), &dto) != nil {
		return LatestDTO{}, gen, false, nil
	}
	if dto.Repositories == nil {
		dto.Repositories = []LatestEntryDTO{}
	}
	return dto, gen, true, nil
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
	releases := make([]release, 0, len(candidates))
	for _, c := range candidates {
		releases = append(releases, release{repository: c.Repository, version: c.Version})
	}
	journeys, err := s.journeys(ctx, releases)
	if err != nil {
		return LatestDTO{}, err
	}
	entries := make([]LatestEntryDTO, 0, len(journeys))
	for _, journey := range journeys {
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

func (s Service) repositoryStatuses(ctx context.Context) (map[string]string, error) {
	repos, err := s.Q.ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(repos))
	for _, r := range repos {
		out[r.Name] = r.Status
	}
	return out, nil
}

// repositoryHistory is every version a repository published, and every registry
// coordinate (excluding gitlink) with its distinct versions in the ecosystem's own
// ascending order.
type repositoryHistory struct {
	versions map[string]bool
	coords   []coordinateVersions
}

type coordinateVersions struct {
	coord    coord
	order    int      // index of the coordinate's first row, for a deterministic order
	distinct []string // ascending in the ecosystem's own order
	// firstSeen[i] is the earliest row index among distinct[0..i], as Java orders the
	// at-or-before answer.
	firstSeen []int
}

// histories reads each repository's history once: the journeys of one computation meet
// the same repositories again and again.
type histories struct {
	q            *store.Queries
	byRepository map[string]*repositoryHistory
}

// of answers what repo published when ver is a version of repo at all (an artifact or
// a ledger release). An unknown ver answers nil.
func (hs *histories) of(ctx context.Context, repo, ver string) (*repositoryHistory, error) {
	if strings.TrimSpace(repo) == "" || strings.TrimSpace(ver) == "" {
		return nil, nil
	}
	h := hs.byRepository[repo]
	if h == nil {
		var err error
		if h, err = hs.load(ctx, repo); err != nil {
			return nil, err
		}
		hs.byRepository[repo] = h
	}
	if !h.versions[ver] {
		hasRel, err := hs.q.HasReleaseVersion(ctx, store.HasReleaseVersionParams{
			Repository: repo,
			Version:    ver,
		})
		if err != nil || !hasRel {
			return nil, err
		}
	}
	return h, nil
}

func (hs *histories) load(ctx context.Context, repo string) (*repositoryHistory, error) {
	spellings, err := hs.q.ListRepositorySpellings(ctx, repo)
	if err != nil {
		return nil, err
	}
	if len(spellings) == 0 {
		spellings = []string{repo}
	}
	artifacts, err := hs.q.ListArtifactsByRepositorySpellings(ctx, spellings)
	if err != nil {
		return nil, err
	}

	h := &repositoryHistory{versions: make(map[string]bool, len(artifacts))}
	type rowEntry struct {
		version string
		index   int
	}
	byCoord := make(map[coord][]rowEntry)
	var coordOrder []coord

	for i, a := range artifacts {
		h.versions[a.Version] = true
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
	for _, c := range coordOrder {
		// The rows come newest first. Turned round they are nearly in version order
		// already, which spares the sort most of its comparisons.
		rows := byCoord[c]
		slices.Reverse(rows)
		sort.SliceStable(rows, func(i, j int) bool {
			return version.Compare(c.ecosystem, rows[i].version, rows[j].version) < 0
		})
		var distinct []string
		var first []int
		for _, r := range rows {
			if n := len(distinct); n > 0 && version.Compare(c.ecosystem, distinct[n-1], r.version) == 0 {
				// Of two spellings of one version the earlier row's stands.
				if r.index < first[n-1] {
					distinct[n-1], first[n-1] = r.version, r.index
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
func (hs *histories) releaseCoordinateVersions(ctx context.Context, repo, ver string) ([]coordVersion, error) {
	h, err := hs.of(ctx, repo, ver)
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
func (hs *histories) carriedCoordinateVersions(ctx context.Context, repo, m string) ([]coordVersion, error) {
	h, err := hs.of(ctx, repo, m)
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

// ask is one question to the evidence: does repository carry the coordinate at the
// required version or a newer one?
type ask struct {
	repository string
	required   coordVersion
}

// evidence answers each ask with the earliest release that carries it; an ask nobody
// meets is left out. Every ask goes to the database once, all of a kind in one query.
func (s Service) evidence(ctx context.Context, asks []ask) (map[ask]*match, error) {
	found := make(map[ask]*match)
	var registry, gitlink askList
	seen := make(map[ask]bool, len(asks))
	for _, a := range asks {
		if seen[a] {
			continue
		}
		seen[a] = true
		if a.required.coord.ecosystem == version.EcosystemGitlink {
			gitlink.add(a)
		} else {
			registry.add(a)
		}
	}

	if len(registry.asks) > 0 {
		sboms, err := s.Q.EarliestSbomAdoptions(ctx, store.EarliestSbomAdoptionsParams{
			Repositories:     registry.repositories,
			Ecosystems:       registry.ecosystems,
			Names:            registry.names,
			RequiredVersions: registry.versions,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range sboms {
			a := registry.asks[row.Ask-1]
			found[a] = earlierMatch(found[a], &match{version: row.Version, occurredAt: row.OccurredAt})
		}
		pins, err := s.Q.EarliestReleasePinAdoptions(ctx, store.EarliestReleasePinAdoptionsParams{
			Repositories:     registry.repositories,
			Ecosystems:       registry.ecosystems,
			Names:            registry.names,
			RequiredVersions: registry.versions,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range pins {
			a := registry.asks[row.Ask-1]
			found[a] = earlierMatch(found[a], &match{version: row.Version, occurredAt: row.OccurredAt})
		}
	}
	if len(gitlink.asks) > 0 {
		links, err := s.Q.EarliestGitlinkAdoptions(ctx, store.EarliestGitlinkAdoptionsParams{
			Repositories:       gitlink.repositories,
			ParentRepositories: gitlink.names,
			RequiredVersions:   gitlink.versions,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range links {
			found[gitlink.asks[row.Ask-1]] = &match{version: row.Version, occurredAt: row.OccurredAt}
		}
	}
	return found, nil
}

// askList is asks as the parallel arrays the queries take.
type askList struct {
	asks                                      []ask
	repositories, ecosystems, names, versions []string
}

func (l *askList) add(a ask) {
	l.asks = append(l.asks, a)
	l.repositories = append(l.repositories, a.repository)
	l.ecosystems = append(l.ecosystems, a.required.coord.ecosystem)
	l.names = append(l.names, a.required.coord.name)
	l.versions = append(l.versions, a.required.version)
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
