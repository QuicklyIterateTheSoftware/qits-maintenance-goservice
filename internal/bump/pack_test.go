package bump_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

type fakeBuildMemory struct {
	reading bump.BuildMemoryReading
	calls   int
}

func (f *fakeBuildMemory) ReadBuildMemory(context.Context) bump.BuildMemoryReading {
	f.calls++
	return f.reading
}

func TestPackBumpsLargestFirstBFD(t *testing.T) {
	t.Run("packs largest-first with best-fit decreasing across nodes", func(t *testing.T) {
		candidates := []bump.Candidate{
			cand("small", false),
			cand("medium", false),
			cand("large", false),
			cand("tiny", false),
		}
		mem := map[string]int{
			"small":  2500,
			"medium": 4000,
			"large":  6000,
			"tiny":   1500,
		}
		// Nodes have 7000 MB and 8000 MB free (beginMB = 2048):
		// 1. large (6000) -> best fit is 7000 (leaves 1000, < 2048)
		// 2. medium (4000) -> fits on 8000 (leaves 4000)
		// 3. small (2500) -> fits on 4000 (leaves 1500, < 2048)
		// 4. tiny (1500) -> needs max(1500, 2048)=2048, neither 1000 nor 1500 fits!
		res := bump.PackBumps(candidates, nil, []int{7000, 8000}, 2048, func(c bump.Candidate) int { return mem[c.Repository] })
		if got, want := pickNames(res.Picks), []string{"large", "medium", "small"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("picks = %v, want %v", got, want)
		}
		if res.Picks[0].MemoryMB != 6000 || res.Picks[1].MemoryMB != 4000 || res.Picks[2].MemoryMB != 2500 {
			t.Fatalf("pick memories = %+v", res.Picks)
		}
		if !reflect.DeepEqual(res.Remaining, []int{1000, 1500}) {
			t.Fatalf("remaining = %v, want [1000 1500]", res.Remaining)
		}
	})

	t.Run("enforces beginMB floor while deducting actual needMB", func(t *testing.T) {
		candidates := []bump.Candidate{cand("a", false), cand("b", false), cand("c", false)}
		// Node has 3500 MB, beginMB = 2048, each candidate needs 1024 MB:
		// 1. a (1024): 3500 >= 2048 -> fits, rem = 2476
		// 2. b (1024): 2476 >= 2048 -> fits, rem = 1452
		// 3. c (1024): 1452 < 2048 -> does not fit
		res := bump.PackBumps(candidates, nil, []int{3500}, 2048, func(bump.Candidate) int { return 1024 })
		if got, want := pickNames(res.Picks), []string{"a", "b"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("picks = %v, want %v", got, want)
		}
		if !reflect.DeepEqual(res.Remaining, []int{1452}) {
			t.Fatalf("remaining = %v, want [1452]", res.Remaining)
		}
	})

	t.Run("preserves candidate order on equal memory", func(t *testing.T) {
		candidates := []bump.Candidate{cand("first", false), cand("second", false), cand("third", false)}
		res := bump.PackBumps(candidates, nil, []int{8000}, 2048, func(bump.Candidate) int { return 4000 })
		if got, want := pickNames(res.Picks), []string{"first", "second"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("picks = %v, want %v", got, want)
		}
	})

	t.Run("fragmented memory across nodes does not pack oversized candidate", func(t *testing.T) {
		candidates := []bump.Candidate{cand("big", false)}
		res := bump.PackBumps(candidates, nil, []int{3000, 3000}, 2048, func(bump.Candidate) int { return 4500 })
		if len(res.Picks) != 0 || res.ReadyCount != 1 || res.SmallestFitNeed != 4500 {
			t.Fatalf("res = %+v", res)
		}
	})

	t.Run("respects upstream-first dependency blocking and at most one cycle break", func(t *testing.T) {
		candidates := []bump.Candidate{
			cand("downstream", false, "upstream-lib"),
			cand("upstream", false),
			cand("cyc-a", false, "cyc-b-lib"),
			cand("cyc-b", false, "cyc-a-lib"),
		}
		producers := map[string]string{
			"maven upstream-lib": "upstream",
			"maven cyc-a-lib":    "cyc-a",
			"maven cyc-b-lib":    "cyc-b",
		}
		mem := map[string]int{"downstream": 8000, "upstream": 2500, "cyc-a": 3000, "cyc-b": 3000}
		res := bump.PackBumps(candidates, producers, []int{6000}, 2048, func(c bump.Candidate) int { return mem[c.Repository] })
		if got, want := pickNames(res.Picks), []string{"upstream", "cyc-a"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("picks = %v, want %v", got, want)
		}
		if res.Picks[0].CycleBroken || !res.Picks[1].CycleBroken || res.Picks[1].MemoryMB != 3000 {
			t.Fatalf("picks = %+v", res.Picks)
		}
	})
}

