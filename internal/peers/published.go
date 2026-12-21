package peers

import (
	"context"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
)

// PublishedTTL is how long one successful registry listing of a coordinate is
// reused: an inventory read evaluates every pin of every repository, and
// asking the registry for each on every request would be one call per pin.
const PublishedTTL = 60 * time.Second

// Published returns the registry's published versions, bound to ctx, for
// pending.Resolve's shared-property and pact-adoption checks (qits-4318).
// Successful listings are cached on the client for PublishedTTL; a failure
// answers OK:false with its error and is asked again next time.
func (c *Client) Published(ctx context.Context) pending.PublishedVersions {
	return boundPublished{ctx: ctx, c: c}
}

type boundPublished struct {
	ctx context.Context
	c   *Client
}

func (b boundPublished) Lookup(ecosystem, kind, name string) pending.PublishedLookup {
	return b.c.publishedCache().lookup(ecosystem, kind, name, func() ([]string, error) {
		vers, _, err := b.c.listRegistryVersions(b.ctx, ecosystem, kind, name)
		return vers, err
	})
}

func (c *Client) publishedCache() *publishedCache {
	c.publishedOnce.Do(func() {
		if c.published == nil {
			c.published = newPublishedCache(PublishedTTL, time.Now)
		}
	})
	return c.published
}

type publishedKey struct{ ecosystem, kind, name string }

type publishedEntry struct {
	versions []string
	at       time.Time
}

// publishedCache keeps successful listings by (ecosystem, kind, name) for ttl;
// safe for concurrent use.
type publishedCache struct {
	ttl   time.Duration
	clock func() time.Time

	mu      sync.Mutex
	entries map[publishedKey]publishedEntry
}

func newPublishedCache(ttl time.Duration, clock func() time.Time) *publishedCache {
	return &publishedCache{ttl: ttl, clock: clock, entries: make(map[publishedKey]publishedEntry)}
}

func (p *publishedCache) lookup(ecosystem, kind, name string, list func() ([]string, error)) pending.PublishedLookup {
	key := publishedKey{strings.ToLower(ecosystem), strings.ToUpper(kind), name}
	now := p.clock()
	p.mu.Lock()
	if e, ok := p.entries[key]; ok && now.Sub(e.at) < p.ttl {
		p.mu.Unlock()
		return pending.PublishedLookup{OK: true, Versions: append([]string(nil), e.versions...)}
	}
	p.mu.Unlock()

	vers, err := list()
	if err != nil {
		return pending.PublishedLookup{OK: false, Error: err.Error()}
	}
	p.mu.Lock()
	p.entries[key] = publishedEntry{versions: append([]string(nil), vers...), at: now}
	// Drop what has expired so the map does not grow with every coordinate
	// ever asked about.
	for k, e := range p.entries {
		if now.Sub(e.at) >= p.ttl {
			delete(p.entries, k)
		}
	}
	p.mu.Unlock()
	return pending.PublishedLookup{OK: true, Versions: vers}
}
