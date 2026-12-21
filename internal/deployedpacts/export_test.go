package deployedpacts

import (
	"context"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// Test-only bridges to unexported parsing and cache helpers for the external
// deployedpacts_test package (which needs testkit, and testkit imports this package).

type ParsedInteraction struct {
	Interaction InteractionDTO
	TriggerKind string
	TriggerApp  string
	Interact    string
	Route       string
	OperationID string
	Event       string
	HasTrigger  bool
	Via         *string
}

func ParsePactJar(jar []byte, provider string) ([]InteractionDTO, []ParsedInteraction, error) {
	inter, traced, err := parsePactJar(jar, provider)
	var out []ParsedInteraction
	for _, tr := range traced {
		p := ParsedInteraction{Interaction: tr.interaction, Via: tr.via}
		if tr.trigger != nil {
			p.HasTrigger = true
			p.TriggerKind = tr.trigger.kind
			p.TriggerApp = tr.trigger.app
			p.Interact = tr.trigger.interaction
			p.Route = tr.trigger.route
			p.OperationID = tr.trigger.operationID
			p.Event = tr.trigger.event
		}
		out = append(out, p)
	}
	return inter, out, err
}

type GMIndex struct {
	Coordinate        string
	PublishesRecorded bool
	Operations        map[string]map[string][]string
	Reason            string
	Read              bool
}

func toGM(idx gmIndex) GMIndex {
	return GMIndex{
		Coordinate:        idx.coordinate,
		PublishesRecorded: idx.publishesRecorded,
		Operations:        idx.operations,
		Reason:            idx.reason,
		Read:              idx.isRead(),
	}
}

func ParseGoldenMasterIndex(coord string, jar []byte) (GMIndex, error) {
	idx, err := parseGoldenMasterIndex(coord, jar)
	return toGM(idx), err
}

func (s *Service) ReadGoldenMasterIndex(ctx context.Context, provider string, released []store.ListArtifactsNamedWithSuffixRow) GMIndex {
	return toGM(s.readGoldenMasterIndex(ctx, provider, released))
}

// ReadJar reports (read, reason, url) for one pact coordinate.
func (s *Service) ReadJar(ctx context.Context, pact DeployedPactDTO, provider string) (bool, string, string) {
	r := s.readJar(ctx, pact, provider)
	return r.read, r.reason, r.url
}

func (s *Service) CacheSizes() (jars, jarOrder, indexes, indexOrder int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.jarCache), len(s.jarOrder), len(s.indexCache), len(s.indexOrder)
}

func (s *Service) Now() time.Time { return s.now() }

var (
	FloorCalver           = floorCalver
	ParseTriggerEventName = parseTriggerEventName
	MapAt                 = mapAt
	StrVal                = strVal
	OptStr                = optStr
	CmpOptStr             = cmpOptStr
	SortedKeys            = sortedKeys
	SliceContains         = sliceContains
)
