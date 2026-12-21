package peers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
)

const metadata = `<metadata><versioning><versions><version>2026.1.1</version><version>2026.2.1</version></versions></versioning></metadata>`

func TestPublishedListsTheRegistryAndCachesSuccessOnly(t *testing.T) {
	var calls atomic.Int32
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/eu/wohlben/qits/lib/maven-metadata.xml" {
			http.NotFound(w, r)
			return
		}
		if fail.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(metadata))
	}))
	t.Cleanup(srv.Close)
	c := &Client{HTTP: srv.Client(), Cfg: config.Config{MavenRegistryURL: srv.URL}}

	fail.Store(true)
	got := c.Published(context.Background()).Lookup("maven", "INTERNAL", "eu.wohlben.qits:lib")
	if got.OK || got.Error != "maven metadata HTTP 502" {
		t.Fatalf("failed lookup = %+v", got)
	}
	fail.Store(false)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := c.Published(context.Background()).Lookup("maven", "INTERNAL", "eu.wohlben.qits:lib")
			if !got.OK || !reflect.DeepEqual(got.Versions, []string{"2026.1.1", "2026.2.1"}) {
				t.Errorf("lookup = %+v", got)
			}
		}()
	}
	wg.Wait()
	before := calls.Load()
	if before < 2 {
		t.Fatalf("calls = %d, the failure must not have been cached", before)
	}
	c.Published(context.Background()).Lookup("maven", "INTERNAL", "eu.wohlben.qits:lib")
	if calls.Load() != before {
		t.Fatalf("a cached answer asked the registry again")
	}
}

func TestPublishedCacheExpires(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	cache := newPublishedCache(PublishedTTL, func() time.Time { return now })
	n := 0
	list := func() ([]string, error) { n++; return []string{"1"}, nil }
	cache.lookup("maven", "INTERNAL", "g:a", list)
	now = now.Add(PublishedTTL - time.Second)
	cache.lookup("maven", "INTERNAL", "g:a", list)
	cache.lookup("maven", "EXTERNAL", "g:a", list) // another key
	if n != 2 {
		t.Fatalf("listed %d times within the TTL, want 2", n)
	}
	now = now.Add(time.Second)
	cache.lookup("maven", "INTERNAL", "g:a", list)
	if n != 3 {
		t.Fatalf("listed %d times, want the expired entry asked again", n)
	}
}
