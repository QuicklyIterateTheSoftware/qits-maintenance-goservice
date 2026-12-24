// Package deployedpacts implements GET /maintenance/api/deployed-pacts,
// GET /maintenance/api/deployed-pacts/interactions, and
// GET /maintenance/api/userflows/traces with bounded LRU jar/index caches
// and targeted PostgreSQL queries (no full-table mt_pin reads).
package deployedpacts

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/apigen"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/manifest"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

const (
	GroupID                = "eu.wohlben.qits"
	PactInfix              = "-pacts-"
	GoldenMastersSuffix    = "-golden-masters"
	GoldenMastersIndexPath = "golden-masters/index.json"
	PactDir                = "pacts/"
	MaxJarCacheSize        = 512
	MaxIndexCacheSize      = 256
	TraceDepthCap          = 8

	// NodeAgentImage is the image name under which the nodes control service
	// lists its agents' versions: its own image, as the agent is released with it.
	NodeAgentImage = "qits/nodes-control"
	// NodeAgentsWithin bounds the read of those versions: every answer about
	// deployed pacts waits for it.
	NodeAgentsWithin = 5 * time.Second
)

var (
	ErrBadRequest        = errors.New("bad request")
	ErrDeploymentsDown   = errors.New("qits-deployments unanswered")
	ErrSystemDown        = errors.New("qits-system unanswered")
	ErrPactJarUnreadable = errors.New("pact jar unreadable")
)

type DomainError struct {
	Kind    error
	Message string
}

func (e *DomainError) Error() string { return e.Message }
func (e *DomainError) Unwrap() error { return e.Kind }

// JarDownload is the outcome of fetching a jar off the hosted Maven registry.
type JarDownload struct {
	OK       bool
	NotFound bool
	Body     []byte
	URL      string
	Failure  string
}

// JarFetcher downloads jars from the hosted Maven registry.
type JarFetcher interface {
	DownloadJar(ctx context.Context, groupID, artifactID, ver string) JarDownload
}

// BlobLookup is the outcome of reading one file from githost at a ref.
type BlobLookup struct {
	Found   bool
	Absent  bool
	Content string
	Error   string
}

// ReleaseBlobReader reads .config/qits/release.yml at refs/tags/<version> from githost.
type ReleaseBlobReader interface {
	ReadBlob(ctx context.Context, project, repo, ref, path string) BlobLookup
}

// RunnerReader reads the target-runner versions by image (qits/<name>, no
// registry host) from qits-system: those that run on a target, and those pinned
// for the service or a target, which run after the next move.
type RunnerReader interface {
	RunnerVersions(ctx context.Context) (map[string][]string, error)
}

// NodeAgentReader reads the versions of the agents on the platform's nodes, by
// image, from the nodes control service (qits-5155).
type NodeAgentReader interface {
	NodeAgentVersions(ctx context.Context) (map[string][]string, error)
}

// --- DTOs matching Java wire shapes verbatim ---------------------------------

// The answers, as docs/openapi.yml has them.
type (
	DeployedPactDTO             = apigen.DeployedPactDto
	DeployedPactsDTO            = apigen.DeployedPactsDto
	ProviderStateDTO            = apigen.ProviderStateDto
	InteractionDTO              = apigen.InteractionDto
	ConsumerPactDTO             = apigen.ConsumerPactDto
	DeployedPactInteractionsDTO = apigen.DeployedPactInteractionsDto
	PublishedEventDTO           = apigen.PublishedEventDto
	CallDTO                     = apigen.CallDto
	TraceDTO                    = apigen.TraceDto
	UserflowTracesDTO           = apigen.UserflowTracesDto
)

// --- Internal parsed jar & index types ---------------------------------------

type trigger struct {
	kind        string
	app         string
	interaction string
	route       string
	operationID string
	event       string
}

type tracedInteraction struct {
	interaction InteractionDTO
	trigger     *trigger
	via         *string
}

type jarResult struct {
	read         bool
	interactions []InteractionDTO
	traced       []tracedInteraction
	url          string
	reason       string
}

type gmIndex struct {
	coordinate        string
	publishesRecorded bool
	operations        map[string]map[string][]string // state -> opID -> sorted events
	reason            string
}

func (idx gmIndex) isRead() bool { return idx.coordinate != "" && idx.reason == "" }

// Service implements DeployedPacts, DeployedPactInteractions, and UserflowTraces.
type Service struct {
	Q        *store.Queries
	Deployed inventory.DeployedReader
	Runners  RunnerReader
	Agents   NodeAgentReader
	Jars     JarFetcher
	GitHost  ReleaseBlobReader
	Clock    func() time.Time
	Log      *slog.Logger

	mu         sync.Mutex
	jarCache   map[string]jarResult
	jarOrder   []string
	indexCache map[string]gmIndex
	indexOrder []string
}

func (s *Service) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}

// ForgetCaches clears in-memory jar and index LRU caches (used in contract/golden tests).
func (s *Service) ForgetCaches() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jarCache = nil
	s.jarOrder = nil
	s.indexCache = nil
	s.indexOrder = nil
}

// Providers returns every provider repository named by any eu.wohlben.qits:*-pacts-* artifact.
func (s *Service) Providers(ctx context.Context) ([]string, error) {
	names, err := s.Q.ListArtifactNamesContaining(ctx, store.ListArtifactNamesContainingParams{
		Ecosystem: version.EcosystemMaven,
		Substring: PactInfix,
	})
	if err != nil {
		return nil, err
	}
	prefix := GroupID + ":"
	seen := make(map[string]bool)
	var out []string
	for _, n := range names {
		if !strings.HasPrefix(n, prefix) {
			continue
		}
		artID := n[len(prefix):]
		for off := 0; ; {
			idx := strings.Index(artID[off:], PactInfix)
			if idx < 0 {
				break
			}
			pos := off + idx
			if pos > 0 {
				prov := strings.TrimSpace(artID[pos+len(PactInfix):])
				if prov != "" && !seen[prov] {
					seen[prov] = true
					out = append(out, prov)
				}
			}
			off = pos + 1
		}
	}
	sort.Strings(out)
	return out, nil
}

