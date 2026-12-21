// Package inventory implements the read side of repositories, pins, dependencies,
// GC keep-sets (/pins, /pins/images), and bump history, backed by targeted
// PostgreSQL queries (never loading mt_pin wholesale).
package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

const (
	legacyBranchPrefix        = "maintenance/"
	legacyBumpConfigPath      = "ci/src/main/resources/platform-pipelines/maintenance-bump.yml"
	legacyAutomationConfigDir = "ci/src/main/resources/platform-pipelines/automations/"
	daemonWireName            = "daemon"
)

var reCommitTag = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// Sentinel errors with HTTP status codes matching MaintenanceExceptionMapper.
var (
	ErrNotFound              = errors.New("not found")
	ErrEmptyInventory        = errors.New("inventory is empty: no repository has been scanned yet")
	ErrEmptyImageKeepSet     = errors.New("image keep-set is empty: no external docker pins found")
	ErrDeploymentsUnanswered = errors.New("qits-deployments did not answer")
	ErrUnrecordedDeployment  = errors.New("deployed release not recorded in ledger")
)

// DomainError carries a domain error kind and exact human-readable message.
type DomainError struct {
	Kind    error
	Message string
}

func (e *DomainError) Error() string { return e.Message }
func (e *DomainError) Unwrap() error { return e.Kind }

// DeployedReader reads deployed and rollback versions per application from qits-deployments.
type DeployedReader interface {
	ByApplication(ctx context.Context) (map[string][]string, error)
}

// DeployedPactPin is one pact jar coordinate returned by DeployedPactsSource.
type DeployedPactPin struct {
	ConsumerRepository string
	GroupID            string
	ArtifactID         string
	PactVersion        string
	DeployedVersions   []string
	Provider           string
}

// DeployedPactsSource provides deployed pact pins for GET /maintenance/api/pins.
type DeployedPactsSource interface {
	DeployedPactPins(ctx context.Context, byApplication map[string][]string) ([]DeployedPactPin, error)
}

// LedgerHealState is the state of a background release-ledger heal request.
type LedgerHealState string

const (
	HealInFlight      LedgerHealState = "IN_FLIGHT"
	HealNotHeld       LedgerHealState = "NOT_HELD"
	HealFailed        LedgerHealState = "FAILED"
	HealUnaddressable LedgerHealState = "UNADDRESSABLE"
)

// LedgerHeal is what a heal request answers: the state of the pair's heal
// and, for a FAILED one, when it is asked again (qits-4325).
type LedgerHeal struct {
	State LedgerHealState
	// RetryAt is the moment from which the next read asks again. Set only
	// for HealFailed; zero otherwise.
	RetryAt time.Time
}

// ReleaseLedgerHealer queues background tag recording for deployed releases missing from mt_release.
type ReleaseLedgerHealer interface {
	Request(project, repository, version string) LedgerHeal
}

// --- DTOs matching Java wire shapes verbatim ---------------------------------

type GroupDTO struct {
	Name    string  `json:"name"`
	Source  string  `json:"source"`
	Kind    *string `json:"kind"`
	Branch  string  `json:"branch"`
	State   string  `json:"state"`
	HeadSha *string `json:"headSha"`
	Pending int     `json:"pending"`
}

type RepositoryDTO struct {
	Name       string     `json:"name"`
	Project    *string    `json:"project"`
	Archetype  *string    `json:"archetype"`
	LastScanAt *time.Time `json:"lastScanAt"`
	HeadSha    *string    `json:"headSha"`
	Status     string     `json:"status"`
	Message    *string    `json:"message"`
	Pending    int        `json:"pending"`
	Groups     []GroupDTO `json:"groups"`
}

type PinDTO struct {
	ManifestPath string  `json:"manifestPath"`
	Ecosystem    string  `json:"ecosystem"`
	Name         string  `json:"name"`
	Version      string  `json:"version"`
	Range        *string `json:"range"`
	Kind         string  `json:"kind"`
	Latest       *string `json:"latest"`
	LatestError  *string `json:"latestError"`
	Pending      bool    `json:"pending"`
	// Held: the pin is behind and maintenance.yml holds its name, so no bump
	// moves it (qits-4318).
	Held     bool    `json:"held"`
	Group    *string `json:"group"`
	Location *string `json:"location"`
	Scope    string  `json:"scope"`
}

type RepositoryDetailDTO struct {
	Name        string             `json:"name"`
	Project     *string            `json:"project"`
	Archetype   *string            `json:"archetype"`
	LastScanAt  *time.Time         `json:"lastScanAt"`
	HeadSha     *string            `json:"headSha"`
	Status      string             `json:"status"`
	Message     *string            `json:"message"`
	Pending     int                `json:"pending"`
	Groups      []GroupDTO         `json:"groups"`
	Pins        []PinDTO           `json:"pins"`
	Transitives []graph.Transitive `json:"transitives"`
}

type DependencyPinDTO struct {
	Repository   string `json:"repository"`
	Version      string `json:"version"`
	ManifestPath string `json:"manifestPath"`
	Pending      bool   `json:"pending"`
}

type DependencyDTO struct {
	Ecosystem string             `json:"ecosystem"`
	Name      string             `json:"name"`
	Latest    *string            `json:"latest"`
	CheckedAt *time.Time         `json:"checkedAt"`
	Error     *string            `json:"error"`
	Pins      []DependencyPinDTO `json:"pins"`
}

type RepositoryStateDTO struct {
	Name       string     `json:"name"`
	Status     string     `json:"status"`
	LastScanAt *time.Time `json:"lastScanAt"`
	HeadSha    *string    `json:"headSha"`
}

type ArtifactPinDTO struct {
	Ecosystem    string  `json:"ecosystem"`
	Name         string  `json:"name"`
	Version      string  `json:"version"`
	Repository   string  `json:"repository"`
	ManifestPath string  `json:"manifestPath"`
	Via          *string `json:"via"`
}

