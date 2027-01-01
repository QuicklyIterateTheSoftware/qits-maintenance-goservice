// Package bump implements BumpOrder, QuietHours, and BumpDispatcher
// (GET /maintenance/api/bumps/standing + periodic dispatch tick), using
// PostgreSQL queries for behind pins and strictly TTL-bounded in-memory caches.
package bump

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/apigen"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// --- DTOs matching GET /maintenance/api/bumps/standing verbatim --------------

// The answers, as docs/openapi.yml has them.
type (
	StandingChangeDTO = apigen.StandingChangeDto
	StandingEntryDTO  = apigen.StandingEntryDto
	StandingPickDTO   = apigen.StandingPickDto
	StandingDTO       = apigen.BumpStandingDto
)

// --- External peer interfaces for BumpDispatcher -----------------------------

// TargetInfo is what qits-release says of one node and its release requests, in
// whichever home their containers are (qits-5764, qits-6127).
type TargetInfo struct {
	Name string
	// Reason is why it takes no more now, "" while it does.
	Reason        string
	TakesRequests bool
	// AtMost is about how many it has room for at once, 0 while it takes none
	// however few run; Fits how many more it takes now, Running how many it has,
	// and FreeMB how many MiB remain free for new release requests now.
	AtMost  int
	Fits    int
	Running int
	FreeMB  int
}

// CIRoomReading is qits-release's answer which nodes take release requests.
type CIRoomReading struct {
	Readable  bool
	Error     string
	CIQueued  int
	TypicalMB int
	BeginMB   int
	Targets   []TargetInfo
}

// CIRoomReader asks qits-release for the room.
type CIRoomReader interface {
	ReadCIRoom(ctx context.Context) CIRoomReading
}

// BuildMemoryReading is qits-release's answer of learned historical build-stage
// memory (MiB) per repository, plus the estate-wide typical fallback.
type BuildMemoryReading struct {
	Readable  bool
	Error     string
	TypicalMB int
	ByRepoID  map[string]int
}

// BuildMemoryReader asks qits-release for learned per-repository build memory.
type BuildMemoryReader interface {
	ReadBuildMemory(ctx context.Context) BuildMemoryReading
}

// ListedRequest is one release request returned by qits-release for a repository.
type ListedRequest struct {
	ID       string // the qualified id, qx-rr-5
	State    string
	Open     bool
	InFlight bool
	Placed   bool
	OpenedAt time.Time // zero when it is not known
}

// RequestListing is the response of listing a repository's release requests.
type RequestListing struct {
	Readable bool
	Requests []ListedRequest
}

// RequestOutcome is the result of opening/asking a main-only release request.
type RequestOutcome struct {
	Outcome   string // "REQUESTED", "RETRY", "REFUSED"
	RequestID string // the qualified id, qx-rr-5
	// Placement is qits-release's placement outcome: CREATED, JOINED or PRESENT.
	Placement string
	Message   string
}

// ReleaseClient interacts with qits-release for listing and requesting main-only bumps.
type ReleaseClient interface {
	ListRequests(ctx context.Context, repoID string) RequestListing
	RequestMainOnly(ctx context.Context, repoID, branch string, changes []pending.Change) RequestOutcome
	// AskBump asks for the owed changes on main with no priority: qits-release
	// adds the ask to the repository's open request, whose pre-run writes the
	// bump (qits-4064).
	AskBump(ctx context.Context, repoID, branch string, changes []pending.Change) RequestOutcome
}

// --- BumpOrder ---------------------------------------------------------------

// Candidate is one repository with a bump to make.
type Candidate struct {
	Repository string
	CatalogID  string
	Group      string
	Changes    []pending.Change
	Held       bool
	// NextRelease: only pact states moved and no release request is open. The
	// bump is not owed: it opens no request, and the next request that somebody
	// opens carries it.
	NextRelease bool
	// Unread: it is Held only because qits-release did not answer which requests it has.
	Unread bool
}

// isPactStates tells a package of recorded pact states (golden masters) by its name.
func isPactStates(name string) bool { return strings.HasSuffix(name, "golden-masters") }

// withoutPactStates are the changes that are owed: all but the pact states.
func withoutPactStates(changes []pending.Change) []pending.Change {
	out := make([]pending.Change, 0, len(changes))
	for _, c := range changes {
		if !isPactStates(c.Name) {
			out = append(out, c)
		}
	}
	return out
}

// owedOf are the candidates that are owed a bump.
func owedOf(candidates []Candidate) []Candidate {
	out := make([]Candidate, 0, len(candidates))
	for _, c := range candidates {
		if !c.NextRelease {
			out = append(out, c)
		}
	}
	return out
}

// Pick is a candidate chosen for dispatch.
type Pick struct {
	Candidate   Candidate
	BlockedBy   []string
	CycleBroken bool
	MemoryMB    int
}

// PackResult is what PackBumps selected across available node memory.
type PackResult struct {
	Picks           []Pick
	Remaining       []int
	ReadyCount      int
	HasBreakable    bool
	SmallestFitNeed int
}

// PackBumps packs owed candidates largest-memory first across nodes using
// Best-Fit Decreasing (BFD), respecting upstream-first dependency ordering and
// breaking at most one cycle when room remains (qits-6127). A node fits a
// candidate when rem >= max(needMB, beginMB), deducting needMB from rem.
func PackBumps(candidates []Candidate, producers map[string]string, nodeFreeMB []int, beginMB int, estimateMB func(Candidate) int) PackResult {
	candidates = owedOf(candidates)
	rem := slices.Clone(nodeFreeMB)
	if len(candidates) == 0 {
		return PackResult{Remaining: rem}
	}
	owed := make(map[string]bool, len(candidates))
	held := make(map[string]bool)
	for _, c := range candidates {
		owed[c.Repository] = true
		if c.Held {
			held[c.Repository] = true
		}
	}
	blockers := computeBlockers(candidates, owed, producers)

	var ready, freeBlocked []Candidate
	for _, c := range candidates {
		if c.Held {
			continue
		}
		if len(blockers[c.Repository]) == 0 {
			ready = append(ready, c)
		} else {
			freeBlocked = append(freeBlocked, c)
		}
	}

	est := func(c Candidate) int {
		mb := defaultTypicalMB
		if estimateMB != nil {
			mb = estimateMB(c)
		}
		if mb < 1 {
			return 1
		}
		return mb
	}

	// Largest-memory first; stable sort preserves assess tie-breaking.
	slices.SortStableFunc(ready, func(a, b Candidate) int {
		return est(b) - est(a)
	})

	var picks []Pick
	smallestNeed := 0
	for _, c := range ready {
		need := est(c)
		if smallestNeed == 0 || need < smallestNeed {
			smallestNeed = need
		}
		if idx := bestFitNode(rem, need, beginMB); idx >= 0 {
			rem[idx] -= need
			picks = append(picks, Pick{
				Candidate:   c,
				BlockedBy:   []string{},
				CycleBroken: false,
				MemoryMB:    need,
			})
		}
	}

	hasBreakable := false
	if len(freeBlocked) > 0 {
		if brk, ok := findCycleBreak(candidates, freeBlocked, blockers, held); ok {
			hasBreakable = true
			need := est(brk.Candidate)
			if smallestNeed == 0 || need < smallestNeed {
				smallestNeed = need
			}
			if idx := bestFitNode(rem, need, beginMB); idx >= 0 {
				rem[idx] -= need
				brk.MemoryMB = need
				picks = append(picks, brk)
			}
		}
	}

	return PackResult{
		Picks:           picks,
		Remaining:       rem,
		ReadyCount:      len(ready),
		HasBreakable:    hasBreakable,
		SmallestFitNeed: smallestNeed,
	}
}

