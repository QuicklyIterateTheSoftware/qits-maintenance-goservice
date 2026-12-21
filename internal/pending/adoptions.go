package pending

import (
	"context"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// AdoptionQueries is the slice of *store.Queries the estate-wide pact
// adoption assembly reads.
type AdoptionQueries interface {
	ListAllPactEdges(ctx context.Context) ([]store.ListAllPactEdgesRow, error)
	ListExistingPactSiblingRepos(ctx context.Context) ([]store.ListExistingPactSiblingReposRow, error)
	ListLatestByKeys(ctx context.Context, keys []string) ([]store.MtLatest, error)
}

// EstateAdoptions assembles every provider's owed first-pin pact adoptions
// across the estate (qits-4333): the pact edges name each provider's
// consumers, the existing sibling pact pins decide whether a provider adopts
// at all and into which manifest, and the latest rows of the adopted
// coordinates are returned for the caller to merge into its latest index.
// Inventory's pending counts and the bump dispatcher's candidates both build
// on it, so what one shows as owed the other dispatches.
func EstateAdoptions(ctx context.Context, q AdoptionQueries) (map[string][]Pin, map[string]Latest, error) {
	adoptionsByRepo := make(map[string][]Pin)
	latest := make(map[string]Latest)
	pactEdges, err := q.ListAllPactEdges(ctx)
	if err != nil {
		return nil, nil, err
	}
	if len(pactEdges) == 0 {
		return adoptionsByRepo, latest, nil
	}
	consumersByProvider := make(map[string][]string)
	for _, e := range pactEdges {
		consumersByProvider[e.ProviderRepository] = append(consumersByProvider[e.ProviderRepository], e.ConsumerRepository)
	}
	siblingRows, err := q.ListExistingPactSiblingRepos(ctx)
	if err != nil {
		return nil, nil, err
	}
	siblingsByRepo := make(map[string][]Pin)
	for _, sr := range siblingRows {
		siblingsByRepo[sr.Repository] = append(siblingsByRepo[sr.Repository], Pin{
			Repository:   sr.Repository,
			ManifestPath: sr.ManifestPath,
			Ecosystem:    version.EcosystemMaven,
			Name:         sr.Name,
			Kind:         KindInternal,
		})
	}
	var adoptionKeys []string
	for prov, consumers := range consumersByProvider {
		adopts := PactAdoptions(prov, siblingsByRepo[prov], consumers)
		if len(adopts) > 0 {
			adoptionsByRepo[prov] = adopts
			for _, a := range adopts {
				adoptionKeys = append(adoptionKeys, Key(a.Ecosystem, a.Name))
			}
		}
	}
	if len(adoptionKeys) == 0 {
		return adoptionsByRepo, latest, nil
	}
	latRows, err := q.ListLatestByKeys(ctx, adoptionKeys)
	if err != nil {
		return nil, nil, err
	}
	for _, lr := range latRows {
		latest[Key(lr.Ecosystem, lr.Name)] = Latest{
			Ecosystem: lr.Ecosystem,
			Name:      lr.Name,
			Latest:    derefString(lr.Latest),
			SourceURL: derefString(lr.SourceUrl),
			Error:     derefString(lr.Error),
		}
	}
	return adoptionsByRepo, latest, nil
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