type PinSourceDTO struct {
	GeneratedAt  time.Time            `json:"generatedAt"`
	Repositories []RepositoryStateDTO `json:"repositories"`
	Pins         []ArtifactPinDTO     `json:"pins"`
}

type ImagePinDTO struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type FailureDTO struct {
	StepIndex *int    `json:"stepIndex"`
	Image     *string `json:"image"`
	ExitCode  *int    `json:"exitCode"`
	Excerpt   *string `json:"excerpt"`
}

type BumpDTO struct {
	ID               string           `json:"id"`
	Repository       string           `json:"repository"`
	Group            string           `json:"group"`
	Mode             string           `json:"mode"`
	Branch           string           `json:"branch"`
	Environment      string           `json:"environment"`
	Trigger          string           `json:"trigger"`
	Status           string           `json:"status"`
	CIEventID        *string          `json:"ciEventId"`
	CIRunID          *string          `json:"ciRunId"`
	CIRunIDs         []string         `json:"ciRunIds"`
	ConfigPath       string           `json:"configPath"`
	CIRunStatus      *string          `json:"ciRunStatus"`
	StartedAt        time.Time        `json:"startedAt"`
	FinishedAt       *time.Time       `json:"finishedAt"`
	Message          *string          `json:"message"`
	ResultSha        *string          `json:"resultSha"`
	ReleaseRequestID *string          `json:"releaseRequestId"`
	ReleaseState     *string          `json:"releaseState"`
	ReleaseDetail    *string          `json:"releaseDetail"`
	ReleaseStateAt   *time.Time       `json:"releaseStateAt"`
	BaseRef          *string          `json:"baseRef"`
	ReplaceHead      *string          `json:"replaceHead"`
	Changes          []pending.Change `json:"changes"`
	Failure          *FailureDTO      `json:"failure"`
}

type PendingBumpsDTO struct {
	Bumps []BumpDTO `json:"bumps"`
}

type branchInfo struct {
	branch  string
	state   string
	headSha *string
}

// Service implements inventory and bump reads.
type Service struct {
	Q             *store.Queries
	Graph         graph.Service
	Deployed      DeployedReader
	DeployedPacts DeployedPactsSource
	Heal          ReleaseLedgerHealer
	// Published reads the registries' published versions, so the pending
	// counts resolve shared Maven properties and pact adoptions as bump does
	// (qits-4318). Nil makes no lookups.
	Published PublishedSource
	Clock     func() time.Time
	Log       *slog.Logger
}

// PublishedSource binds the registries' published-version listing to a
// context (peers.Client.Published).
type PublishedSource interface {
	Published(ctx context.Context) pending.PublishedVersions
}

func (s Service) published(ctx context.Context) pending.PublishedVersions {
	if s.Published == nil {
		return nil
	}
	return s.Published.Published(ctx)
}

func (s Service) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}

// Repositories returns every repository with its groups and pending counts.
// Fetches only behind pins from PostgreSQL rather than all of mt_pin.
func (s Service) Repositories(ctx context.Context) ([]RepositoryDTO, error) {
	repos, err := s.Q.ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	if len(repos) == 0 {
		return []RepositoryDTO{}, nil
	}
	allGroups, err := s.Q.ListAllGroups(ctx)
	if err != nil {
		return nil, err
	}
	allBranches, err := s.Q.ListAllBranches(ctx)
	if err != nil {
		return nil, err
	}
	behindRows, err := s.Q.ListActionableBehindPins(ctx)
	if err != nil {
		return nil, err
	}
	propertyRows, err := s.Q.ListActionablePropertyPins(ctx)
	if err != nil {
		return nil, err
	}
	pactEdges, err := s.Q.ListAllPactEdges(ctx)
	if err != nil {
		return nil, err
	}

	groupsByRepo := make(map[string][]store.MtGroup)
	for _, g := range allGroups {
		groupsByRepo[g.Repository] = append(groupsByRepo[g.Repository], g)
	}
	branchesByRepo := make(map[string]map[string]branchInfo)
	for _, b := range allBranches {
		if branchesByRepo[b.Repository] == nil {
			branchesByRepo[b.Repository] = make(map[string]branchInfo)
		}
		branchesByRepo[b.Repository][b.GroupName] = branchInfo{
			branch:  b.Branch,
			state:   b.State,
			headSha: b.HeadSha,
		}
	}
	behindByRepo := make(map[string][]pending.Pin)
	latestIndex := make(map[string]pending.Latest)
	for _, r := range behindRows {
		p := pending.Pin{
			Repository:   r.Repository,
			ManifestPath: r.ManifestPath,
			Ecosystem:    r.Ecosystem,
			Name:         r.Name,
			Version:      r.Version,
			Kind:         r.Kind,
			Location:     r.Location,
		}
		behindByRepo[r.Repository] = append(behindByRepo[r.Repository], p)
		latestIndex[pending.Key(r.Ecosystem, r.Name)] = pending.Latest{
			Ecosystem: r.Ecosystem,
			Name:      r.Name,
			Latest:    deref(r.Latest),
			SourceURL: deref(r.SourceUrl),
		}
	}
	// The up-to-date readers of a shared property, as bump reads them: the
	// property moves only to a version every reader has published.
	readersByRepo := make(map[string][]pending.Pin)
	for _, r := range propertyRows {
		readersByRepo[r.Repository] = append(readersByRepo[r.Repository], pending.Pin{
			Repository:   r.Repository,
			ManifestPath: r.ManifestPath,
			Ecosystem:    r.Ecosystem,
			Name:         r.Name,
			Version:      r.Version,
			Kind:         r.Kind,
			Location:     r.Location,
		})
	}
	for repo, readers := range readersByRepo {
		if len(behindByRepo[repo]) > 0 {
			behindByRepo[repo] = pending.WithPropertyReaders(behindByRepo[repo], readers)
		}
	}

	if len(pactEdges) > 0 {
		consumersByProvider := make(map[string][]string)
		for _, e := range pactEdges {
			consumersByProvider[e.ProviderRepository] = append(consumersByProvider[e.ProviderRepository], e.ConsumerRepository)
		}
		siblingRows, err := s.Q.ListExistingPactSiblingRepos(ctx)
		if err != nil {
			return nil, err
		}
		siblingsByRepo := make(map[string][]pending.Pin)
		for _, sr := range siblingRows {
			siblingsByRepo[sr.Repository] = append(siblingsByRepo[sr.Repository], pending.Pin{
				Repository:   sr.Repository,
				ManifestPath: sr.ManifestPath,
				Ecosystem:    version.EcosystemMaven,
				Name:         sr.Name,
				Kind:         pending.KindInternal,
			})
		}
		var adoptionKeys []string
		adoptionsByRepo := make(map[string][]pending.Pin)
		for prov, consumers := range consumersByProvider {
			adopts := pending.PactAdoptions(prov, siblingsByRepo[prov], consumers)
			if len(adopts) > 0 {
				adoptionsByRepo[prov] = adopts
				for _, a := range adopts {
					adoptionKeys = append(adoptionKeys, pending.Key(a.Ecosystem, a.Name))
				}
			}
		}
		if len(adoptionKeys) > 0 {
			latRows, err := s.Q.ListLatestByKeys(ctx, adoptionKeys)
			if err != nil {
				return nil, err
			}
			for _, lr := range latRows {
				latestIndex[pending.Key(lr.Ecosystem, lr.Name)] = pending.Latest{
					Ecosystem: lr.Ecosystem,
					Name:      lr.Name,
					Latest:    deref(lr.Latest),
					SourceURL: deref(lr.SourceUrl),
					Error:     deref(lr.Error),
				}
			}
			for prov, adopts := range adoptionsByRepo {
				behindByRepo[prov] = append(behindByRepo[prov], adopts...)
			}
		}
	}

	published := s.published(ctx)
	out := make([]RepositoryDTO, 0, len(repos))
	for _, r := range repos {
		gs := groupsByRepo[r.Name]
		gDTOs, totalPending := buildGroupDTOs(gs, branchesByRepo[r.Name], behindByRepo[r.Name], latestIndex, pending.HoldsFromJSON(r.Holds), published)
		out = append(out, RepositoryDTO{
			Name:       r.Name,
			Project:    r.Project,
			Archetype:  r.Archetype,
			LastScanAt: utcPtr(r.LastScanAt),
			HeadSha:    r.HeadSha,
			Status:     r.Status,
			Message:    r.Message,
			Pending:    totalPending,
			Groups:     gDTOs,
		})
	}
	return out, nil
}