func TestDispatcherPacksByHistoricalBuildMemory(t *testing.T) {
	t.Run("packs multiple bumps on one node using unclamped freeMb largest-first", func(t *testing.T) {
		e := newEstate(t)
		e.owes("small", catalog("cat-small"))
		e.owes("big", catalog("cat-big"))
		e.owes("medium", catalog("cat-medium"))
		e.owes("unknown", catalog("cat-unknown")) // falls back to typicalMb (4000)

		now := noon
		// A 12-CPU node has Fits: 1 (clamped by beginAtOnce) but 12000 MB free.
		room := fixedRoom{
			Readable:  true,
			TypicalMB: 4000,
			BeginMB:   2048,
			Targets: []bump.TargetInfo{{
				Name: "ws-proof", TakesRequests: true, AtMost: 3, Fits: 1, Running: 0, FreeMB: 12000,
			}},
		}
		bm := &fakeBuildMemory{reading: bump.BuildMemoryReading{
			Readable:  true,
			TypicalMB: 4000,
			ByRepoID: map[string]int{
				"cat-small":  2048,
				"cat-medium": 3072,
				"cat-big":    5120,
			},
		}}
		d := newDispatcher(e, nil, room, &now)
		d.BuildMemory = bm

		s := standing(t, d)
		// Largest-first: big (5120) -> rem 6880; unknown (4000) -> rem 2880; medium (3072) does not fit; small (2048) -> rem 832.
		if s.Outcome != "DISPATCH" {
			t.Fatalf("outcome = %s %q, want DISPATCH", s.Outcome, s.Summary)
		}
		if s.FreeMb == nil || *s.FreeMb != 12000 {
			t.Fatalf("freeMb = %v, want 12000", deref(s.FreeMb))
		}
		var gotRepos []string
		var gotMB []int32
		for _, p := range s.Picks {
			gotRepos = append(gotRepos, p.Repository)
			gotMB = append(gotMB, p.MemoryMb)
		}
		if !reflect.DeepEqual(gotRepos, []string{"big", "unknown", "small"}) {
			t.Fatalf("picks = %v, want [big unknown small]", gotRepos)
		}
		if !reflect.DeepEqual(gotMB, []int32{5120, 4000, 2048}) {
			t.Fatalf("pick memoryMb = %v, want [5120 4000 2048]", gotMB)
		}
		if !strings.Contains(s.Summary, "the next 3 bumps are big (5120 MB), unknown (4000 MB), small (2048 MB) (12000 MB free across 1 node(s))") {
			t.Fatalf("summary = %q", s.Summary)
		}

		// Build memory is cached for 2 minutes; ClearCaches forces a refresh.
		standing(t, d)
		if bm.calls != 1 {
			t.Fatalf("build memory calls = %d, want 1 (cached)", bm.calls)
		}
		now = noon.Add(3 * time.Minute)
		standing(t, d)
		if bm.calls != 2 {
			t.Fatalf("build memory calls after TTL = %d, want 2", bm.calls)
		}
		d.ClearCaches()
		standing(t, d)
		if bm.calls != 3 {
			t.Fatalf("build memory calls after ClearCaches = %d, want 3", bm.calls)
		}
	})

	t.Run("unplaced bump deducts its repo memory via BFD before packing new bumps", func(t *testing.T) {
		e := newEstate(t)
		e.owes("waiting", catalog("cat-waiting"))
		e.owes("heavy", catalog("cat-heavy"))
		e.owes("light", catalog("cat-light"))
		e.memo(store.UpsertReleaseRequestMemoParams{RequestID: "unplaced-1", Repository: "waiting", Opened: true, Purpose: ptr("MAIN_ONLY")})

		rel := &scripted{listings: map[string]bump.RequestListing{
			"cat-waiting": {Readable: true, Requests: []bump.ListedRequest{{ID: "unplaced-1", Open: true, Placed: false}}},
		}}
		// Two nodes: [6000, 8000]. Unplaced "waiting" needs 5000 -> BFD puts it on 6000 (leaves 1000).
		// Remaining: [1000, 8000] (totalFreeMB = 9000 across 2 nodes).
		// "heavy" needs 6000 -> fits on 8000 (leaves 2000, < beginMB 2048).
		// "light" needs 2500 -> does not fit on 1000 or 2000.
		room := fixedRoom{
			Readable:  true,
			TypicalMB: 4000,
			BeginMB:   2048,
			Targets: []bump.TargetInfo{
				{Name: "n1", TakesRequests: true, AtMost: 2, Fits: 1, FreeMB: 6000},
				{Name: "n2", TakesRequests: true, AtMost: 2, Fits: 2, FreeMB: 8000},
			},
		}
		bm := &fakeBuildMemory{reading: bump.BuildMemoryReading{
			Readable:  true,
			TypicalMB: 4000,
			ByRepoID: map[string]int{
				"cat-waiting": 5000,
				"cat-heavy":   6000,
				"cat-light":   2500,
			},
		}}
		now := noon
		d := newDispatcher(e, rel, room, &now)
		d.BuildMemory = bm

		s := standing(t, d)
		if s.Outcome != "DISPATCH" || len(s.Picks) != 1 || s.Picks[0].Repository != "heavy" || s.Picks[0].MemoryMb != 6000 {
			t.Fatalf("standing = %s %q picks=%+v", s.Outcome, s.Summary, s.Picks)
		}
		if s.FreeMb == nil || *s.FreeMb != 9000 {
			t.Fatalf("freeMb = %v, want 9000", deref(s.FreeMb))
		}
	})

	t.Run("oversized ready bump yields CI_BUSY not WAITING_ON_RELEASES", func(t *testing.T) {
		e := newEstate(t)
		e.owes("huge", catalog("cat-huge"))
		room := fixedRoom{
			Readable:  true,
			TypicalMB: 4000,
			BeginMB:   2048,
			Targets: []bump.TargetInfo{
				{Name: "n1", TakesRequests: true, AtMost: 2, Fits: 1, Running: 1, FreeMB: 3000},
				{Name: "n2", TakesRequests: true, AtMost: 2, Fits: 1, Running: 1, FreeMB: 3000},
			},
		}
		bm := &fakeBuildMemory{reading: bump.BuildMemoryReading{
			Readable:  true,
			TypicalMB: 4000,
			ByRepoID:  map[string]int{"cat-huge": 5000},
		}}
		now := noon
		d := newDispatcher(e, nil, room, &now)
		d.BuildMemory = bm

		s := standing(t, d)
		if s.Outcome != "CI_BUSY" {
			t.Fatalf("outcome = %s %q, want CI_BUSY", s.Outcome, s.Summary)
		}
		if s.FreeMb == nil || *s.FreeMb != 6000 {
			t.Fatalf("freeMb = %v, want 6000", deref(s.FreeMb))
		}
		if !strings.Contains(s.Summary, "6000 MB free across 2 node(s)") || !strings.Contains(s.Summary, "smallest ready bump needs 5000 MB") {
			t.Fatalf("summary = %q", s.Summary)
		}
	})

	t.Run("falls back to room typicalMb when build-memory endpoint fails", func(t *testing.T) {
		e := newEstate(t)
		e.owes("app", catalog("cat-app"))
		room := fixedRoom{
			Readable:  true,
			TypicalMB: 3500,
			BeginMB:   2048,
			Targets:   []bump.TargetInfo{{Name: "n1", TakesRequests: true, AtMost: 2, Fits: 1, FreeMB: 4000}},
		}
		bm := &fakeBuildMemory{reading: bump.BuildMemoryReading{Readable: false, Error: "qits-release answered 503"}}
		now := noon
		d := newDispatcher(e, nil, room, &now)
		d.BuildMemory = bm

		s := standing(t, d)
		if s.Outcome != "DISPATCH" || len(s.Picks) != 1 || s.Picks[0].MemoryMb != 3500 {
			t.Fatalf("standing = %s %q picks=%+v", s.Outcome, s.Summary, s.Picks)
		}
	})
}