// bestFitNode returns the index of the node with the smallest remaining memory
// that satisfies rem >= max(needMB, beginMB), or -1 if none fits.
func bestFitNode(rem []int, needMB, beginMB int) int {
	floor := max(needMB, beginMB)
	best := -1
	for i, r := range rem {
		if r >= floor && (best < 0 || r < rem[best]) {
			best = i
		}
	}
	return best
}

// deductUnplaced virtually places open, unplaced bump requests onto nodeFreeMB
// largest-first using Best-Fit Decreasing. When no single node fits an unplaced
// bump, its memory is deducted from the node with the largest remaining memory,
// clamped to 0.
func deductUnplaced(nodeFreeMB, unplacedMB []int, beginMB int) []int {
	rem := slices.Clone(nodeFreeMB)
	if len(rem) == 0 || len(unplacedMB) == 0 {
		return rem
	}
	sorted := slices.Clone(unplacedMB)
	slices.SortFunc(sorted, func(a, b int) int { return b - a })
	for _, mb := range sorted {
		if mb <= 0 {
			continue
		}
		if idx := bestFitNode(rem, mb, beginMB); idx >= 0 {
			rem[idx] -= mb
			continue
		}
		largest := 0
		for i := 1; i < len(rem); i++ {
			if rem[i] > rem[largest] {
				largest = i
			}
		}
		rem[largest] = max(0, rem[largest]-mb)
	}
	return rem
}

// targetFreeMB returns a node's free MiB for new release requests, supporting
// fallback to Fits * typicalMB only when an older provider omits freeMb.
func targetFreeMB(t TargetInfo, typicalMB int) int {
	if t.TakesRequests && t.FreeMB > 0 {
		return t.FreeMB
	}
	if t.FreeMB == 0 && t.AtMost > 0 && t.Fits > 0 {
		return t.Fits * typicalMB
	}
	return 0
}

// OrderedStanding is one candidate's standing classification (READY, HELD, BLOCKED, CYCLE, NEXT_RELEASE).
type OrderedStanding struct {
	Candidate Candidate
	Reason    string
	BlockedBy []string
}

// NextUpTo selects up to limit candidates (READY first, then at most 1 knot cycle-break).
func NextUpTo(candidates []Candidate, producers map[string]string, limit int) []Pick {
	candidates = owedOf(candidates)
	if limit <= 0 || len(candidates) == 0 {
		return nil
	}
	owed := make(map[string]bool, len(candidates))
	held := make(map[string]bool)
	for _, c := range candidates {
		owed[c.Repository] = true
		if c.Held {
			held[c.Repository] = true
		}
	}
	blockers := computeBlockers(candidates, owed, producers)

	var picks []Pick
	var freeBlocked []Candidate
	for _, c := range candidates {
		if c.Held {
			continue
		}
		if len(blockers[c.Repository]) == 0 {
			if len(picks) < limit {
				picks = append(picks, Pick{Candidate: c, BlockedBy: []string{}, CycleBroken: false})
			}
		} else {
			freeBlocked = append(freeBlocked, c)
		}
	}

	if len(picks) < limit && len(freeBlocked) > 0 {
		// Find a closed knot among free candidates that waits on nothing outside the knot.
		if brk, ok := findCycleBreak(candidates, freeBlocked, blockers, held); ok {
			picks = append(picks, brk)
		}
	}
	return picks
}

// Standing classifies every candidate as READY, HELD, BLOCKED, CYCLE, or NEXT_RELEASE.
func Standing(candidates []Candidate, producers map[string]string) []OrderedStanding {
	owed := make(map[string]bool, len(candidates))
	held := make(map[string]bool)
	for _, c := range owedOf(candidates) {
		owed[c.Repository] = true
		if c.Held {
			held[c.Repository] = true
		}
	}
	blockers := computeBlockers(candidates, owed, producers)
	inClosedKnot, _ := knots(candidates, blockers, held)

	out := make([]OrderedStanding, 0, len(candidates))
	for _, c := range candidates {
		bl := blockers[c.Repository]
		reason := "READY"
		switch {
		case c.NextRelease:
			reason, bl = "NEXT_RELEASE", []string{}
		case c.Held:
			reason = "HELD"
		case len(bl) > 0 && inClosedKnot[c.Repository]:
			reason = "CYCLE"
		case len(bl) > 0:
			reason = "BLOCKED"
		}
		out = append(out, OrderedStanding{
			Candidate: c,
			Reason:    reason,
			BlockedBy: bl,
		})
	}
	return out
}

func computeBlockers(candidates []Candidate, owed map[string]bool, producers map[string]string) map[string][]string {
	out := make(map[string][]string, len(candidates))
	for _, c := range candidates {
		set := make(map[string]bool)
		// Pact states delay nobody: the bump takes the ones published by then.
		for _, ch := range withoutPactStates(c.Changes) {
			pub := producerOf(ch, producers)
			if pub != "" && pub != c.Repository && owed[pub] {
				set[pub] = true
			}
		}
		list := make([]string, 0, len(set))
		for k := range set {
			list = append(list, k)
		}
		sort.Strings(list)
		out[c.Repository] = list
	}
	return out
}

// knots finds the knots among the owed candidates: a free candidate is in a
// knot when it waits, through other owed candidates, on itself, and no held
// candidate is on that ring (a ring through a held one waits on its release).
// members are every candidate on such a ring; breakable are the members that
// wait on nothing outside their ring, so bumping one of them first ignores no
// release but the ring's own. A candidate that merely consumes a knot is on
// no ring, and a member that also waits on another release leaves the break
// to a partner that does not.
func knots(candidates []Candidate, blockers map[string][]string, held map[string]bool) (members, breakable map[string]bool) {
	members, breakable, _ = knotRings(candidates, blockers, held)
	return members, breakable
}

func knotRings(candidates []Candidate, blockers map[string][]string, held map[string]bool) (members, breakable map[string]bool, rings map[string]map[string]bool) {
	reach := make(map[string]map[string]bool, len(candidates))
	for _, c := range candidates {
		seen := make(map[string]bool)
		queue := append([]string(nil), blockers[c.Repository]...)
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if seen[cur] {
				continue
			}
			seen[cur] = true
			queue = append(queue, blockers[cur]...)
		}
		reach[c.Repository] = seen
	}
	members = make(map[string]bool)
	breakable = make(map[string]bool)
	rings = make(map[string]map[string]bool)
	for _, c := range candidates {
		x := c.Repository
		if c.Held || !reach[x][x] {
			continue
		}
		ring := make(map[string]bool)
		heldOnRing := false
		for y := range reach[x] {
			if reach[y][x] {
				ring[y] = true
				heldOnRing = heldOnRing || held[y]
			}
		}
		if heldOnRing {
			continue
		}
		members[x] = true
		rings[x] = ring
		inside := true
		for _, b := range blockers[x] {
			inside = inside && ring[b]
		}
		breakable[x] = inside
	}
	return members, breakable, rings
}