// Repository returns one repository's pins, groups, and PostgreSQL-computed transitives.
func (s Service) Repository(ctx context.Context, name string) (RepositoryDetailDTO, error) {
	row, err := s.Q.GetRepository(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return RepositoryDetailDTO{}, &DomainError{
			Kind:    ErrNotFound,
			Message: fmt.Sprintf("no repository '%s' in the inventory", name),
		}
	}
	if err != nil {
		return RepositoryDetailDTO{}, err
	}
	pinRows, err := s.Q.ListPinsWithLatestByRepository(ctx, name)
	if err != nil {
		return RepositoryDetailDTO{}, err
	}
	groupRows, err := s.Q.ListGroupsByRepository(ctx, name)
	if err != nil {
		return RepositoryDetailDTO{}, err
	}
	branchRows, err := s.Q.ListBranchesByRepository(ctx, name)
	if err != nil {
		return RepositoryDetailDTO{}, err
	}
	pactConsumers, err := s.Q.ListPactConsumersByProvider(ctx, name)
	if err != nil {
		return RepositoryDetailDTO{}, err
	}

	branches := make(map[string]branchInfo, len(branchRows))
	for _, b := range branchRows {
		branches[b.GroupName] = branchInfo{
			branch:  b.Branch,
			state:   b.State,
			headSha: b.HeadSha,
		}
	}

	pins := make([]pending.Pin, 0, len(pinRows))
	latestIndex := make(map[string]pending.Latest, len(pinRows))
	for _, pr := range pinRows {
		pins = append(pins, pending.Pin{
			Repository:   pr.Repository,
			ManifestPath: pr.ManifestPath,
			Ecosystem:    pr.Ecosystem,
			Name:         pr.Name,
			Version:      pr.Version,
			Range:        pr.Range,
			Kind:         pr.Kind,
			Location:     pr.Location,
		})
		if pr.Latest != nil || pr.LatestError != nil || pr.SourceUrl != nil {
			latestIndex[pending.Key(pr.Ecosystem, pr.Name)] = pending.Latest{
				Ecosystem: pr.Ecosystem,
				Name:      pr.Name,
				Latest:    deref(pr.Latest),
				SourceURL: deref(pr.SourceUrl),
				Error:     deref(pr.LatestError),
			}
		}
	}

	pinsForGroups := pins
	if len(pactConsumers) > 0 {
		adopts := pending.PactAdoptions(name, pins, pactConsumers)
		if len(adopts) > 0 {
			keys := make([]string, len(adopts))
			for i, a := range adopts {
				keys[i] = pending.Key(a.Ecosystem, a.Name)
			}
			latRows, err := s.Q.ListLatestByKeys(ctx, keys)
			if err != nil {
				return RepositoryDetailDTO{}, err
			}
			for _, lr := range latRows {
				latestIndex[pending.Key(lr.Ecosystem, lr.Name)] = pending.Latest{
					Ecosystem: lr.Ecosystem,
					Name:      lr.Name,
					Latest:    deref(lr.Latest),
					SourceURL: deref(lr.SourceUrl),
					Error:     deref(lr.Error),
				}
			}
			pinsForGroups = append(append([]pending.Pin(nil), pins...), adopts...)
		}
	}

	holds := pending.HoldsFromJSON(row.Holds)
	groupDTOs, totalPending := buildGroupDTOs(groupRows, branches, pinsForGroups, latestIndex, holds, s.published(ctx))
	domainGroups := toDomainGroups(groupRows)

	pinDTOs := make([]PinDTO, 0, len(pinRows))
	for i, pr := range pinRows {
		p := pins[i]
		_, isPending := pending.NewerVersion(p, latestIndex)
		var grpPtr *string
		if g, ok := pending.GroupOf(p, domainGroups); ok {
			gCopy := g
			grpPtr = &gCopy
		}
		var locPtr *string
		if pr.Location != "" {
			lCopy := pr.Location
			locPtr = &lCopy
		}
		pinDTOs = append(pinDTOs, PinDTO{
			ManifestPath: pr.ManifestPath,
			Ecosystem:    pr.Ecosystem,
			Name:         pr.Name,
			Version:      pr.Version,
			Range:        pr.Range,
			Kind:         pr.Kind,
			Latest:       pr.Latest,
			LatestError:  pr.LatestError,
			Pending:      isPending,
			Held:         isPending && holds(pr.Name),
			Group:        grpPtr,
			Location:     locPtr,
			Scope:        "DIRECT",
		})
	}

	transitives, err := s.Graph.Transitives(ctx, name)
	if err != nil {
		return RepositoryDetailDTO{}, err
	}

	return RepositoryDetailDTO{
		Name:        row.Name,
		Project:     row.Project,
		Archetype:   row.Archetype,
		LastScanAt:  utcPtr(row.LastScanAt),
		HeadSha:     row.HeadSha,
		Status:      row.Status,
		Message:     row.Message,
		Pending:     totalPending,
		Groups:      groupDTOs,
		Pins:        pinDTOs,
		Transitives: transitives,
	}, nil
}