// DeployedPactPins implements inventory.DeployedPactsSource for GET /maintenance/api/pins.
func (s *Service) DeployedPactPins(ctx context.Context, byApp map[string][]string) ([]inventory.DeployedPactPin, error) {
	providers, err := s.Providers(ctx)
	if err != nil || len(providers) == 0 {
		return nil, err
	}
	var cached map[string][]string
	var computed bool
	getServed := func() (map[string][]string, error) {
		if !computed {
			var e error
			cached, e = s.deployedByRepository(ctx, byApp)
			if e != nil {
				return nil, e
			}
			computed = true
		}
		return cached, nil
	}
	var out []inventory.DeployedPactPin
	for _, prov := range providers {
		dto, err := s.ofWithSupplier(ctx, prov, getServed)
		if err != nil {
			return nil, err
		}
		for _, p := range dto.Pacts {
			out = append(out, inventory.DeployedPactPin{
				ConsumerRepository: p.ConsumerRepository,
				GroupID:            p.GroupID,
				ArtifactID:         p.ArtifactID,
				PactVersion:        p.PactVersion,
				DeployedVersions:   p.DeployedVersions,
				Provider:           prov,
			})
		}
	}
	return out, nil
}

// Of answers GET /maintenance/api/deployed-pacts?provider=...
func (s *Service) Of(ctx context.Context, provider string) (DeployedPactsDTO, error) {
	return s.ofWithSupplier(ctx, provider, func() (map[string][]string, error) {
		byApp, err := s.readDeployed(ctx)
		if err != nil {
			return nil, err
		}
		return s.deployedByRepository(ctx, byApp)
	})
}

func (s *Service) ofWithSupplier(ctx context.Context, provider string, getDeployed func() (map[string][]string, error)) (DeployedPactsDTO, error) {
	name := strings.TrimSpace(provider)
	if name == "" {
		return DeployedPactsDTO{}, &DomainError{
			Kind:    ErrBadRequest,
			Message: "provider names the provider repository, and is required",
		}
	}
	pactVersions, err := s.pactVersionsByConsumer(ctx, name)
	if err != nil {
		return DeployedPactsDTO{}, err
	}
	if len(pactVersions) == 0 {
		return DeployedPactsDTO{Provider: name, Pacts: []DeployedPactDTO{}}, nil
	}
	depByRepo, err := getDeployed()
	if err != nil {
		return DeployedPactsDTO{}, err
	}

	consumers := make([]string, 0, len(pactVersions))
	for c := range pactVersions {
		consumers = append(consumers, c)
	}
	sort.Strings(consumers)

	var pacts []DeployedPactDTO
	for _, consumer := range consumers {
		sortedPacts := pactVersions[consumer]
		var declared map[string][]string
		byPact := make(map[string]map[string]bool)

		for _, ver := range depByRepo[consumer] {
			if !version.IsCalver(ver) {
				continue
			}
			floored := floorCalver(sortedPacts, ver)
			if floored == "" {
				continue
			}
			if declared == nil {
				declared = s.storedReleasePactProviders(ctx, consumer)
			}
			if !s.stillDeclared(ctx, consumer, ver, name, declared) {
				continue
			}
			if byPact[floored] == nil {
				byPact[floored] = make(map[string]bool)
			}
			byPact[floored][ver] = true
		}

		pactKeys := make([]string, 0, len(byPact))
		for pv := range byPact {
			pactKeys = append(pactKeys, pv)
		}
		sort.Slice(pactKeys, func(i, j int) bool {
			return version.CompareCalver(pactKeys[i], pactKeys[j]) < 0
		})
		for _, pv := range pactKeys {
			vers := make([]string, 0, len(byPact[pv]))
			for v := range byPact[pv] {
				vers = append(vers, v)
			}
			// Newest deployed version first.
			sort.Slice(vers, func(i, j int) bool {
				return version.CompareCalver(vers[i], vers[j]) > 0
			})
			pacts = append(pacts, DeployedPactDTO{
				ConsumerRepository: consumer,
				GroupID:            GroupID,
				ArtifactID:         consumer + PactInfix + name,
				PactVersion:        pv,
				DeployedVersions:   vers,
			})
		}
	}
	if pacts == nil {
		pacts = []DeployedPactDTO{}
	}
	return DeployedPactsDTO{Provider: name, Pacts: pacts}, nil
}

// Interactions answers GET /maintenance/api/deployed-pacts/interactions?provider=...
func (s *Service) Interactions(ctx context.Context, provider string) (DeployedPactInteractionsDTO, error) {
	deployed, err := s.Of(ctx, provider)
	if err != nil {
		return DeployedPactInteractionsDTO{}, err
	}
	if len(deployed.Pacts) == 0 {
		return DeployedPactInteractionsDTO{Provider: deployed.Provider, Pacts: []ConsumerPactDTO{}}, nil
	}
	declaringList, err := s.Q.ListPactConsumersByProvider(ctx, deployed.Provider)
	if err != nil {
		return DeployedPactInteractionsDTO{}, err
	}
	declaring := make(map[string]bool, len(declaringList))
	for _, c := range declaringList {
		declaring[c] = true
	}
	pacts := make([]ConsumerPactDTO, 0, len(deployed.Pacts))
	for _, p := range deployed.Pacts {
		if !declaring[p.ConsumerRepository] {
			continue
		}
		res := s.readJar(ctx, p, deployed.Provider)
		if !res.read {
			coord := fmt.Sprintf("%s:%s:%s", p.GroupID, p.ArtifactID, p.PactVersion)
			return DeployedPactInteractionsDTO{}, &DomainError{
				Kind:    ErrPactJarUnreadable,
				Message: fmt.Sprintf("could not read pact jar %s (%s): %s", coord, res.url, res.reason),
			}
		}
		pacts = append(pacts, ConsumerPactDTO{
			ConsumerRepository: p.ConsumerRepository,
			PactVersion:        p.PactVersion,
			DeployedVersions:   p.DeployedVersions,
			Interactions:       res.interactions,
		})
	}
	return DeployedPactInteractionsDTO{Provider: deployed.Provider, Pacts: pacts}, nil
}