func findCycleBreak(candidates, freeBlocked []Candidate, blockers map[string][]string, held map[string]bool) (Pick, bool) {
	// The knot is judged against every candidate: a free candidate that waits
	// on a READY one is merely blocked, not part of a knot.
	_, breakable := knots(candidates, blockers, held)
	var best *Candidate
	for i := range freeBlocked {
		c := &freeBlocked[i]
		if !breakable[c.Repository] {
			continue
		}
		if best == nil || len(blockers[c.Repository]) < len(blockers[best.Repository]) {
			best = c
		}
	}
	if best == nil {
		return Pick{}, false
	}
	return Pick{
		Candidate:   *best,
		BlockedBy:   blockers[best.Repository],
		CycleBroken: true,
	}, true
}

// --- QuietHours --------------------------------------------------------------

// CoversQuietHours reports whether instant falls in a quiet window like "22:00-06:00".
func CoversQuietHours(spec, tzName string, now time.Time) bool {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return false
	}
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		loc = time.UTC
	}
	local := now.In(loc)
	curMin := local.Hour()*60 + local.Minute()
	for _, part := range strings.Split(spec, ",") {
		p := strings.TrimSpace(part)
		dash := strings.IndexByte(p, '-')
		if dash <= 0 {
			continue
		}
		start, ok1 := parseHHMM(p[:dash])
		end, ok2 := parseHHMM(p[dash+1:])
		if !ok1 || !ok2 {
			continue
		}
		if start <= end {
			if curMin >= start && curMin < end {
				return true
			}
		} else {
			if curMin >= start || curMin < end {
				return true
			}
		}
	}
	return false
}