// Dependencies returns dependencies matching glob and optional kind, filtered in PostgreSQL.
func (s Service) Dependencies(ctx context.Context, glob, kind string) ([]DependencyDTO, error) {
	pattern := strings.TrimSpace(glob)
	if pattern == "" {
		pattern = "*"
	}
	regex := pending.GlobToRegex(pattern)
	rows, err := s.Q.ListDependenciesFiltered(ctx, store.ListDependenciesFilteredParams{
		NameRegex:  regex,
		KindFilter: strings.TrimSpace(kind),
	})
	if err != nil {
		return nil, err
	}
	type depGroup struct {
		eco       string
		name      string
		latest    *string
		checkedAt *time.Time
		err       *string
		pins      []DependencyPinDTO
	}
	groups := make(map[string]*depGroup)
	var order []string
	for _, r := range rows {
		k := pending.Key(r.Ecosystem, r.Name)
		g, ok := groups[k]
		if !ok {
			g = &depGroup{
				eco:       r.Ecosystem,
				name:      r.Name,
				latest:    r.Latest,
				checkedAt: utcPtr(r.CheckedAt),
				err:       r.LatestError,
			}
			groups[k] = g
			order = append(order, k)
		}
		_, isBehind := pending.NewerVersionFromRow(pending.Pin{
			Repository:   r.Repository,
			ManifestPath: r.ManifestPath,
			Ecosystem:    r.Ecosystem,
			Name:         r.Name,
			Version:      r.Version,
			Kind:         r.Kind,
			Location:     r.Location,
		}, pending.Latest{
			Ecosystem: r.Ecosystem,
			Name:      r.Name,
			Latest:    deref(r.Latest),
			SourceURL: deref(r.SourceUrl),
			Error:     deref(r.LatestError),
		})
		g.pins = append(g.pins, DependencyPinDTO{
			Repository:   r.Repository,
			Version:      r.Version,
			ManifestPath: r.ManifestPath,
			Pending:      isBehind,
		})
	}
	out := make([]DependencyDTO, 0, len(order))
	for _, k := range order {
		g := groups[k]
		out = append(out, DependencyDTO{
			Ecosystem: g.eco,
			Name:      g.name,
			Latest:    g.latest,
			CheckedAt: g.checkedAt,
			Error:     g.err,
			Pins:      g.pins,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Ecosystem < out[j].Ecosystem
	})
	return out, nil
}

// Pins returns the GC keep-set (GET /maintenance/api/pins).
func (s Service) Pins(ctx context.Context) (PinSourceDTO, error) {
	repos, err := s.Q.ListRepositories(ctx)
	if err != nil {
		return PinSourceDTO{}, err
	}
	if len(repos) == 0 {
		return PinSourceDTO{}, &DomainError{
			Kind:    ErrEmptyInventory,
			Message: "inventory is empty: no repository has been scanned yet",
		}
	}
	repoStates := make([]RepositoryStateDTO, 0, len(repos))
	for _, r := range repos {
		repoStates = append(repoStates, RepositoryStateDTO{
			Name:       r.Name,
			Status:     r.Status,
			LastScanAt: utcPtr(r.LastScanAt),
			HeadSha:    r.HeadSha,
		})
	}

	var pins []ArtifactPinDTO
	internalPins, err := s.Q.ListInternalRegistryPins(ctx)
	if err != nil {
		return PinSourceDTO{}, err
	}
	for _, p := range internalPins {
		pins = append(pins, ArtifactPinDTO{
			Ecosystem:    p.Ecosystem,
			Name:         p.Name,
			Version:      p.Version,
			Repository:   p.Repository,
			ManifestPath: p.ManifestPath,
			Via:          nil,
		})
	}

	gitlinkPins, err := s.Q.ListAllGitlinkPins(ctx)
	if err != nil {
		return PinSourceDTO{}, err
	}
	for _, gp := range gitlinkPins {
		via := gitlinkVia(gp.GitlinkPath, gp.Sha)
		pins = append(pins, ArtifactPinDTO{
			Ecosystem:    gp.Ecosystem,
			Name:         gp.Name,
			Version:      gp.Version,
			Repository:   gp.Repository,
			ManifestPath: gp.ManifestPath,
			Via:          &via,
		})
	}

	mainPins, err := s.Q.ListMainPinsByKind(ctx, pending.KindInternal)
	if err != nil {
		return PinSourceDTO{}, err
	}
	for _, mp := range mainPins {
		pins = append(pins, ArtifactPinDTO{
			Ecosystem:    mp.Ecosystem,
			Name:         mp.Name,
			Version:      mp.Version,
			Repository:   mp.Repository,
			ManifestPath: mp.ManifestPath,
			Via:          mp.Via,
		})
	}

	byApp, err := s.readDeployed(ctx)
	if err != nil {
		return PinSourceDTO{}, err
	}
	deployedVersions := unionVersions(byApp)
	kept, err := s.requireComplete(ctx, repos, mainPins, byApp, deployedVersions)
	if err != nil {
		return PinSourceDTO{}, err
	}
	relPins, err := s.releasePins(ctx, kept, deployedVersions)
	if err != nil {
		return PinSourceDTO{}, err
	}
	pins = append(pins, relPins...)
	pins = dedupePins(pins)

	stored := append([]ArtifactPinDTO(nil), pins...)
	carriedImgs, err := s.resolveCarried(ctx, stored, version.EcosystemDocker)
	if err != nil {
		return PinSourceDTO{}, err
	}
	carriedDaemons, err := s.resolveCarried(ctx, stored, daemonWireName)
	if err != nil {
		return PinSourceDTO{}, err
	}
	pins = append(pins, carriedImgs...)
	pins = append(pins, carriedDaemons...)

	if s.DeployedPacts != nil {
		dpPins, err := s.DeployedPacts.DeployedPactPins(ctx, byApp)
		if err != nil {
			return PinSourceDTO{}, err
		}
		for _, dp := range dpPins {
			manifest := "refs/tags/"
			if len(dp.DeployedVersions) > 0 {
				manifest += dp.DeployedVersions[0]
			}
			via := deployedPactVia(dp.ConsumerRepository, dp.DeployedVersions, dp.Provider)
			pins = append(pins, ArtifactPinDTO{
				Ecosystem:    version.EcosystemMaven,
				Name:         dp.GroupID + ":" + dp.ArtifactID,
				Version:      dp.PactVersion,
				Repository:   dp.ConsumerRepository,
				ManifestPath: manifest,
				Via:          &via,
			})
		}
	}

	pins = dedupePins(pins)
	sortPins(pins)
	return PinSourceDTO{
		GeneratedAt:  s.now(),
		Repositories: repoStates,
		Pins:         pins,
	}, nil
}

// Images returns external docker pins for qits-mirror eviction (GET /maintenance/api/pins/images).
func (s Service) Images(ctx context.Context) ([]ImagePinDTO, error) {
	repos, err := s.Q.ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	if len(repos) == 0 {
		return nil, &DomainError{
			Kind:    ErrEmptyInventory,
			Message: "inventory is empty: no repository has been scanned yet",
		}
	}
	imgRows, err := s.Q.ListExternalDockerImages(ctx)
	if err != nil {
		return nil, err
	}
	mainInternal, err := s.Q.ListMainPinsByKind(ctx, pending.KindInternal)
	if err != nil {
		return nil, err
	}
	byApp, err := s.readDeployed(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireComplete(ctx, repos, mainInternal, byApp, unionVersions(byApp)); err != nil {
		return nil, err
	}
	if len(imgRows) == 0 {
		return nil, &DomainError{
			Kind:    ErrEmptyImageKeepSet,
			Message: "no external docker image pins in the inventory",
		}
	}
	out := make([]ImagePinDTO, 0, len(imgRows))
	for _, r := range imgRows {
		out = append(out, ImagePinDTO{Name: r.Name, Version: r.Version})
	}
	return out, nil
}

// Bumps returns the newest bumps (optionally filtered to one repository).
func (s Service) Bumps(ctx context.Context, repository string, limit int) ([]BumpDTO, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.Q.ListBumpsFiltered(ctx, store.ListBumpsFilteredParams{
		Repository: strings.TrimSpace(repository),
		RowLimit:   int32(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]BumpDTO, 0, len(rows))
	for _, r := range rows {
		out = append(out, bumpDTOFromRow(r))
	}
	return out, nil
}

// PendingBumps returns bumps still in flight or awaiting release.
func (s Service) PendingBumps(ctx context.Context, limit int) (PendingBumpsDTO, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.Q.ListPendingBumps(ctx, int32(limit))
	if err != nil {
		return PendingBumpsDTO{}, err
	}
	out := make([]BumpDTO, 0, len(rows))
	for _, r := range rows {
		out = append(out, bumpDTOFromRow(r))
	}
	return PendingBumpsDTO{Bumps: out}, nil
}

// Bump returns one bump by UUID.
func (s Service) Bump(ctx context.Context, id string) (BumpDTO, error) {
	uid, err := uuid.Parse(strings.TrimSpace(id))
	if err != nil {
		return BumpDTO{}, &DomainError{
			Kind:    ErrNotFound,
			Message: "no bump '" + id + "'",
		}
	}
	row, err := s.Q.GetBump(ctx, uid.String())
	if errors.Is(err, pgx.ErrNoRows) {
		return BumpDTO{}, &DomainError{
			Kind:    ErrNotFound,
			Message: "no bump '" + id + "'",
		}
	}
	if err != nil {
		return BumpDTO{}, err
	}
	return bumpDTOFromRow(row), nil
}

// --- Internal helpers --------------------------------------------------------

func (s Service) readDeployed(ctx context.Context) (map[string][]string, error) {
	if s.Deployed == nil {
		return map[string][]string{}, nil
	}
	byApp, err := s.Deployed.ByApplication(ctx)
	if err != nil {
		return nil, &DomainError{
			Kind:    ErrDeploymentsUnanswered,
			Message: err.Error(),
		}
	}
	return byApp, nil
}

func (s Service) requireComplete(
	ctx context.Context,
	repos []store.MtRepository,
	mainPins []store.ListMainPinsByKindRow,
	byApp map[string][]string,
	deployedVersions map[string]bool,
) ([]store.MtRelease, error) {
	retired := make(map[string]bool)
	inventoryByName := make(map[string]store.MtRepository, len(repos))
	for _, r := range repos {
		inventoryByName[r.Name] = r
		if isRetiredStatus(r.Status) {
			retired[r.Name] = true
		}
	}

	versionList := make([]string, 0, len(deployedVersions))
	for v := range deployedVersions {
		versionList = append(versionList, v)
	}
	allKept, err := s.Q.ListKeptReleases(ctx, versionList)
	if err != nil {
		return nil, err
	}
	kept := make([]store.MtRelease, 0, len(allKept))
	recorded := make(map[string]bool, len(allKept))
	for _, rel := range allKept {
		if !retired[rel.Repository] || deployedVersions[rel.Version] {
			kept = append(kept, rel)
			recorded[rel.Repository+" "+rel.Version] = true
		}
	}

	if len(byApp) == 0 {
		return kept, nil
	}

	mainShas := make(map[string]map[string]bool)
	for _, mp := range mainPins {
		if mainShas[mp.Repository] == nil {
			mainShas[mp.Repository] = make(map[string]bool)
		}
		mainShas[mp.Repository][mp.Sha] = true
	}

	appProdRows, err := s.Q.ListApplicationProducers(ctx)
	if err != nil {
		return nil, err
	}
	producers := make(map[string][]string)
	for _, ap := range appProdRows {
		appName := ApplicationOf(ap.PackageName)
		if appName == "" || ap.Repository == "" {
			continue
		}
		producers[appName] = appendUnique(producers[appName], ap.Repository)
	}

	mainLatestCache := make(map[string]*store.MtLatest)
	var unrecorded []string

	apps := make([]string, 0, len(byApp))
	for a := range byApp {
		apps = append(apps, a)
	}
	sort.Strings(apps)

	for _, app := range apps {
		var candidates []string
		for _, repoName := range producers[app] {
			if r, ok := inventoryByName[repoName]; ok && !isRetiredStatus(r.Status) {
				candidates = append(candidates, repoName)
			}
		}
		if len(candidates) == 0 {
			if s.Log != nil {
				s.Log.Warn("qits-deployments serves application mapping to no maintained repository",
					"application", app, "versions", byApp[app])
			}
			continue
		}
		for _, ver := range byApp[app] {
			if reCommitTag.MatchString(ver) {
				continue
			}
			covered := false
			for _, repoName := range candidates {
				if recorded[repoName+" "+ver] {
					covered = true
					break
				}
				lat, cached := mainLatestCache[repoName]
				if !cached {
					row, err := s.Q.GetLatest(ctx, store.GetLatestParams{
						Lower: version.EcosystemGitlink,
						Name:  repoName,
					})
					if err == nil {
						lat = &row
					}
					mainLatestCache[repoName] = lat
				}
				repoRow := inventoryByName[repoName]
				if isMainRelease(lat, ver, repoRow, mainShas[repoName]) {
					covered = true
					break
				}
			}
			if !covered {
				var why []string
				for _, repoName := range candidates {
					heal := LedgerHeal{State: HealInFlight}
					if s.Heal != nil {
						heal = s.Heal.Request(deref(inventoryByName[repoName].Project), repoName, ver)
					}
					why = append(why, fmt.Sprintf("repository %s: %s", repoName, healSentence(heal, ver)))
				}
				unrecorded = append(unrecorded, fmt.Sprintf("%s %s (%s)", app, ver, strings.Join(why, "; ")))
			}
		}
	}

	if len(unrecorded) > 0 {
		return nil, &DomainError{
			Kind:    ErrUnrecordedDeployment,
			Message: "deployed release(s) not yet recorded in the ledger: " + strings.Join(unrecorded, ", "),
		}
	}
	return kept, nil
}

func (s Service) releasePins(ctx context.Context, releases []store.MtRelease, deployedVersions map[string]bool) ([]ArtifactPinDTO, error) {
	if len(releases) == 0 {
		return nil, nil
	}
	byID := make(map[string]store.MtRelease, len(releases))
	ids := make([]string, 0, len(releases))
	for _, r := range releases {
		byID[r.ID] = r
		ids = append(ids, r.ID)
	}
	pinRows, err := s.Q.ListReleasePinsByReleaseIDs(ctx, ids)
	if err != nil {
		return nil, err
	}

	type treePin struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	trees := make(map[string][]treePin)
	var out []ArtifactPinDTO

	for _, rp := range pinRows {
		rel, ok := byID[rp.ReleaseID]
		rpVer := strings.TrimSpace(deref(rp.Version))
		if !ok || rpVer == "" {
			continue
		}
		eco, ok := pending.KnownEcosystem(rp.Ecosystem)
		if !ok {
			continue
		}
		manifest := "refs/tags/" + rel.Version
		via := releaseVia(rel.Version, deployedVersions[rel.Version])
		if eco == version.EcosystemGitlink {
			key := rp.Name + "@" + rpVer
			tPins, loaded := trees[key]
			if !loaded {
				row, err := s.Q.GetGitlinkTree(ctx, store.GetGitlinkTreeParams{
					Submodule: rp.Name,
					Sha:       rpVer,
				})
				if err == nil {
					_ = json.Unmarshal([]byte(row.Pins), &tPins)
				}
				trees[key] = tPins
			}
			fullVia := via + ", " + gitlinkVia(rp.Name, rpVer)
			for _, tp := range tPins {
				vCopy := fullVia
				out = append(out, ArtifactPinDTO{
					Ecosystem:    version.EcosystemNPM,
					Name:         tp.Name,
					Version:      tp.Version,
					Repository:   rel.Repository,
					ManifestPath: manifest,
					Via:          &vCopy,
				})
			}
			continue
		}
		vCopy := via
		out = append(out, ArtifactPinDTO{
			Ecosystem:    rp.Ecosystem,
			Name:         rp.Name,
			Version:      rpVer,
			Repository:   rel.Repository,
			ManifestPath: manifest,
			Via:          &vCopy,
		})
	}
	return out, nil
}

func (s Service) resolveCarried(ctx context.Context, stored []ArtifactPinDTO, targetEco string) ([]ArtifactPinDTO, error) {
	if len(stored) == 0 {
		return nil, nil
	}
	prodRows, err := s.Q.ListCarrierProducers(ctx)
	if err != nil {
		return nil, err
	}
	producers := make(map[string]string, len(prodRows))
	for _, r := range prodRows {
		k := strings.ToLower(r.Ecosystem) + " " + r.Name
		if _, exists := producers[k]; !exists && r.Repository != "" {
			producers[k] = r.Repository
		}
	}

	versionsByRepo := make(map[string]map[string]bool)
	for _, pin := range stored {
		repo := carrierOf(producers, pin)
		if repo == "" {
			continue
		}
		if versionsByRepo[repo] == nil {
			versionsByRepo[repo] = make(map[string]bool)
		}
		versionsByRepo[repo][pin.Version] = true
	}
	if len(versionsByRepo) == 0 {
		return nil, nil
	}

	carried := make(map[string]map[string][]string)
	for repo, verSet := range versionsByRepo {
		spellings, err := s.Q.ListRepositorySpellings(ctx, repo)
		if err != nil {
			return nil, err
		}
		if len(spellings) == 0 {
			spellings = []string{repo}
		}
		vers := make([]string, 0, len(verSet))
		for v := range verSet {
			vers = append(vers, v)
		}
		rows, err := s.Q.ListArtifactsOfReleasesByEcosystem(ctx, store.ListArtifactsOfReleasesByEcosystemParams{
			Spellings: spellings,
			Versions:  vers,
			Ecosystem: targetEco,
		})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if carried[repo] == nil {
				carried[repo] = make(map[string][]string)
			}
			carried[repo][r.Version] = append(carried[repo][r.Version], r.Name)
		}
	}
	if len(carried) == 0 {
		return nil, nil
	}

	derived := make(map[string]ArtifactPinDTO)
	var order []string
	for _, pin := range stored {
		repo := carrierOf(producers, pin)
		if repo == "" {
			continue
		}
		for _, name := range carried[repo][pin.Version] {
			k := name + ":" + pin.Version + " " + pin.Repository + " " + pin.ManifestPath
			if _, exists := derived[k]; !exists {
				via := pin.Ecosystem + " " + pin.Name
				derived[k] = ArtifactPinDTO{
					Ecosystem:    targetEco,
					Name:         name,
					Version:      pin.Version,
					Repository:   pin.Repository,
					ManifestPath: pin.ManifestPath,
					Via:          &via,
				}
				order = append(order, k)
			}
		}
	}
	for _, pin := range stored {
		k := pin.Name + ":" + pin.Version + " " + pin.Repository + " " + pin.ManifestPath
		delete(derived, k)
	}
	out := make([]ArtifactPinDTO, 0, len(derived))
	for _, k := range order {
		if dto, ok := derived[k]; ok {
			out = append(out, dto)
		}
	}
	return out, nil
}

// ApplicationOf extracts the deployed application name from a docker package name
// (last path segment, matching qits-deployments PackageNames.applicationOf).
func ApplicationOf(pkgName string) string {
	trimmed := strings.TrimSpace(pkgName)
	if trimmed == "" {
		return ""
	}
	idx := strings.LastIndexByte(trimmed, '/')
	if idx >= 0 {
		trimmed = trimmed[idx+1:]
	}
	return trimmed
}

func carrierOf(producers map[string]string, pin ArtifactPinDTO) string {
	eco := strings.ToLower(pin.Ecosystem)
	if eco != version.EcosystemMaven && eco != version.EcosystemNPM {
		return ""
	}
	return producers[eco+" "+pin.Name]
}

func isRetiredStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "ABSENT", "UNDECLARED", "ARCHIVED":
		return true
	default:
		return false
	}
}