// Traces answers GET /maintenance/api/userflows/traces?consumer=...&interaction=...
func (s *Service) Traces(ctx context.Context, consumer, interactionFilter string) (UserflowTracesDTO, error) {
	name := strings.TrimSpace(consumer)
	if name == "" {
		return UserflowTracesDTO{}, &DomainError{
			Kind:    ErrBadRequest,
			Message: "consumer names the consumer repository, and is required",
		}
	}
	only := strings.TrimSpace(interactionFilter)
	w := &traceWalk{
		svc:                s,
		ctx:                ctx,
		deployedByProvider: make(map[string]DeployedPactsDTO),
		pactsByConsumer:    make(map[string]consumerEntries),
		indexByProvider:    make(map[string]gmIndex),
		unreadableSet:      make(map[string]bool),
	}
	entries, err := w.pactsOf(name)
	if err != nil {
		return UserflowTracesDTO{}, err
	}

	byInteraction := make(map[string][]traceEntry)
	for _, e := range entries {
		if e.traced.trigger == nil || e.traced.trigger.kind != "ui" || e.traced.trigger.interaction == "" {
			continue
		}
		if only != "" && e.traced.trigger.interaction != only {
			continue
		}
		byInteraction[e.traced.trigger.interaction] = append(byInteraction[e.traced.trigger.interaction], e)
	}
	slugs := make([]string, 0, len(byInteraction))
	for slug := range byInteraction {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)

	traces := make([]TraceDTO, 0, len(slugs))
	for _, slug := range slugs {
		es := byInteraction[slug]
		routeSet := make(map[string]bool)
		for _, e := range es {
			if e.traced.trigger != nil && e.traced.trigger.route != "" {
				routeSet[e.traced.trigger.route] = true
			}
		}
		routes := sortedKeys(routeSet)
		calls, err := w.buildCalls(es, nil, 1)
		if err != nil {
			return UserflowTracesDTO{}, err
		}
		traces = append(traces, TraceDTO{
			Interaction: slug,
			Routes:      routes,
			Calls:       calls,
		})
	}
	return UserflowTracesDTO{
		Consumer:   name,
		Traces:     traces,
		Unresolved: sortedKeys(w.unreadableSet),
	}, nil
}

// --- Trace walker ------------------------------------------------------------

type traceEntry struct {
	consumer    string
	provider    string
	pactVersion string
	traced      tracedInteraction
}

type consumerEntries struct {
	entries    []traceEntry
	unreadable []string
}

type traceWalk struct {
	svc                *Service
	ctx                context.Context
	deployedLoaded     bool
	deployedRepos      map[string][]string
	deployedByProvider map[string]DeployedPactsDTO
	pactsByConsumer    map[string]consumerEntries
	indexByProvider    map[string]gmIndex
	gmArtifactsLoaded  bool
	gmArtifacts        []store.ListArtifactsNamedWithSuffixRow
	reactionsLoaded    bool
	reactionsByEvent   map[string][]traceEntry
	unreadableSet      map[string]bool
}

func (w *traceWalk) getDeployed() (map[string][]string, error) {
	if !w.deployedLoaded {
		byApp, err := w.svc.readDeployed(w.ctx)
		if err != nil {
			return nil, err
		}
		repos, err := w.svc.deployedByRepository(w.ctx, byApp)
		if err != nil {
			return nil, err
		}
		w.deployedRepos = repos
		w.deployedLoaded = true
	}
	return w.deployedRepos, nil
}

func (w *traceWalk) pacts(consumer string) (consumerEntries, error) {
	if cached, ok := w.pactsByConsumer[consumer]; ok {
		return cached, nil
	}
	providers, err := w.svc.Q.ListPactProvidersByConsumer(w.ctx, consumer)
	if err != nil {
		return consumerEntries{}, err
	}
	var entries []traceEntry
	failedSet := make(map[string]bool)
	for _, prov := range providers {
		dp, ok := w.deployedByProvider[prov]
		if !ok {
			var err error
			dp, err = w.svc.ofWithSupplier(w.ctx, prov, w.getDeployed)
			if err != nil {
				return consumerEntries{}, err
			}
			w.deployedByProvider[prov] = dp
		}
		var newest *DeployedPactDTO
		for i := range dp.Pacts {
			p := &dp.Pacts[i]
			if p.ConsumerRepository == consumer && (newest == nil || version.CompareCalver(p.PactVersion, newest.PactVersion) > 0) {
				newest = p
			}
		}
		if newest == nil {
			continue
		}
		jar := w.svc.readJar(w.ctx, *newest, prov)
		if !jar.read {
			why := fmt.Sprintf("the pact %s:%s:%s could not be read: %s", newest.GroupID, newest.ArtifactID, newest.PactVersion, jar.reason)
			failedSet[why] = true
			w.unreadableSet[why] = true
			continue
		}
		for _, tr := range jar.traced {
			entries = append(entries, traceEntry{
				consumer:    consumer,
				provider:    prov,
				pactVersion: newest.PactVersion,
				traced:      tr,
			})
		}
	}
	res := consumerEntries{entries: entries, unreadable: sortedKeys(failedSet)}
	w.pactsByConsumer[consumer] = res
	return res, nil
}

func (w *traceWalk) pactsOf(consumer string) ([]traceEntry, error) {
	ce, err := w.pacts(consumer)
	return ce.entries, err
}

func (w *traceWalk) indexOf(provider string) gmIndex {
	if idx, ok := w.indexByProvider[provider]; ok {
		return idx
	}
	if !w.gmArtifactsLoaded {
		rows, err := w.svc.Q.ListArtifactsNamedWithSuffix(w.ctx, store.ListArtifactsNamedWithSuffixParams{
			Ecosystem: version.EcosystemMaven,
			Suffix:    GoldenMastersSuffix,
		})
		if err == nil {
			w.gmArtifacts = rows
		}
		w.gmArtifactsLoaded = true
	}
	idx := w.svc.readGoldenMasterIndex(w.ctx, provider, w.gmArtifacts)
	w.indexByProvider[provider] = idx
	return idx
}