func parseHHMM(s string) (int, bool) {
	parts := strings.SplitN(strings.TrimSpace(s), ":", 2)
	if len(parts) != 2 {
		return 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

// --- Dispatcher --------------------------------------------------------------

type seenListing struct {
	listing RequestListing
	at      time.Time
}

type seenBuildMemory struct {
	reading BuildMemoryReading
	at      time.Time
	set     bool
}

const (
	buildMemoryTTL   = 2 * time.Minute
	defaultTypicalMB = 4000
	defaultBeginMB   = 2048
)

// Dispatcher implements GET /maintenance/api/bumps/standing and the periodic bump tick.
// All in-memory maps (listings, refused) are strictly TTL-evicted so memory stays tiny.
type Dispatcher struct {
	Q           *store.Queries
	Cfg         config.Config
	CIRoom      CIRoomReader
	BuildMemory BuildMemoryReader
	Releases    ReleaseClient
	Clock       func() time.Time
	Log         *slog.Logger
	// Main reads a repository's main head before a request opens (qits-3995).
	// Nil skips the check.
	Main MainReader
	// Rescan asks for a scan of a repository whose main moved past the commit
	// its pins were read at.
	Rescan Rescanner
	// Published reads the registries' published versions for shared Maven
	// properties and pact adoptions (qits-4318). Nil makes no lookups: each
	// property reader then moves on its own.
	Published PublishedSource
	// Projects turns a project's name into its slug.
	Projects ProjectReader
	// Issues is told when bumps stand still (qits-5844). Nil files none.
	Issues Issues

	mu           sync.Mutex
	listings     map[string]seenListing
	refused      map[string]refusal
	rescanned    map[string]rescan
	buildMem     seenBuildMemory
	buildMemWarn time.Time

	still standstill // only Tick touches it
}

// refusal is when qits-release refused a repository's bump. why is what it said to
// a request of its own, empty for an ask onto an open one.
type refusal struct {
	at  time.Time
	why cause
}

// PublishedSource binds the registries' published-version listing to a
// context (peers.Client.Published).
type PublishedSource interface {
	Published(ctx context.Context) pending.PublishedVersions
}

// MainReader reads a branch's head commit from the git host.
type MainReader interface {
	HeadSha(ctx context.Context, project, repo, branch string) (string, error)
}

// Rescanner requests a scan (scan.Service.Request).
type Rescanner interface {
	Request(ctx context.Context, scope, repository, trigger string) (string, error)
}

// rescan is the main head a rescan was last asked for, and when.
type rescan struct {
	head string
	at   time.Time
}

// RescanAgain is how long one rescan of one main head stands before it is
// asked for again: a scan can fail.
const RescanAgain = 10 * time.Minute

// Opening is how long after its opening a release request still takes new
// pact states alone. Later they would only start its build over (qits-5536).
const Opening = 2 * time.Minute

// mainOnlyMemoHold is how long a finalized or closed MAIN_ONLY memo with no
// open or in-flight request still holds the same owed bump while waiting for
// main to be rescanned. Past this, a missed scan stops hiding the bump (qits-5886).
const mainOnlyMemoHold = 24 * time.Hour

func (d *Dispatcher) now() time.Time {
	if d.Clock != nil {
		return d.Clock().UTC()
	}
	return time.Now().UTC()
}

// ClearCaches forgets in-memory refusal, build-memory, and release-listing caches (for tests).
func (d *Dispatcher) ClearCaches() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.listings = nil
	d.refused = nil
	d.buildMem = seenBuildMemory{}
	d.buildMemWarn = time.Time{}
}

// Standing computes GET /maintenance/api/bumps/standing without mutating DB state.
func (d *Dispatcher) Standing(ctx context.Context) (StandingDTO, error) {
	now := d.now()
	candidates, refusedList, owedSince, err := d.assess(ctx, now, false)
	if err != nil {
		return StandingDTO{}, err
	}
	producers, err := d.producers(ctx)
	if err != nil {
		return StandingDTO{}, err
	}
	dec := d.explain(ctx, now, candidates, producers)

	ordered := Standing(candidates, producers)
	standingEntries := make([]StandingEntryDTO, 0, len(ordered))
	for _, entry := range ordered {
		chs := make([]StandingChangeDTO, 0, len(entry.Candidate.Changes))
		for _, ch := range entry.Candidate.Changes {
			chs = append(chs, StandingChangeDTO{
				Ecosystem: ch.Ecosystem,
				Name:      ch.Name,
				From:      ch.From,
				To:        ch.To,
			})
		}
		standingEntries = append(standingEntries, StandingEntryDTO{
			Repository: entry.Candidate.Repository,
			Reason:     entry.Reason,
			BlockedBy:  entry.BlockedBy,
			Changes:    chs,
			OwedSince:  owedSince[entry.Candidate.Repository],
		})
	}

	picks := make([]StandingPickDTO, 0, len(dec.picks))
	for _, p := range dec.picks {
		picks = append(picks, StandingPickDTO{
			Repository:  p.Candidate.Repository,
			CycleBroken: p.CycleBroken,
			BlockedBy:   p.BlockedBy,
			MemoryMb:    int32(p.MemoryMB),
		})
	}
	heldCount := 0
	for _, c := range candidates {
		if c.Held {
			heldCount++
		}
	}
	if refusedList == nil {
		refusedList = []string{}
	}
	return StandingDTO{
		Outcome:  dec.outcome,
		Summary:  dec.summary,
		Capacity: int32Of(dec.capacity),
		Free:     int32Of(dec.free),
		FreeMb:   int32Of(dec.freeMB),
		CiQueued: int32Of(dec.ciQueued),
		Owed:     int32(len(owedOf(candidates))),
		Held:     int32(heldCount),
		Picks:    picks,
		Standing: standingEntries,
		Refused:  refusedList,
	}, nil
}

func int32Of(n *int) *int32 {
	if n == nil {
		return nil
	}
	v := int32(*n)
	return &v
}

// Tick evaluates standing, updates owed_since stamps, and opens main-only release requests for picks.
func (d *Dispatcher) Tick(ctx context.Context) ([]string, error) {
	now := d.now()
	candidates, refused, owedSince, err := d.assess(ctx, now, true)
	if err != nil {
		return nil, err
	}
	producers, err := d.producers(ctx)
	if err != nil {
		return nil, err
	}
	if d.Releases != nil && d.Cfg.BumpEnabled && d.Cfg.BumpInternalAuto {
		d.inline(ctx, now, candidates)
	}
	dec := d.explain(ctx, now, candidates, producers)
	if d.Releases == nil {
		return nil, nil
	}
	opened, failed := d.open(ctx, now, dec.picks)
	d.sayWhy(dec, len(opened) > 0, failed)
	d.watchStandstill(ctx, now, watched{
		candidates: candidates, producers: producers, refused: refused, owedSince: owedSince, dec: dec, failed: failed,
	})
	return opened, nil
}

// open opens a main-only release request for each pick, and answers why the others were not opened, by repository.
func (d *Dispatcher) open(ctx context.Context, now time.Time, picks []Pick) (opened []string, failed map[string]cause) {
	failed = map[string]cause{}
	for _, p := range picks {
		row, err := d.Q.GetRepository(ctx, p.Candidate.Repository)
		if err != nil {
			failed[p.Candidate.Repository] = cause{text: "it could not be read from the database", detail: err.Error()}
			continue
		}
		if row.CatalogID == nil || strings.TrimSpace(*row.CatalogID) == "" {
			failed[p.Candidate.Repository] = cause{text: "its id in qits-githost is not known"}
			continue
		}
		branch := "main"
		if row.MainBranch != nil && strings.TrimSpace(*row.MainBranch) != "" {
			branch = strings.TrimSpace(*row.MainBranch)
		}
		if stale := d.pinsBehindMain(ctx, row, branch, now); stale.text != "" {
			failed[p.Candidate.Repository] = stale
			continue
		}
		res := d.Releases.RequestMainOnly(ctx, *row.CatalogID, branch, p.Candidate.Changes)
		switch res.Outcome {
		case "REQUESTED":
			rawChanges, _ := json.Marshal(p.Candidate.Changes)
			chStr := string(rawChanges)
			purpose := "MAIN_ONLY"
			_ = d.Q.UpsertReleaseRequestMemo(ctx, store.UpsertReleaseRequestMemoParams{
				RequestID:  res.RequestID,
				Repository: p.Candidate.Repository,
				Opened:     true,
				Purpose:    &purpose,
				Branch:     &branch,
				Changes:    &chStr,
				OpenedAt:   &now,
				UpdatedAt:  now,
			})
			_ = d.Q.SetRepositoryOwedSince(ctx, store.SetRepositoryOwedSinceParams{Name: p.Candidate.Repository, OwedSince: nil})
			_ = d.Q.SetRepositoryReofferOwedAt(ctx, store.SetRepositoryReofferOwedAtParams{Name: p.Candidate.Repository, ReofferOwedAt: nil})
			_ = d.Q.SetRepositoryBumpStuckSince(ctx, store.SetRepositoryBumpStuckSinceParams{Name: p.Candidate.Repository, BumpStuckSince: nil})
			d.invalidateListing(*row.CatalogID)
			opened = append(opened, res.RequestID)
			if d.Log != nil {
				d.Log.Info("opened main-only bump release request",
					"repository", p.Candidate.Repository,
					"requestId", res.RequestID,
					"changes", len(p.Candidate.Changes))
			}
		case "RETRY":
			// Retry on next tick.
			failed[p.Candidate.Repository] = cause{text: "qits-release did not take its request", detail: res.Message}
		default:
			why := cause{text: "qits-release refused its request", detail: res.Message, certain: true}
			failed[p.Candidate.Repository] = why
			d.markRefused(p.Candidate.Repository, why, now)
		}
	}
	return opened, failed
}

// pinsBehindMain says why a repository's pins cannot be trusted to name a
// bump main still lacks, or nothing when they can (qits-3995, Java
// BumpDispatcher.pinsBehindMain). The pending set is computed from the pins
// the last scan read at head_sha; when main has moved since, main may already
// pin every version the set names, and the request's bump would write
// nothing. So main's head is read first, and a request opens only when it is
// the commit the pins were read at. Otherwise the repository is scanned
// again, once per head per RescanAgain, and the next tick decides on what
// main pins now. An unreadable main opens nothing either.
func (d *Dispatcher) pinsBehindMain(ctx context.Context, row store.MtRepository, branch string, now time.Time) cause {
	if d.Main == nil {
		return cause{}
	}
	project := ""
	if row.Project != nil {
		var err error
		if project, err = d.Q.GitProject(ctx, *row.Project); err != nil {
			return cause{text: "its main branch could not be read", detail: err.Error()}
		}
	}
	head, err := d.Main.HeadSha(ctx, project, row.Name, branch)
	head = strings.TrimSpace(head)
	if err != nil || head == "" {
		why := "no head"
		if err != nil {
			why = err.Error()
		}
		return cause{text: "its main branch could not be read", detail: why}
	}
	scanned := ""
	if row.HeadSha != nil {
		scanned = strings.TrimSpace(*row.HeadSha)
	}
	d.mu.Lock()
	if head == scanned {
		delete(d.rescanned, row.Name)
		d.mu.Unlock()
		return cause{}
	}
	for k, v := range d.rescanned {
		if now.Sub(v.at) >= RescanAgain {
			delete(d.rescanned, k)
		}
	}
	last, asked := d.rescanned[row.Name]
	again := !asked || last.head != head
	if again {
		if d.rescanned == nil {
			d.rescanned = make(map[string]rescan)
		}
		d.rescanned[row.Name] = rescan{head: head, at: now}
	}
	d.mu.Unlock()
	if again && d.Rescan != nil {
		if _, err := d.Rescan.Request(ctx, "INTERNAL", row.Name, "EVENT"); err != nil {
			d.mu.Lock()
			delete(d.rescanned, row.Name)
			d.mu.Unlock()
			if d.Log != nil {
				d.Log.Warn("could not request a rescan of a repository whose main moved",
					"repository", row.Name, "err", err)
			}
		}
	}
	return cause{text: "its main branch moved and is not scanned yet", detail: "at " + head + ", scanned at " + scanned}
}

// inline asks qits-release to carry the owed bump in a repository's OPEN
// request (qits-4064). Such a repository is held, so no main-only request
// opens for it; this ask is what puts the bump into the open request's
// pre-run, as Java's dependency-bump automation did at every fold until
// qits-3381/qits-3382 moved it to qits-release. A release in flight is not
// asked: its tag is cut. The ask is remembered on the request, so the same
// list is asked once; a newer list (an upstream released) is asked again,
// and qits-release runs the bump again with it. Pact states alone are asked
// for only while the request opens, and once: they would start it over. No CI room is needed, as no
// request opens.
func (d *Dispatcher) inline(ctx context.Context, now time.Time, candidates []Candidate) {
	for _, c := range candidates {
		if !c.Held {
			continue
		}
		row, err := d.Q.GetRepository(ctx, c.Repository)
		if err != nil || row.CatalogID == nil || strings.TrimSpace(*row.CatalogID) == "" {
			continue
		}
		listing := d.cachedListing(ctx, *row.CatalogID, now)
		if !listing.Readable {
			continue
		}
		var open *ListedRequest
		for i, r := range listing.Requests {
			if r.Open {
				open = &listing.Requests[i]
				break
			}
		}
		if open == nil {
			continue
		}
		if len(withoutPactStates(c.Changes)) == 0 && !open.OpenedAt.IsZero() && now.Sub(open.OpenedAt) > Opening {
			continue
		}
		// A memo from before qits-4926 has the request's UUID as its key and is
		// not found, so its request is asked once more.
		memo, err := d.Q.GetReleaseRequestMemo(ctx, open.ID)
		known := err == nil
		if known && memo.Changes != nil && sameOwed(*memo.Changes, c.Changes) {
			continue
		}
		branch := "main"
		if row.MainBranch != nil && strings.TrimSpace(*row.MainBranch) != "" {
			branch = strings.TrimSpace(*row.MainBranch)
		}
		res := d.Releases.AskBump(ctx, *row.CatalogID, branch, c.Changes)
		switch res.Outcome {
		case "REQUESTED":
		case "RETRY":
			continue
		default:
			d.markRefused(c.Repository, cause{}, now)
			if d.Log != nil {
				d.Log.Warn("qits-release refused the bump ask for an open request",
					"repository", c.Repository, "requestId", open.ID, "message", res.Message)
			}
			continue
		}
		rawChanges, _ := json.Marshal(c.Changes)
		chStr := string(rawChanges)
		id := res.RequestID
		if id == "" {
			id = open.ID
		}
		params := store.UpsertReleaseRequestMemoParams{
			RequestID: id, Repository: c.Repository, Branch: &branch, Changes: &chStr, UpdatedAt: now,
		}
		switch {
		case res.Placement == "CREATED":
			// The open request ended in between, so the ask opened a new one:
			// it is a main-only request like the dispatcher's own.
			purpose := "MAIN_ONLY"
			params.Opened, params.Purpose, params.OpenedAt = true, &purpose, &now
		case id == open.ID && known:
			params.Opened, params.Purpose, params.OpenedAt = memo.Opened, memo.Purpose, memo.OpenedAt
			params.Branch = memo.Branch
			params.UpstreamRestarts, params.UpstreamRestartedAt = memo.UpstreamRestarts, memo.UpstreamRestartedAt
			params.WithdrawnAt, params.WithdrawnReason = memo.WithdrawnAt, memo.WithdrawnReason
		default:
			purpose := "INLINE"
			params.Purpose = &purpose
		}
		_ = d.Q.UpsertReleaseRequestMemo(ctx, params)
		d.invalidateListing(*row.CatalogID)
		if d.Log != nil {
			d.Log.Info("asked qits-release to carry an owed bump in the open release request",
				"repository", c.Repository, "requestId", id, "placement", res.Placement, "changes", len(c.Changes))
		}
	}
}

type decision struct {
	outcome  string
	summary  string
	capacity *int
	free     *int
	freeMB   *int
	ciQueued *int
	picks    []Pick
	// why is the summary in plain words, for the issue; onPurpose, that somebody asked for it.
	why       cause
	onPurpose bool
	// key changes when the reason does, and not with its figures.
	key string
}

func (d *Dispatcher) explain(ctx context.Context, now time.Time, candidates []Candidate, producers map[string]string) decision {
	candidates = owedOf(candidates)
	if !d.Cfg.BumpEnabled {
		return decision{outcome: "DISABLED", summary: "qits.maintenance.bump.enabled is false"}
	}
	if !d.Cfg.BumpInternalAuto {
		return decision{outcome: "DISABLED", summary: "qits.maintenance.bump.internal.auto is false"}
	}
	if len(candidates) == 0 {
		return decision{outcome: "NOTHING_OWED", summary: "nothing is owed a bump"}
	}
	if CoversQuietHours(d.Cfg.BumpQuietHours, d.Cfg.TimeZone, now) {
		return decision{
			outcome: "QUIET_HOURS",
			summary: fmt.Sprintf("%d bump(s) are owed, and this hour is quiet (qits.maintenance.bump.dispatch.quiet-hours=%s)",
				len(candidates), d.Cfg.BumpQuietHours),
			why: cause{text: "these are quiet hours", detail: d.Cfg.BumpQuietHours}, onPurpose: true,
		}
	}
	if d.CIRoom == nil {
		return decision{outcome: "CI_UNREADABLE", summary: "qits-release is not configured, which counts as busy",
			why: cause{text: "the address of qits-release is not configured"}}
	}
	room := d.CIRoom.ReadCIRoom(ctx)
	if !room.Readable {
		q := room.CIQueued
		return decision{outcome: "CI_UNREADABLE", summary: room.Error + ", which counts as busy", ciQueued: &q,
			why: cause{text: "qits-release does not say which nodes have room", detail: room.Error},
			// What follows a colon is the detail of the error, which can differ each time.
			key: strings.SplitN(room.Error, ": ", 2)[0]}
	}

	bm := d.cachedBuildMemory(ctx, now)
	typicalMB := defaultTypicalMB
	if bm.Readable && bm.TypicalMB > 0 {
		typicalMB = bm.TypicalMB
	} else if room.TypicalMB > 0 {
		typicalMB = room.TypicalMB
	}
	beginMB := room.BeginMB
	if beginMB <= 0 {
		beginMB = defaultBeginMB
	}

	capacity, running := 0, 0
	var closed, closedWords []string
	maintained, others := 0, 0 // of the closed nodes that offer room for releases
	var nodeFree []int
	for _, t := range room.Targets {
		if t.AtMost <= 0 {
			closed = append(closed, t.Name+": "+t.Reason)
			closedWords = append(closedWords, t.Name+" "+closedInWords(t.Reason))
			switch t.Reason {
			case reasonMaintenance:
				maintained++
			case reasonNotOffered:
			default:
				others++
			}
			continue
		}
		capacity += t.AtMost
		running += t.Running
		if f := targetFreeMB(t, typicalMB); f > 0 {
			nodeFree = append(nodeFree, f)
		}
	}
	ciQ := room.CIQueued
	if capacity == 0 {
		z := 0
		return decision{
			outcome:  "NO_NODES",
			summary:  noNodeTakes(closed) + "; nothing may be dispatched",
			capacity: &z, free: &z, freeMB: &z, ciQueued: &ciQ,
			why:       noNodeInWords(closedWords),
			onPurpose: maintained > 0 && others == 0,
			key:       strings.Join(slices.Sorted(slices.Values(closed)), ", "),
		}
	}

	estimate := func(c Candidate) int {
		if bm.Readable && c.CatalogID != "" {
			if mb := bm.ByRepoID[c.CatalogID]; mb > 0 {
				return mb
			}
		}
		return typicalMB
	}

	unplacedMB := d.unplacedBumpMemories(ctx, now, candidates, estimate)
	nodeRem := deductUnplaced(nodeFree, unplacedMB, beginMB)
	totalFreeMB, freeNodes, freeEquiv := 0, 0, 0
	for _, rem := range nodeRem {
		if rem > 0 {
			totalFreeMB += rem
			freeNodes++
			freeEquiv += rem / typicalMB
		}
	}
	capCopy := capacity
	freeMBCopy := totalFreeMB
	if totalFreeMB == 0 {
		z := 0
		return decision{
			outcome: "CI_BUSY",
			summary: fmt.Sprintf("no release memory is free for a bump: 0 MB free across nodes (%d running), and %d unplaced bump request(s) wait for a node",
				running, len(unplacedMB)),
			capacity: &capCopy, free: &z, freeMB: &freeMBCopy, ciQueued: &ciQ,
			why: cause{text: "no node has a place free for them", detail: fmt.Sprintf("releases running: %d", running)},
		}
	}

	pack := PackBumps(candidates, producers, nodeRem, beginMB, estimate)
	freeCount := max(freeEquiv, len(pack.Picks))
	if len(pack.Picks) == 0 {
		if pack.ReadyCount == 0 && !pack.HasBreakable {
			return decision{
				outcome:  "WAITING_ON_RELEASES",
				summary:  fmt.Sprintf("all %d owed bump(s) wait, directly or through another owed bump, on a release already on its way", len(candidates)),
				capacity: &capCopy, free: &freeCount, freeMB: &freeMBCopy, ciQueued: &ciQ,
			}
		}
		z := 0
		needDesc := fmt.Sprintf("smallest ready bump needs %d MB", pack.SmallestFitNeed)
		if minStart := max(pack.SmallestFitNeed, beginMB); minStart > pack.SmallestFitNeed {
			needDesc = fmt.Sprintf("smallest ready bump needs %d MB (%d MB required to start)", pack.SmallestFitNeed, minStart)
		}
		return decision{
			outcome: "CI_BUSY",
			summary: fmt.Sprintf("no node has enough free memory for a bump: %d MB free across %d node(s) (%d running), %d unplaced bump request(s) wait for a node, %s",
				totalFreeMB, freeNodes, running, len(unplacedMB), needDesc),
			capacity: &capCopy, free: &z, freeMB: &freeMBCopy, ciQueued: &ciQ,
			why: cause{
				text:   "no node has enough memory free for them",
				detail: fmt.Sprintf("%d MB free, smallest ready needs %d MB, releases running: %d", totalFreeMB, pack.SmallestFitNeed, running),
			},
		}
	}
	var names []string
	for _, p := range pack.Picks {
		if p.CycleBroken {
			names = append(names, fmt.Sprintf("%s (%d MB, breaking a cycle, it waits on %s)", p.Candidate.Repository, p.MemoryMB, strings.Join(p.BlockedBy, ", ")))
		} else {
			names = append(names, fmt.Sprintf("%s (%d MB)", p.Candidate.Repository, p.MemoryMB))
		}
	}
	verb := "the next bump is "
	if len(pack.Picks) > 1 {
		verb = fmt.Sprintf("the next %d bumps are ", len(pack.Picks))
	}
	return decision{
		outcome:  "DISPATCH",
		summary:  fmt.Sprintf("%s%s (%d MB free across %d node(s))", verb, strings.Join(names, ", "), totalFreeMB, freeNodes),
		capacity: &capCopy, free: &freeCount, freeMB: &freeMBCopy, ciQueued: &ciQ, picks: pack.Picks,
	}
}

// noNodeTakes says why no node takes a release request, however few run.
func noNodeTakes(closed []string) string {
	if len(closed) == 0 {
		return "no node takes a release request: qits-release knows none"
	}
	return "no node takes a release request (" + strings.Join(closed, ", ") + ")"
}

// Room answers whether another automation may open a release request now
// under the rules the bump dispatch applies to its own (qits-3831): not in
// the quiet hours, qits-release readable, and at least one release node with
// free memory. When there is no room it says why.
func (d *Dispatcher) Room(ctx context.Context) (bool, string) {
	now := d.now()
	if CoversQuietHours(d.Cfg.BumpQuietHours, d.Cfg.TimeZone, now) {
		return false, fmt.Sprintf("this hour is quiet (qits.maintenance.bump.dispatch.quiet-hours=%s)", d.Cfg.BumpQuietHours)
	}
	if d.CIRoom == nil {
		return false, "qits-release is not configured, which counts as busy"
	}
	room := d.CIRoom.ReadCIRoom(ctx)
	if !room.Readable {
		return false, room.Error + ", which counts as busy"
	}
	typicalMB := room.TypicalMB
	if typicalMB <= 0 {
		typicalMB = defaultTypicalMB
	}
	for _, t := range room.Targets {
		if targetFreeMB(t, typicalMB) > 0 {
			return true, ""
		}
	}
	return false, "no release room is free"
}

func (d *Dispatcher) assess(ctx context.Context, now time.Time, recordStamps bool) ([]Candidate, []string, map[string]*time.Time, error) {
	repos, err := d.Q.ListRepositories(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	behindRows, err := d.Q.ListActionableBehindPins(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	propertyRows, err := d.Q.ListActionablePropertyPins(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	allGroups, err := d.Q.ListAllGroups(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	var published pending.PublishedVersions
	if d.Published != nil {
		published = d.Published.Published(ctx)
	}
	lastDispRows, _ := d.Q.ListLastDispatchedByRepository(ctx)
	lastDisp := make(map[string]time.Time, len(lastDispRows))
	for _, r := range lastDispRows {
		lastDisp[r.Repository] = r.LastStartedAt
	}

	groupsByRepo := make(map[string][]pending.Group)
	for _, g := range allGroups {
		kind := ""
		if g.Kind != nil {
			kind = *g.Kind
		}
		groupsByRepo[g.Repository] = append(groupsByRepo[g.Repository], pending.Group{
			Name:     g.Name,
			Ordinal:  int(g.Ordinal),
			Patterns: pending.ParsePatterns(g.Patterns),
			Source:   g.Source,
			Kind:     kind,
		})
	}
	behindByRepo := make(map[string][]pending.Pin)
	latestIndex := make(map[string]pending.Latest)
	for _, r := range behindRows {
		if !strings.EqualFold(r.Kind, pending.KindInternal) {
			continue
		}
		behindByRepo[r.Repository] = append(behindByRepo[r.Repository], pending.Pin{
			Repository:   r.Repository,
			ManifestPath: r.ManifestPath,
			Ecosystem:    r.Ecosystem,
			Name:         r.Name,
			Version:      r.Version,
			Kind:         r.Kind,
			Location:     r.Location,
		})
		lat, src := "", ""
		if r.Latest != nil {
			lat = *r.Latest
		}
		if r.SourceUrl != nil {
			src = *r.SourceUrl
		}
		latestIndex[pending.Key(r.Ecosystem, r.Name)] = pending.Latest{
			Ecosystem: r.Ecosystem, Name: r.Name, Latest: lat, SourceURL: src,
		}
	}
	// Owed first-pin pact adoptions, assembled exactly as inventory counts
	// them (qits-4333): a provider owing only adoptions is a candidate too.
	// They are INTERNAL, and pending.Of drops any without a published latest.
	adoptionsByRepo, adoptionLatest, err := pending.EstateAdoptions(ctx, d.Q)
	if err != nil {
		return nil, nil, nil, err
	}
	for k, l := range adoptionLatest {
		latestIndex[k] = l
	}
	for prov, adopts := range adoptionsByRepo {
		behindByRepo[prov] = append(behindByRepo[prov], adopts...)
	}
	// A shared property moves only to a version every reader of it has
	// published, so a repository with a behind property reader also gets its
	// up-to-date readers of it (they have no latest row here, so they are
	// never behind on their own).
	readersByRepo := make(map[string][]pending.Pin)
	for _, r := range propertyRows {
		if !strings.EqualFold(r.Kind, pending.KindInternal) {
			continue
		}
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

	type assessedRow struct {
		repo      store.MtRepository
		candidate Candidate
		owedSince *time.Time
	}
	var rows []assessedRow
	var refusedList []string
	owedSinceMap := make(map[string]*time.Time)

	for _, repo := range repos {
		st := strings.ToUpper(strings.TrimSpace(repo.Status))
		// CONFIG_ERROR: maintenance.yml could not be read, so its holds and
		// ignore list cannot be trusted and no bump is dispatched.
		if st == "ABSENT" || st == "UNDECLARED" || st == "ARCHIVED" || st == "CONFIG_ERROR" || !repo.DependencyBumps {
			continue
		}
		pins := behindByRepo[repo.Name]
		if len(pins) == 0 {
			if recordStamps {
				if repo.OwedSince != nil {
					_ = d.Q.SetRepositoryOwedSince(ctx, store.SetRepositoryOwedSinceParams{Name: repo.Name, OwedSince: nil})
				}
				if repo.BumpStuckSince != nil {
					_ = d.Q.SetRepositoryBumpStuckSince(ctx, store.SetRepositoryBumpStuckSinceParams{Name: repo.Name, BumpStuckSince: nil})
				}
			}
			continue
		}
		// A held dependency and a shared property with no common newer
		// published version are not dispatched; if that is every change, the
		// repository has nothing to dispatch.
		pins = pending.WithPropertyReaders(pins, readersByRepo[repo.Name])
		pend := pending.Of(pins, latestIndex, groupsByRepo[repo.Name], pending.HoldsFromJSON(repo.Holds), published)
		var changes []pending.Change
		groupName := "dependencies"
		for _, p := range pend {
			changes = append(changes, p.Change)
			groupName = p.Group
		}
		if len(changes) == 0 {
			if recordStamps && repo.BumpStuckSince != nil {
				_ = d.Q.SetRepositoryBumpStuckSince(ctx, store.SetRepositoryBumpStuckSinceParams{Name: repo.Name, BumpStuckSince: nil})
			}
			continue
		}
		if d.isRefused(repo.Name, now) {
			refusedList = append(refusedList, repo.Name)
			if repo.OwedSince != nil {
				u := repo.OwedSince.UTC()
				owedSinceMap[repo.Name] = &u
			}
			continue
		}
		var isHeld, unread, nextRelease bool
		if len(withoutPactStates(changes)) == 0 {
			isHeld = d.hasOpenRequest(ctx, repo, now)
			nextRelease = !isHeld
		} else {
			isHeld, unread = d.isHeld(ctx, repo, changes, now)
		}
		osPtr := repo.OwedSince
		if nextRelease {
			if recordStamps {
				if osPtr != nil {
					_ = d.Q.SetRepositoryOwedSince(ctx, store.SetRepositoryOwedSinceParams{Name: repo.Name, OwedSince: nil})
				}
				if repo.BumpStuckSince != nil {
					_ = d.Q.SetRepositoryBumpStuckSince(ctx, store.SetRepositoryBumpStuckSinceParams{Name: repo.Name, BumpStuckSince: nil})
				}
			}
			osPtr = nil
		}
		if recordStamps && isHeld && !unread && repo.BumpStuckSince != nil {
			_ = d.Q.SetRepositoryBumpStuckSince(ctx, store.SetRepositoryBumpStuckSinceParams{Name: repo.Name, BumpStuckSince: nil})
		}
		if recordStamps && (!isHeld || unread) && !nextRelease && osPtr == nil {
			t := now
			osPtr = &t
			_ = d.Q.SetRepositoryOwedSince(ctx, store.SetRepositoryOwedSinceParams{Name: repo.Name, OwedSince: osPtr})
		}
		if osPtr != nil {
			u := osPtr.UTC()
			owedSinceMap[repo.Name] = &u
		}
		catID := ""
		if repo.CatalogID != nil {
			catID = strings.TrimSpace(*repo.CatalogID)
		}
		rows = append(rows, assessedRow{
			repo:      repo,
			candidate: Candidate{Repository: repo.Name, CatalogID: catID, Group: groupName, Changes: changes, Held: isHeld, NextRelease: nextRelease, Unread: unread},
			owedSince: owedSinceMap[repo.Name],
		})
	}

	// Nothing sets reoffer_owed_at since qits-3382 retired its writers (Java's
	// StrandedBumpReoffer and UpstreamReplan); the ordering and the hold below
	// still honour a hand-set mark (qits-4317).
	// Sort: reoffer_owed_at set first, then owed_since ASC (nil last), then lastDispatched ASC, then name ASC.
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		aReoffer := a.repo.ReofferOwedAt != nil
		bReoffer := b.repo.ReofferOwedAt != nil
		if aReoffer != bReoffer {
			return aReoffer
		}
		if a.owedSince != nil && b.owedSince != nil {
			if !a.owedSince.Equal(*b.owedSince) {
				return a.owedSince.Before(*b.owedSince)
			}
		} else if a.owedSince != nil || b.owedSince != nil {
			return a.owedSince != nil
		}
		la, lb := lastDisp[a.repo.Name], lastDisp[b.repo.Name]
		if !la.Equal(lb) {
			return la.Before(lb)
		}
		return a.repo.Name < b.repo.Name
	})

	candidates := make([]Candidate, len(rows))
	for i, r := range rows {
		candidates[i] = r.candidate
	}
	sort.Strings(refusedList)
	return candidates, refusedList, owedSinceMap, nil
}

// hasOpenRequest tells whether a release request that can still take a bump is open.
func (d *Dispatcher) hasOpenRequest(ctx context.Context, repo store.MtRepository, now time.Time) bool {
	if repo.CatalogID == nil || strings.TrimSpace(*repo.CatalogID) == "" {
		return false
	}
	for _, r := range d.cachedListing(ctx, *repo.CatalogID, now).Requests {
		if r.Open {
			return true
		}
	}
	return false
}

// isHeld tells whether no request of its own opens for the repository now; unread, that this is
// only because qits-release did not answer.
func (d *Dispatcher) isHeld(ctx context.Context, repo store.MtRepository, changes []pending.Change, now time.Time) (held, unread bool) {
	if repo.CatalogID == nil || strings.TrimSpace(*repo.CatalogID) == "" {
		return false, false
	}
	listing := d.cachedListing(ctx, *repo.CatalogID, now)
	if !listing.Readable {
		return true, true
	}
	for _, r := range listing.Requests {
		if r.Open || r.InFlight {
			return true, false
		}
	}
	if repo.ReofferOwedAt != nil { // only ever hand-set since qits-3382
		return false, false
	}
	newest, err := d.Q.GetNewestOpenedReleaseRequest(ctx, store.GetNewestOpenedReleaseRequestParams{
		Repository: repo.Name,
		Purpose:    ptrStr("MAIN_ONLY"),
	})
	if errors.Is(err, pgx.ErrNoRows) || err != nil {
		return false, false
	}
	if newest.Changes == nil || !sameOwed(*newest.Changes, changes) {
		return false, false
	}
	if newest.WithdrawnAt != nil {
		// Only qits-release's empty-fold withdrawal holds, and only for the
		// nothing-found hold; a person's withdrawal (any other reason) frees
		// the repository at once (Java BumpDispatcher.held, qits-4317).
		if newest.WithdrawnReason == nil || !FoundNothing(*newest.WithdrawnReason) {
			return false, false
		}
		hold := d.Cfg.BumpNothingFoundHold
		if hold <= 0 {
			hold = 6 * time.Hour
		}
		return now.Sub(*newest.WithdrawnAt) < hold, false
	}
	// A finalized MAIN_ONLY request normally triggers a main scan that clears
	// or changes the owed pins. Stop holding after mainOnlyMemoHold so a missed
	// scan does not hide a bump forever (qits-5886).
	since := newest.UpdatedAt
	if newest.OpenedAt != nil {
		since = *newest.OpenedAt
	}
	return now.Sub(since) < mainOnlyMemoHold, false
}

// AddsNothing is what qits-release's empty-fold withdrawal says
// (EmptyFoldDetail): the fold added nothing to main, so the bump found
// nothing to write.
const AddsNothing = "adds nothing to main"

// FoundNothing tells an empty-fold withdrawal from any other.
func FoundNothing(detail string) bool {
	return strings.Contains(detail, AddsNothing)
}

func (d *Dispatcher) cachedBuildMemory(ctx context.Context, now time.Time) BuildMemoryReading {
	if d.BuildMemory == nil {
		return BuildMemoryReading{}
	}
	d.mu.Lock()
	if d.buildMem.set && now.Sub(d.buildMem.at) < buildMemoryTTL {
		r := d.buildMem.reading
		d.mu.Unlock()
		return r
	}
	d.mu.Unlock()

	reading := d.BuildMemory.ReadBuildMemory(ctx)
	if !reading.Readable {
		d.mu.Lock()
		warn := d.buildMemWarn.IsZero() || now.Sub(d.buildMemWarn) >= buildMemoryTTL
		if warn {
			d.buildMemWarn = now
		}
		d.mu.Unlock()
		if warn && d.Log != nil {
			d.Log.Warn("could not read per-repository build memory from qits-release; falling back to typical memory",
				"error", reading.Error)
		}
		return reading
	}
	d.mu.Lock()
	d.buildMem = seenBuildMemory{reading: reading, at: now, set: true}
	d.buildMemWarn = time.Time{}
	d.mu.Unlock()
	return reading
}

func (d *Dispatcher) unplacedBumpMemories(ctx context.Context, now time.Time, candidates []Candidate, estimate func(Candidate) int) []int {
	var memories []int
	for _, c := range candidates {
		if !c.Held {
			continue
		}
		catalogID := c.CatalogID
		if catalogID == "" {
			row, err := d.Q.GetRepository(ctx, c.Repository)
			if err != nil || row.CatalogID == nil || strings.TrimSpace(*row.CatalogID) == "" {
				continue
			}
			catalogID = strings.TrimSpace(*row.CatalogID)
		}
		listing := d.cachedListing(ctx, catalogID, now)
		for _, r := range listing.Requests {
			if r.Open && !r.Placed {
				if memo, err := d.Q.GetReleaseRequestMemo(ctx, r.ID); err == nil && memo.Opened {
					memories = append(memories, estimate(c))
				}
			}
		}
	}
	return memories
}

func (d *Dispatcher) cachedListing(ctx context.Context, repoID string, now time.Time) RequestListing {
	ttl := d.Cfg.BumpReleaseStateTTL
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	d.mu.Lock()
	if d.listings != nil {
		if seen, ok := d.listings[repoID]; ok && now.Sub(seen.at) < ttl {
			d.mu.Unlock()
			return seen.listing
		}
	}
	d.mu.Unlock()

	if d.Releases == nil {
		return RequestListing{Readable: true}
	}
	listing := d.Releases.ListRequests(ctx, repoID)
	d.mu.Lock()
	if d.listings == nil {
		d.listings = make(map[string]seenListing)
	}
	// Evict stale entries so map stays bounded.
	for k, v := range d.listings {
		if now.Sub(v.at) >= ttl {
			delete(d.listings, k)
		}
	}
	d.listings[repoID] = seenListing{listing: listing, at: now}
	d.mu.Unlock()
	return listing
}

func (d *Dispatcher) invalidateListing(repoID string) {
	d.mu.Lock()
	delete(d.listings, repoID)
	d.mu.Unlock()
}

func (d *Dispatcher) isRefused(repo string, now time.Time) bool {
	ttl := d.Cfg.BumpRefusalTTL
	if ttl <= 0 {
		ttl = 6 * time.Hour
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	r, ok := d.refused[repo]
	if !ok {
		return false
	}
	if now.Sub(r.at) >= ttl {
		delete(d.refused, repo)
		return false
	}
	return true
}

func (d *Dispatcher) markRefused(repo string, why cause, now time.Time) {
	d.mu.Lock()
	if d.refused == nil {
		d.refused = make(map[string]refusal)
	}
	d.refused[repo] = refusal{at: now, why: why}
	d.mu.Unlock()
}

func (d *Dispatcher) producers(ctx context.Context) (map[string]string, error) {
	rows, err := d.Q.ListAllProducers(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		k := strings.ToLower(r.Ecosystem) + " " + r.Name
		if _, exists := out[k]; !exists && r.Repository != "" {
			out[k] = r.Repository
		}
	}
	return out, nil
}

// sameChanges reports whether a stored ask carries exactly the planned changes,
// in any order. The location is part of what an ask is: the bump step anchors
// its edit on it, so a pin that moved (FROM:x to arg:Y) is a different ask
// even when ecosystem, manifest, name and target version are unchanged.
// sameOwed is sameChanges without the pact states.
func sameOwed(storedJSON string, current []pending.Change) bool {
	var stored []pending.Change
	if err := json.Unmarshal([]byte(storedJSON), &stored); err != nil {
		return false
	}
	raw, err := json.Marshal(withoutPactStates(stored))
	return err == nil && sameChanges(string(raw), withoutPactStates(current))
}

func sameChanges(storedJSON string, current []pending.Change) bool {
	var stored []pending.Change
	if err := json.Unmarshal([]byte(storedJSON), &stored); err != nil {
		return false
	}
	if len(stored) != len(current) {
		return false
	}
	keyOf := func(c pending.Change) string {
		loc := ""
		if c.Location != nil {
			loc = *c.Location
		}
		return strings.ToLower(c.Ecosystem) + "|" + c.ManifestPath + "|" + c.Name + "|" + c.To + "|" + loc
	}
	set := make(map[string]bool, len(stored))
	for _, c := range stored {
		set[keyOf(c)] = true
	}
	for _, c := range current {
		if !set[keyOf(c)] {
			return false
		}
	}
	return true
}

func ptrStr(s string) *string { return &s }