func isMainRelease(lat *store.MtLatest, ver string, repo store.MtRepository, mainShas map[string]bool) bool {
	if lat == nil || deref(lat.Error) != "" || deref(lat.Latest) != ver {
		return false
	}
	head, ok := pending.ReadGitlinkSha(deref(lat.SourceUrl))
	if !ok {
		return false
	}
	if len(mainShas) == 0 {
		return pending.SameGitlinkSha(deref(repo.HeadSha), head)
	}
	for sha := range mainShas {
		if !pending.SameGitlinkSha(sha, head) {
			return false
		}
	}
	return true
}

func healSentence(heal LedgerHeal, ver string) string {
	switch heal.State {
	case HealInFlight:
		return "being recorded from its tag now; the next read answers once it is"
	case HealNotHeld:
		return "the git host holds no tag refs/tags/" + ver + " — a deployment of a release that does not exist there, which needs a person"
	case HealFailed:
		if heal.RetryAt.IsZero() {
			return "its tag could not be read; it is asked again shortly"
		}
		return "its tag could not be read; it is asked again on the first read from " + heal.RetryAt.UTC().Format(time.RFC3339)
	case HealUnaddressable:
		return "its inventory row names no project, so its tag cannot be read yet"
	default:
		return "being recorded from its tag now; the next read answers once it is"
	}
}