func (w *traceWalk) reactions(event string) ([]traceEntry, error) {
	if !w.reactionsLoaded {
		edges, err := w.svc.Q.ListAllPactEdges(w.ctx)
		if err != nil {
			return nil, err
		}
		consumersSet := make(map[string]bool)
		for _, e := range edges {
			consumersSet[e.ConsumerRepository] = true
		}
		byEvent := make(map[string][]traceEntry)
		for _, c := range sortedKeys(consumersSet) {
			ce, err := w.pacts(c)
			if err != nil {
				return nil, err
			}
			for _, entry := range ce.entries {
				if entry.traced.trigger != nil && entry.traced.trigger.kind == "event" && entry.traced.trigger.event != "" {
					evName := parseTriggerEventName(entry.traced.trigger.event)
					if evName != "" {
						byEvent[evName] = append(byEvent[evName], entry)
					}
				}
			}
		}
		w.reactionsByEvent = byEvent
		w.reactionsLoaded = true
	}
	return w.reactionsByEvent[event], nil
}

type callKey struct {
	consumer    string
	provider    string
	operationID string
	hasOpID     bool
	request     string
}

func (w *traceWalk) buildCalls(entries []traceEntry, path []string, depth int) ([]CallDTO, error) {
	grouped := make(map[callKey][]traceEntry)
	for _, e := range entries {
		k := callKey{consumer: e.consumer, provider: e.provider}
		if e.traced.interaction.OperationID != nil {
			k.operationID = *e.traced.interaction.OperationID
			k.hasOpID = true
		} else {
			k.request = e.traced.interaction.Method + " " + e.traced.interaction.Path
		}
		grouped[k] = append(grouped[k], e)
	}
	calls := make([]CallDTO, 0, len(grouped))
	for k, grp := range grouped {
		c, err := w.buildCall(k, grp, path, depth)
		if err != nil {
			return nil, err
		}
		calls = append(calls, c)
	}
	sort.Slice(calls, func(i, j int) bool {
		a, b := calls[i], calls[j]
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		if cmp := cmpOptStr(a.OperationID, b.OperationID); cmp != 0 {
			return cmp < 0
		}
		if a.Consumer != b.Consumer {
			return a.Consumer < b.Consumer
		}
		if a.Method != b.Method {
			return a.Method < b.Method
		}
		return a.Path < b.Path
	})
	return calls, nil
}

func (w *traceWalk) buildCall(k callKey, group []traceEntry, path []string, depth int) (CallDTO, error) {
	stateSet := make(map[string]bool)
	viaSet := make(map[string]bool)
	bestPactVer := ""
	first := group[0]
	for _, e := range group {
		for _, st := range e.traced.interaction.ProviderStates {
			if st.Name != nil && *st.Name != "" {
				stateSet[*st.Name] = true
			}
		}
		if e.traced.via != nil && *e.traced.via != "" {
			viaSet[*e.traced.via] = true
		}
		if bestPactVer == "" || version.CompareCalver(e.pactVersion, bestPactVer) > 0 {
			bestPactVer = e.pactVersion
		}
		if e.traced.interaction.Path < first.traced.interaction.Path ||
			(e.traced.interaction.Path == first.traced.interaction.Path && e.traced.interaction.Method < first.traced.interaction.Method) {
			first = e
		}
	}
	states := sortedKeys(stateSet)
	var viaPtr *string
	if vias := sortedKeys(viaSet); len(vias) > 0 {
		v := vias[0]
		viaPtr = &v
	}
	var opPtr *string
	nodeSuffix := k.request
	if k.hasOpID {
		op := k.operationID
		opPtr = &op
		nodeSuffix = k.operationID
	}
	node := "call " + k.provider + " " + nodeSuffix
	idx := w.indexOf(k.provider)
	recorded := idx.isRead() && idx.publishesRecorded

	if sliceContains(path, node) {
		return CallDTO{
			Consumer: k.consumer, Provider: k.provider, OperationID: opPtr,
			Method: first.traced.interaction.Method, Path: first.traced.interaction.Path,
			States: states, PactVersion: bestPactVer, Via: viaPtr, EventsRecorded: recorded,
			Publishes: []PublishedEventDTO{}, Calls: []CallDTO{}, Cycle: true,
			Unresolved: nil,
		}, nil
	}
	if depth > TraceDepthCap {
		d := "depth"
		return CallDTO{
			Consumer: k.consumer, Provider: k.provider, OperationID: opPtr,
			Method: first.traced.interaction.Method, Path: first.traced.interaction.Path,
			States: states, PactVersion: bestPactVer, Via: viaPtr, EventsRecorded: recorded,
			Publishes: []PublishedEventDTO{}, Calls: []CallDTO{}, Unresolved: &d,
			Cycle: false,
		}, nil
	}

	below := append(append([]string(nil), path...), node)
	unresolvedSet := make(map[string]bool)
	eventSet := make(map[string]bool)
	if !idx.isRead() && idx.reason != "" {
		unresolvedSet[idx.reason] = true
	}
	if recorded && k.hasOpID {
		var missing []string
		for _, st := range states {
			byOp := idx.operations[st]
			if evs, ok := byOp[k.operationID]; ok {
				for _, ev := range evs {
					eventSet[ev] = true
				}
			} else {
				missing = append(missing, "'"+st+"'")
			}
		}
		if len(missing) > 0 {
			unresolvedSet[fmt.Sprintf("the golden masters %s record no %s in %s", idx.coordinate, k.operationID, strings.Join(missing, ", "))] = true
		}
	}

	publishes := make([]PublishedEventDTO, 0, len(eventSet))
	for _, ev := range sortedKeys(eventSet) {
		evNode := "event " + ev
		if sliceContains(below, evNode) {
			publishes = append(publishes, PublishedEventDTO{Event: ev, Reactions: []CallDTO{}, Cycle: true})
			continue
		}
		afterEv := append(append([]string(nil), below...), evNode)
		reacts, err := w.reactions(ev)
		if err != nil {
			return CallDTO{}, err
		}
		reactCalls, err := w.buildCalls(reacts, afterEv, depth+1)
		if err != nil {
			return CallDTO{}, err
		}
		publishes = append(publishes, PublishedEventDTO{Event: ev, Reactions: reactCalls, Cycle: false})
	}

	calls := []CallDTO{}
	if k.hasOpID {
		own, err := w.pacts(k.provider)
		if err != nil {
			return CallDTO{}, err
		}
		for _, u := range own.unreadable {
			unresolvedSet[u] = true
		}
		var triggered []traceEntry
		for _, entry := range own.entries {
			if entry.traced.trigger != nil && entry.traced.trigger.kind == "operation" && entry.traced.trigger.operationID == k.operationID {
				triggered = append(triggered, entry)
			}
		}
		calls, err = w.buildCalls(triggered, below, depth+1)
		if err != nil {
			return CallDTO{}, err
		}
	}

	var unresolvedPtr *string
	if us := sortedKeys(unresolvedSet); len(us) > 0 {
		joined := strings.Join(us, "; ")
		unresolvedPtr = &joined
	}
	return CallDTO{
		Consumer: k.consumer, Provider: k.provider, OperationID: opPtr,
		Method: first.traced.interaction.Method, Path: first.traced.interaction.Path,
		States: states, PactVersion: bestPactVer, Via: viaPtr, EventsRecorded: recorded,
		Publishes: publishes, Calls: calls, Unresolved: unresolvedPtr, Cycle: false,
	}, nil
}