func gitlinkVia(gitlinkPath, sha string) string {
	return "gitlink:" + gitlinkPath + "@" + sha
}

func releaseVia(ver string, deployedOrRollback bool) string {
	if deployedOrRollback {
		return "release " + ver + " (deployed or rollback)"
	}
	return "release " + ver + " (not on main yet)"
}

func deployedPactVia(consumer string, deployedVersions []string, provider string) string {
	return "deployed pact of " + consumer + " " + strings.Join(deployedVersions, ", ") + " against " + provider
}

func unionVersions(byApp map[string][]string) map[string]bool {
	out := make(map[string]bool)
	for _, vs := range byApp {
		for _, v := range vs {
			out[v] = true
		}
	}
	return out
}

func dedupePins(pins []ArtifactPinDTO) []ArtifactPinDTO {
	type pinKey struct {
		eco, name, ver, repo, manifest, via string
		hasVia                              bool
	}
	seen := make(map[pinKey]bool, len(pins))
	out := make([]ArtifactPinDTO, 0, len(pins))
	for _, p := range pins {
		k := pinKey{
			eco:      p.Ecosystem,
			name:     p.Name,
			ver:      p.Version,
			repo:     p.Repository,
			manifest: p.ManifestPath,
		}
		if p.Via != nil {
			k.via = *p.Via
			k.hasVia = true
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, p)
		}
	}
	return out
}