// --- Helpers: deployed resolution, jar parsing, LRU caches -------------------

func (s *Service) readDeployed(ctx context.Context) (map[string][]string, error) {
	if s.Deployed == nil {
		return map[string][]string{}, nil
	}
	byApp, err := s.Deployed.ByApplication(ctx)
	if err != nil {
		return nil, &DomainError{Kind: ErrDeploymentsDown, Message: err.Error()}
	}
	return byApp, nil
}

// readRunners fails like readDeployed: without the runner versions the answer
// would lack their pacts, and a provider would release unchecked (qits-4737).
func (s *Service) readRunners(ctx context.Context) (map[string][]string, error) {
	if s.Runners == nil {
		return map[string][]string{}, nil
	}
	byImage, err := s.Runners.RunnerVersions(ctx)
	if err != nil {
		return nil, &DomainError{Kind: ErrSystemDown, Message: err.Error()}
	}
	return byImage, nil
}

// nodeAgents are the versions of the agents on the platform's nodes
// (qits-5155). The nodes control service belongs to another project: a platform
// may not have it, and nothing here fails without it. Not asked at all while no
// release is known to publish its image. While it does not answer, the versions
// of its last answer keep counting, however old: an agent does not stop because
// the service that lists it is away. Only an answer without a version ends it.
func (s *Service) nodeAgents(ctx context.Context) ([]string, error) {
	if s.Agents == nil {
		return nil, nil
	}
	at := s.now()
	within, cancel := context.WithTimeout(ctx, NodeAgentsWithin)
	defer cancel()
	byImage, failure := s.Agents.NodeAgentVersions(within)
	if failure == nil {
		versions := slices.Clone(byImage[NodeAgentImage])
		slices.Sort(versions)
		versions = slices.Compact(versions)
		if versions == nil {
			versions = []string{}
		}
		raw, err := json.Marshal(versions)
		if err != nil {
			return nil, err
		}
		return versions, s.Q.UpsertReportedVersions(ctx, store.UpsertReportedVersionsParams{Image: NodeAgentImage, Versions: string(raw), ReadAt: at})
	}
	known, err := s.Q.GetReportedVersions(ctx, NodeAgentImage)
	if errors.Is(err, pgx.ErrNoRows) {
		s.warn(ctx, "the nodes control service never answered which agent versions run; none counts as deployed", "error", failure)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var versions []string
	if err := json.Unmarshal([]byte(known.Versions), &versions); err != nil {
		return nil, fmt.Errorf("the known agent versions are unreadable: %w", err)
	}
	s.warn(ctx, "the nodes control service does not answer; the agent versions of its last answer keep counting as deployed",
		"error", failure, "versions", versions, "readAt", known.ReadAt)
	return versions, nil
}

func (s *Service) warn(ctx context.Context, msg string, args ...any) {
	if s.Log != nil {
		s.Log.WarnContext(ctx, msg, args...)
	}
}

func (s *Service) deployedByRepository(ctx context.Context, byApp map[string][]string) (map[string][]string, error) {
	byRepoSet := make(map[string]map[string]bool)
	add := func(repo, ver string) {
		if byRepoSet[repo] == nil {
			byRepoSet[repo] = make(map[string]bool)
		}
		byRepoSet[repo][ver] = true
	}

	runners, err := s.readRunners(ctx)
	if err != nil {
		return nil, err
	}
	appProdRows, err := s.Q.ListApplicationProducers(ctx)
	if err != nil {
		return nil, err
	}
	published := make(map[string]bool, len(appProdRows))
	for _, ap := range appProdRows {
		published[ap.PackageName] = true
		// The runners are no application of qits-deployments: qits-system starts
		// them on the targets from their image. A runner reports no image, so a
		// version may be listed under both; stillDeclared drops it for the
		// repository that never released it.
		for _, ver := range runners[ap.PackageName] {
			add(ap.Repository, ver)
		}
		appName := inventory.ApplicationOf(ap.PackageName)
		if appName == "" || ap.Repository == "" {
			continue
		}
		for _, ver := range byApp[appName] {
			add(ap.Repository, ver)
		}
	}

	if published[NodeAgentImage] {
		agents, err := s.nodeAgents(ctx)
		if err != nil {
			return nil, err
		}
		for _, ap := range appProdRows {
			if ap.PackageName != NodeAgentImage || ap.Repository == "" {
				continue
			}
			for _, ver := range agents {
				add(ap.Repository, ver)
			}
		}
	}

	// An image no release published has no repository, so no pacts to name.
	for image, vers := range runners {
		if !published[image] && s.Log != nil {
			s.Log.WarnContext(ctx, "no release is known to publish this runner image; its versions count for no repository", "image", image, "versions", vers)
		}
	}

	// A tool that is run from a clone of its main (the bootstrap) is in use at
	// its newest release: nothing deploys or pins it (qits-4840). So is an app
	// that people install from the APK store (qits-5010).
	tools, err := s.Q.ListUndeployedReleases(ctx)
	if err != nil {
		return nil, err
	}
	for _, tool := range tools {
		add(tool.Repository, tool.Version)
	}

	// Union pin-carried images (uses SQL-filtered ListInternalRegistryPins, never allPins()).
	pinRows, err := s.Q.ListInternalRegistryPins(ctx)
	if err != nil {
		return nil, err
	}
	if len(pinRows) > 0 {
		prodRows, err := s.Q.ListCarrierProducers(ctx)
		if err != nil {
			return nil, err
		}
		producers := make(map[string]string, len(prodRows))
		for _, pr := range prodRows {
			k := strings.ToLower(pr.Ecosystem) + " " + pr.Name
			if _, exists := producers[k]; !exists && pr.Repository != "" {
				producers[k] = pr.Repository
			}
		}
		verByProducer := make(map[string]map[string]bool)
		for _, p := range pinRows {
			eco := strings.ToLower(p.Ecosystem)
			if eco != version.EcosystemMaven && eco != version.EcosystemNPM {
				continue
			}
			if repo := producers[eco+" "+p.Name]; repo != "" {
				if verByProducer[repo] == nil {
					verByProducer[repo] = make(map[string]bool)
				}
				verByProducer[repo][p.Version] = true
			}
		}
		for repo, verSet := range verByProducer {
			spellings, err := s.Q.ListRepositorySpellings(ctx, repo)
			if err != nil {
				return nil, err
			}
			if len(spellings) == 0 {
				spellings = []string{repo}
			}
			rows, err := s.Q.ListArtifactsOfReleasesByEcosystem(ctx, store.ListArtifactsOfReleasesByEcosystemParams{
				Spellings: spellings,
				Versions:  sortedKeys(verSet),
				Ecosystem: version.EcosystemDocker,
			})
			if err != nil {
				return nil, err
			}
			for _, r := range rows {
				add(repo, r.Version)
			}
		}
	}

	out := make(map[string][]string, len(byRepoSet))
	for repo, vs := range byRepoSet {
		out[repo] = sortedKeys(vs)
	}
	return out, nil
}

func (s *Service) pactVersionsByConsumer(ctx context.Context, provider string) (map[string][]string, error) {
	repos, err := s.Q.ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	retired := make(map[string]bool)
	canonBySpelling := make(map[string]string)
	for _, r := range repos {
		st := strings.ToUpper(strings.TrimSpace(r.Status))
		if st == "ABSENT" || st == "UNDECLARED" || st == "ARCHIVED" {
			retired[r.Name] = true
		}
		if r.CatalogID != nil && strings.TrimSpace(*r.CatalogID) != "" {
			if _, exists := canonBySpelling[*r.CatalogID]; !exists || !retired[r.Name] {
				canonBySpelling[*r.CatalogID] = r.Name
			}
		}
	}

	prefix := GroupID + ":"
	suffix := PactInfix + provider
	rows, err := s.Q.ListArtifactsNamedWithSuffix(ctx, store.ListArtifactsNamedWithSuffixParams{
		Ecosystem: version.EcosystemMaven,
		Suffix:    suffix,
	})
	if err != nil {
		return nil, err
	}
	byConsumerSet := make(map[string]map[string]bool)
	for _, row := range rows {
		if !strings.HasPrefix(row.Name, prefix) || !version.IsCalver(row.Version) {
			continue
		}
		consumer := row.Name[len(prefix) : len(row.Name)-len(suffix)]
		if consumer == "" || retired[consumer] {
			continue
		}
		if row.Repository != nil {
			owner := *row.Repository
			if c, ok := canonBySpelling[owner]; ok {
				owner = c
			}
			if retired[owner] {
				continue
			}
		}
		if byConsumerSet[consumer] == nil {
			byConsumerSet[consumer] = make(map[string]bool)
		}
		byConsumerSet[consumer][row.Version] = true
	}
	out := make(map[string][]string, len(byConsumerSet))
	for c, vs := range byConsumerSet {
		list := sortedKeys(vs)
		sort.Slice(list, func(i, j int) bool {
			return version.CompareCalver(list[i], list[j]) < 0
		})
		out[c] = list
	}
	return out, nil
}

func (s *Service) storedReleasePactProviders(ctx context.Context, repo string) map[string][]string {
	out := make(map[string][]string)
	rows, err := s.Q.ListReleasePactProviders(ctx, repo)
	if err != nil {
		return out
	}
	for _, r := range rows {
		var list []string
		_ = json.Unmarshal([]byte(r.Providers), &list)
		out[r.Version] = list
	}
	return out
}

func (s *Service) stillDeclared(ctx context.Context, consumer, ver, provider string, stored map[string][]string) bool {
	if known, ok := stored[ver]; ok {
		return sliceContains(known, provider)
	}
	if s.GitHost == nil {
		return true
	}
	repoRow, err := s.Q.GetRepository(ctx, consumer)
	if errors.Is(err, pgx.ErrNoRows) || err != nil || repoRow.Project == nil || strings.TrimSpace(*repoRow.Project) == "" {
		return true
	}
	project, err := s.Q.GitProject(ctx, *repoRow.Project)
	if err != nil {
		return true
	}
	blob := s.GitHost.ReadBlob(ctx, project, consumer, "refs/tags/"+ver, ".config/qits/release.yml")
	var providers []string
	switch {
	case blob.Found:
		parsed := manifest.ParseReleasePacts(blob.Content)
		if parsed.Problem != "" {
			return true
		}
		providers = parsed.Providers
	case blob.Absent:
		providers = []string{}
	default:
		return true
	}
	if raw, err := json.Marshal(providers); err == nil {
		_ = s.Q.UpsertReleasePactProviders(ctx, store.UpsertReleasePactProvidersParams{
			ID:         uuid.NewString(),
			Repository: consumer,
			Version:    ver,
			Providers:  string(raw),
			ReadAt:     s.now(),
		})
	}
	stored[ver] = providers
	return sliceContains(providers, provider)
}

func (s *Service) readJar(ctx context.Context, pact DeployedPactDTO, provider string) jarResult {
	coord := fmt.Sprintf("%s:%s:%s", pact.GroupID, pact.ArtifactID, pact.PactVersion)
	s.mu.Lock()
	if s.jarCache != nil {
		if cached, ok := s.jarCache[coord]; ok {
			s.mu.Unlock()
			return cached
		}
	}
	s.mu.Unlock()

	if s.Jars == nil {
		return jarResult{reason: "no maven jar fetcher configured"}
	}
	dl := s.Jars.DownloadJar(ctx, pact.GroupID, pact.ArtifactID, pact.PactVersion)
	var res jarResult
	switch {
	case dl.NotFound:
		res = jarResult{url: dl.URL, reason: "no such jar in the registry"}
	case !dl.OK:
		res = jarResult{url: dl.URL, reason: dl.Failure}
	default:
		inter, tr, err := parsePactJar(dl.Body, provider)
		if err != nil {
			res = jarResult{url: dl.URL, reason: "not a readable pact jar: " + err.Error()}
		} else if inter == nil {
			res = jarResult{url: dl.URL, reason: "the jar holds no " + PactDir + "*_" + provider + ".json"}
		} else {
			res = jarResult{read: true, interactions: inter, traced: tr, url: dl.URL}
		}
	}
	if res.read {
		s.mu.Lock()
		if s.jarCache == nil {
			s.jarCache = make(map[string]jarResult)
		}
		if _, exists := s.jarCache[coord]; !exists {
			if len(s.jarOrder) >= MaxJarCacheSize {
				evict := s.jarOrder[0]
				s.jarOrder = s.jarOrder[1:]
				delete(s.jarCache, evict)
			}
			s.jarOrder = append(s.jarOrder, coord)
		}
		s.jarCache[coord] = res
		s.mu.Unlock()
	}
	return res
}

func (s *Service) readGoldenMasterIndex(ctx context.Context, provider string, released []store.ListArtifactsNamedWithSuffixRow) gmIndex {
	spellings, _ := s.Q.ListRepositorySpellings(ctx, provider)
	if len(spellings) == 0 {
		spellings = []string{provider}
	}
	spellSet := make(map[string]bool, len(spellings))
	for _, sp := range spellings {
		spellSet[sp] = true
	}
	prefix := GroupID + ":"
	var newest *store.ListArtifactsNamedWithSuffixRow
	for i := range released {
		r := &released[i]
		if !strings.HasPrefix(r.Name, prefix) || len(r.Name) <= len(prefix)+len(GoldenMastersSuffix) {
			continue
		}
		if r.Repository == nil || !spellSet[*r.Repository] {
			continue
		}
		if newest == nil || r.OccurredAt.After(newest.OccurredAt) ||
			(r.OccurredAt.Equal(newest.OccurredAt) && (version.CompareCalver(r.Version, newest.Version) > 0 ||
				(version.CompareCalver(r.Version, newest.Version) == 0 && r.Name > newest.Name))) {
			newest = r
		}
	}
	if newest == nil {
		return gmIndex{}
	}
	artID := newest.Name[len(prefix):]
	coord := prefix + artID + ":" + newest.Version

	s.mu.Lock()
	if s.indexCache != nil {
		if cached, ok := s.indexCache[coord]; ok {
			s.mu.Unlock()
			return cached
		}
	}
	s.mu.Unlock()

	if s.Jars == nil {
		return gmIndex{coordinate: coord, reason: fmt.Sprintf("the golden masters %s could not be read: no jar fetcher configured", coord)}
	}
	dl := s.Jars.DownloadJar(ctx, GroupID, artID, newest.Version)
	var idx gmIndex
	switch {
	case dl.NotFound:
		idx = gmIndex{coordinate: coord, reason: fmt.Sprintf("the golden masters %s could not be read: no such jar in the registry", coord)}
	case !dl.OK:
		idx = gmIndex{coordinate: coord, reason: fmt.Sprintf("the golden masters %s could not be read: %s", coord, dl.Failure)}
	default:
		parsed, err := parseGoldenMasterIndex(coord, dl.Body)
		if err != nil {
			idx = gmIndex{coordinate: coord, reason: fmt.Sprintf("the golden masters %s could not be read: not a readable golden-masters jar: %s", coord, err.Error())}
		} else {
			idx = parsed
		}
	}
	if idx.isRead() {
		s.mu.Lock()
		if s.indexCache == nil {
			s.indexCache = make(map[string]gmIndex)
		}
		if _, exists := s.indexCache[coord]; !exists {
			if len(s.indexOrder) >= MaxIndexCacheSize {
				evict := s.indexOrder[0]
				s.indexOrder = s.indexOrder[1:]
				delete(s.indexCache, evict)
			}
			s.indexOrder = append(s.indexOrder, coord)
		}
		s.indexCache[coord] = idx
		s.mu.Unlock()
	}
	return idx
}

func parsePactJar(jarBytes []byte, provider string) ([]InteractionDTO, []tracedInteraction, error) {
	if len(jarBytes) == 0 {
		return nil, nil, errors.New("the body is empty")
	}
	zr, err := zip.NewReader(bytes.NewReader(jarBytes), int64(len(jarBytes)))
	if err != nil {
		return nil, nil, errors.New("the body is not a zip")
	}
	suffix := "_" + provider + ".json"
	type pactFile struct {
		name string
		data []byte
	}
	var files []pactFile
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || !strings.HasPrefix(f.Name, PactDir) || strings.Contains(f.Name[len(PactDir):], "/") || !strings.HasSuffix(f.Name, suffix) {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, nil, err
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			return nil, nil, err
		}
		files = append(files, pactFile{name: f.Name, data: data})
	}
	if len(files) == 0 {
		return nil, nil, nil
	}
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })

	var interactions []InteractionDTO
	var traced []tracedInteraction
	seenInter := make(map[string]bool)
	seenTraced := make(map[string]bool)

	for _, pf := range files {
		var doc map[string]any
		if err := json.Unmarshal(pf.data, &doc); err != nil {
			return nil, nil, err
		}
		rawInters, _ := doc["interactions"].([]any)
		for _, rawI := range rawInters {
			im, ok := rawI.(map[string]any)
			if !ok {
				continue
			}
			req, _ := im["request"].(map[string]any)
			method := strVal(req["method"])
			path := strVal(req["path"])
			if method == "" || path == "" {
				continue
			}
			method = strings.ToUpper(method)
			refs := mapAt(im, "comments", "references")
			opID := optStr(mapAt(refs, "qits-call")["operationId"])

			var states []ProviderStateDTO
			if rawStates, ok := im["providerStates"].([]any); ok {
				for _, rs := range rawStates {
					sm, ok := rs.(map[string]any)
					if !ok {
						continue
					}
					params := make(map[string]string)
					if pm, ok := sm["params"].(map[string]any); ok {
						for pk, pv := range pm {
							switch v := pv.(type) {
							case string:
								params[pk] = v
							default:
								if b, err := json.Marshal(v); err == nil {
									params[pk] = string(b)
								}
							}
						}
					}
					states = append(states, ProviderStateDTO{
						Name:   optStr(sm["name"]),
						Params: params,
					})
				}
			}
			if states == nil {
				states = []ProviderStateDTO{}
			}
			dto := InteractionDTO{
				Method:         method,
				Path:           path,
				OperationID:    opID,
				ProviderStates: states,
			}
			dtoKey, _ := json.Marshal(dto)
			if !seenInter[string(dtoKey)] {
				seenInter[string(dtoKey)] = true
				interactions = append(interactions, dto)
			}

			var trig *trigger
			if tm, ok := refs["qits-trigger"].(map[string]any); ok {
				trig = &trigger{
					kind:        strVal(tm["kind"]),
					app:         strVal(tm["app"]),
					interaction: strVal(tm["interaction"]),
					route:       strVal(tm["route"]),
					operationID: strVal(tm["operationId"]),
					event:       strVal(tm["event"]),
				}
			}
			via := optStr(mapAt(refs, "qits-via")["repository"])
			// Key on the via repository's value, not its pointer: identical
			// interactions reached through the same repository are one entry.
			viaKey := ""
			if via != nil {
				viaKey = *via
			}
			tKey := string(dtoKey) + "|" + fmt.Sprintf("%+v|%s", trig, viaKey)
			if !seenTraced[tKey] {
				seenTraced[tKey] = true
				traced = append(traced, tracedInteraction{interaction: dto, trigger: trig, via: via})
			}
		}
	}
	if interactions == nil {
		interactions = []InteractionDTO{}
	}
	return interactions, traced, nil
}

func parseGoldenMasterIndex(coord string, jarBytes []byte) (gmIndex, error) {
	if len(jarBytes) == 0 {
		return gmIndex{}, errors.New("the body is empty")
	}
	zr, err := zip.NewReader(bytes.NewReader(jarBytes), int64(len(jarBytes)))
	if err != nil {
		return gmIndex{}, errors.New("the body is not a zip")
	}
	var rawIndex []byte
	for _, f := range zr.File {
		if !f.FileInfo().IsDir() && f.Name == GoldenMastersIndexPath {
			rc, err := f.Open()
			if err != nil {
				return gmIndex{}, err
			}
			rawIndex, err = io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				return gmIndex{}, err
			}
			break
		}
	}
	if rawIndex == nil {
		return gmIndex{coordinate: coord, reason: fmt.Sprintf("the golden masters %s could not be read: the jar holds no %s", coord, GoldenMastersIndexPath)}, nil
	}
	var doc struct {
		PublishesRecorded bool `json:"publishesRecorded"`
		States            []struct {
			Name       string `json:"name"`
			Operations []struct {
				OperationID string   `json:"operationId"`
				Publishes   []string `json:"publishes"`
			} `json:"operations"`
		} `json:"states"`
	}
	if err := json.Unmarshal(rawIndex, &doc); err != nil {
		return gmIndex{}, err
	}
	ops := make(map[string]map[string][]string)
	for _, st := range doc.States {
		name := strings.TrimSpace(st.Name)
		if name == "" {
			continue
		}
		if ops[name] == nil {
			ops[name] = make(map[string][]string)
		}
		for _, op := range st.Operations {
			opID := strings.TrimSpace(op.OperationID)
			if opID == "" {
				continue
			}
			evSet := make(map[string]bool)
			for _, ev := range ops[name][opID] {
				evSet[ev] = true
			}
			for _, ev := range op.Publishes {
				if strings.TrimSpace(ev) != "" {
					evSet[ev] = true
				}
			}
			ops[name][opID] = sortedKeys(evSet)
		}
	}
	return gmIndex{
		coordinate:        coord,
		publishesRecorded: doc.PublishesRecorded,
		operations:        ops,
	}, nil
}

func floorCalver(sortedAsc []string, target string) string {
	low, high, best := 0, len(sortedAsc)-1, -1
	for low <= high {
		mid := (low + high) / 2
		if version.CompareCalver(sortedAsc[mid], target) <= 0 {
			best = mid
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	if best < 0 {
		return ""
	}
	return sortedAsc[best]
}

func parseTriggerEventName(raw string) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 || fields[0] == "*" {
		return ""
	}
	return fields[0]
}

func mapAt(m map[string]any, keys ...string) map[string]any {
	cur := m
	for _, k := range keys {
		if cur == nil {
			return nil
		}
		next, _ := cur[k].(map[string]any)
		cur = next
	}
	return cur
}

func strVal(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func optStr(v any) *string {
	s := strVal(v)
	if s == "" {
		return nil
	}
	return &s
}

func cmpOptStr(a, b *string) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	default:
		return strings.Compare(*a, *b)
	}
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sliceContains(slice []string, want string) bool {
	for _, s := range slice {
		if s == want {
			return true
		}
	}
	return false
}