func sortPins(pins []ArtifactPinDTO) {
	sort.Slice(pins, func(i, j int) bool {
		a, b := pins[i], pins[j]
		if a.Ecosystem != b.Ecosystem {
			return a.Ecosystem < b.Ecosystem
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.Version != b.Version {
			return a.Version < b.Version
		}
		if a.Repository != b.Repository {
			return a.Repository < b.Repository
		}
		return a.ManifestPath < b.ManifestPath
	})
}

func toDomainGroups(rows []store.MtGroup) []pending.Group {
	out := make([]pending.Group, 0, len(rows))
	for _, g := range rows {
		out = append(out, pending.Group{
			Name:     g.Name,
			Ordinal:  int(g.Ordinal),
			Patterns: pending.ParsePatterns(g.Patterns),
			Source:   g.Source,
			Kind:     deref(g.Kind),
		})
	}
	return out
}

func buildGroupDTOs(groupRows []store.MtGroup, branches map[string]branchInfo, pins []pending.Pin, latest map[string]pending.Latest, holds func(string) bool, published pending.PublishedVersions) ([]GroupDTO, int) {
	domainGroups := toDomainGroups(groupRows)
	counts := pending.CountByGroup(pins, latest, domainGroups, holds, published)
	out := make([]GroupDTO, 0, len(groupRows))
	total := 0
	for _, g := range groupRows {
		branchName := legacyBranchPrefix + g.Name
		branchState := "NONE"
		var headSha *string
		if b, ok := branches[g.Name]; ok {
			branchName = b.branch
			branchState = b.state
			headSha = b.headSha
		}
		cnt := counts[g.Name]
		total += cnt
		out = append(out, GroupDTO{
			Name:    g.Name,
			Source:  g.Source,
			Kind:    g.Kind,
			Branch:  branchName,
			State:   branchState,
			HeadSha: headSha,
			Pending: cnt,
		})
	}
	return out, total
}

func bumpDTOFromRow(r store.MtBump) BumpDTO {
	mode := strings.TrimSpace(r.Mode)
	if mode == "" {
		mode = "GROUP"
	}
	configPath := legacyBumpConfigPath
	if strings.EqualFold(mode, "AUTOMATION") && strings.TrimSpace(deref(r.AutomationKind)) != "" {
		configPath = legacyAutomationConfigDir + strings.TrimSpace(deref(r.AutomationKind)) + ".yml"
	}
	var ciRunIDs []string
	if ci := strings.TrimSpace(deref(r.CiRunID)); ci != "" {
		ciRunIDs = strings.Split(ci, ",")
	} else {
		ciRunIDs = []string{}
	}
	changes := parseStoredChanges(deref(r.Changes))
	var failure *FailureDTO
	if r.FailedStepIndex != nil || deref(r.FailedStepImage) != "" || r.FailedStepExit != nil || deref(r.FailureExcerpt) != "" {
		failure = &FailureDTO{
			StepIndex: int32ToIntPtr(r.FailedStepIndex),
			Image:     r.FailedStepImage,
			ExitCode:  int32ToIntPtr(r.FailedStepExit),
			Excerpt:   r.FailureExcerpt,
		}
	}
	return BumpDTO{
		ID:               r.ID,
		Repository:       r.Repository,
		Group:            r.GroupName,
		Mode:             mode,
		Branch:           r.Branch,
		Environment:      r.Environment,
		Trigger:          r.Trigger,
		Status:           r.Status,
		CIEventID:        r.CiEventID,
		CIRunID:          r.CiRunID,
		CIRunIDs:         ciRunIDs,
		ConfigPath:       configPath,
		CIRunStatus:      r.CiRunStatus,
		StartedAt:        r.StartedAt.UTC(),
		FinishedAt:       utcPtr(r.FinishedAt),
		Message:          r.Message,
		ResultSha:        r.ResultSha,
		ReleaseRequestID: r.ReleaseRequestID,
		ReleaseState:     r.ReleaseState,
		ReleaseDetail:    r.ReleaseDetail,
		ReleaseStateAt:   utcPtr(r.ReleaseStateAt),
		BaseRef:          r.BaseRef,
		ReplaceHead:      r.ReplaceHead,
		Changes:          changes,
		Failure:          failure,
	}
}

func parseStoredChanges(raw string) []pending.Change {
	if strings.TrimSpace(raw) == "" {
		return []pending.Change{}
	}
	var out []pending.Change
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return []pending.Change{}
	}
	return out
}

func appendUnique(slice []string, v string) []string {
	for _, s := range slice {
		if s == v {
			return slice
		}
	}
	return append(slice, v)
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func int32ToIntPtr(n *int32) *int {
	if n == nil {
		return nil
	}
	v := int(*n)
	return &v
}
