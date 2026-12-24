// Package memlimit decides each deployed application's memory limit from its
// measured working set (qits-3831): the limit follows the ten-day working-set
// peak plus 10%, rounded up to a step, rises at once after an OOM kill or a
// squeezed day, and falls only after ten quiet days. The rule here is pure:
// it reads a History and a declared limit and answers a Decision, and writes
// nothing. Service (service.go) feeds it from the scan's deployment files and
// qits-observability's memory report.
package memlimit

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/apigen"
)

// MiB is one mebibyte.
const MiB int64 = 1 << 20

// steps are the limits the rule proposes, in MiB, up to 1024; above that
// every 512 MiB. Steps keep a limit from jittering with every small change.
var steps = []int64{128, 192, 256, 384, 512, 768, 1024}

// Headroom is the margin added to the working-set peak: 10%.
const Headroom = 1.1

// SqueezedShare is the share of the limit the working set must reach for limit
// hits to count as pressure: below it a hit is the kernel reclaiming page
// cache, which fills any limit (decision of 2026-12-20 on qits-3831).
const SqueezedShare = 0.9

// QuietDays is how many full days a lower step must have held before the
// limit falls to it.
const QuietDays = 10

// RaiseWindowDays is the window a raise reads: the last ten UTC days,
// today included.
const RaiseWindowDays = 10

// Gate is how long the newest version must have run before its history
// counts for a raise on peak alone or a lowering.
const Gate = 24 * time.Hour

// CeilStep is the smallest step at or above b bytes.
func CeilStep(b int64) int64 {
	for _, s := range steps {
		if b <= s*MiB {
			return s * MiB
		}
	}
	top := steps[len(steps)-1] * MiB
	over := b - top
	n := (over + 512*MiB - 1) / (512 * MiB)
	return top + n*512*MiB
}

// StepBelow is the largest step strictly below b bytes, or 0 when b is at or
// below the smallest step.
func StepBelow(b int64) int64 {
	var below int64
	for _, s := range steps {
		if s*MiB < b {
			below = s * MiB
		}
	}
	top := steps[len(steps)-1] * MiB
	for s := top + 512*MiB; s < b; s += 512 * MiB {
		below = s
	}
	return below
}

// withHeadroom is b plus 10%, rounded up to a whole byte.
func withHeadroom(b int64) int64 {
	return int64(math.Ceil(float64(b) * Headroom))
}

// Target is the step a peak of b bytes asks for: ceilStep(b x 1.1).
func Target(b int64) int64 { return CeilStep(withHeadroom(b)) }

var reSize = regexp.MustCompile(`^([1-9][0-9]*)([bkmg]?)$`)

// minLimit is the smallest limit qits-deployments accepts (6m).
const minLimit = 6 * MiB

// ParseSize reads a size in qits-deployments' spelling: digits with no
// leading zero and an optional unit b, k, m or g (none is bytes), at least 6m.
func ParseSize(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	m := reSize.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("'%s' is not a size: digits and an optional b, k, m or g", raw)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("'%s' is too large", raw)
	}
	mult := int64(1)
	switch m[2] {
	case "k":
		mult = 1 << 10
	case "m":
		mult = MiB
	case "g":
		mult = 1 << 30
	}
	if n > math.MaxInt64/mult {
		return 0, fmt.Errorf("'%s' is too large", raw)
	}
	b := n * mult
	if b < minLimit {
		return 0, fmt.Errorf("'%s' is below the smallest limit qits-deployments accepts, 6m", raw)
	}
	return b, nil
}

// FormatSize writes b the way the estate spells limits: whole MiB, as 384m.
func FormatSize(b int64) string {
	if b%MiB == 0 {
		return strconv.FormatInt(b/MiB, 10) + "m"
	}
	return strconv.FormatInt(b, 10) + "b"
}

// Day is one UTC day of a service's memory report.
type Day struct {
	Day                 time.Time
	PeakBytes           *int64
	WorkingSetPeakBytes *int64
	LimitBytes          *int64
	OOMKills            int64
	LimitHits           int64
}

// Version is one version of a service within the report's window.
type Version struct {
	Version             string
	PeakBytes           *int64
	WorkingSetPeakBytes *int64
	LimitBytes          *int64
	OOMKills            int64
	LimitHits           int64
	FirstDay            time.Time
	LastDay             time.Time
	FirstSeenAt         *time.Time
}

// History is one service's memory report: its days (oldest first) and its
// versions (newest first, as qits-observability orders them).
type History struct {
	Service             string
	PeakBytes           *int64
	WorkingSetPeakBytes *int64
	LimitBytes          *int64
	OOMKills            int64
	LimitHits           int64
	Days                []Day
	Versions            []Version
}

// Report is qits-observability's memory report: the window and each service.
type Report struct {
	Days     int
	From     time.Time
	Until    time.Time
	Services []History
}

// Service is the history of one service, or nil.
func (r Report) Service(name string) *History {
	for i := range r.Services {
		if r.Services[i].Service == name {
			return &r.Services[i]
		}
	}
	return nil
}

// Input is what one decision reads.
type Input struct {
	Repository  string
	File        string
	Application string
	// Declared is the limit as the file spells it ("256m"), empty when none.
	Declared string
	// Current is Declared in bytes, nil when none or unreadable.
	Current *int64
	// Floor is the repository's floor in bytes; 0 means the smallest step.
	Floor int64
	// Disabled, with DisabledReason, is the repository's opt-out.
	Disabled       bool
	DisabledReason string
	History        *History
	// Until is the last day of the report's window (today, UTC).
	Until time.Time
	Now   time.Time
}

// Window is the days a decision read.
type Window struct {
	From  string
	Until string
}

// Decision is the rule's answer for one application.
type Decision struct {
	Repository  string
	File        string
	Application string
	// Current is the declared limit as the file spells it, null when none.
	Current      *string
	CurrentBytes *int64
	// Proposed is the step the rule would write, null when it writes nothing.
	Proposed      *string
	ProposedBytes *int64
	// Step is the step the measurements ask for, proposed or not.
	Step *string
	// Reason is what the decision proposes, or why it proposes nothing.
	//
	//	RAISE_OOM       a version was OOM-killed at its limit
	//	RAISE_SQUEEZED  limit hits with the working set at 90% or more of the limit
	//	RAISE_PEAK      the working-set peak +10% passes the current step
	//	RAISE_FLOOR     the declared limit is below the repository's floor
	//	LOWER           ten full quiet days below the next lower step
	//	KEEP            the declared limit is right
	//	HELD_GATE       the newest version has less than 24 h of history
	//	HELD_BUDGET     the raise would pass the node budget or the per-service maximum
	//	NO_LIMIT        no limit is declared: reported, never proposed
	//	NO_HISTORY      qits-observability has no memory history for the application
	//	DISABLED        the repository opted out in maintenance.yml
	Reason      apigen.MemoryLimitDecisionDtoReason
	HeldBecause *string
	// Explanation says in a sentence why, for a person and for the commit.
	Explanation string
	// PeakBytes is memory.peak (page cache included) over the window, shown
	// only; WorkingSetPeakBytes is the daily anonymous-memory maximum the
	// rule judges; EffectivePeakBytes is what the rule took as the peak, the
	// limit itself for a version that was OOM-killed or squeezed.
	PeakBytes           *int64
	WorkingSetPeakBytes *int64
	EffectivePeakBytes  *int64
	// HeadroomBytes is the declared limit less the working-set peak.
	HeadroomBytes *int64
	OOMKills      int64
	LimitHits     int64
	SqueezedDays  int
	Window        Window
	// Version is the newest version and VersionFirstSeenAt when it was first
	// seen; FirstSeenEstimated says the sighting predates the column and the
	// end of its first day stands in. GateOpensAt is 24 h after that.
	Version            *string
	VersionFirstSeenAt *string
	FirstSeenEstimated bool
	GateOpensAt        *string
	Floor              *string
	// Problem says what in the repository's files could not be read as written.
	Problem *string
}

// Raises reports whether d proposes a higher limit.
func (d Decision) Raises() bool {
	switch d.Reason {
	case apigen.MemoryLimitDecisionDtoReasonRaiseOom, apigen.MemoryLimitDecisionDtoReasonRaiseSqueezed, apigen.MemoryLimitDecisionDtoReasonRaisePeak, apigen.MemoryLimitDecisionDtoReasonRaiseFloor:
		return true
	}
	return false
}

const dayLayout = "2006-01-02"

func ptr[T any](v T) *T { return &v }

func maxPtr(a *int64, b int64) *int64 {
	if a == nil || b > *a {
		return &b
	}
	return a
}

// squeezed reports whether a working set ws under limit hits counts as
// pressure: hits at all, and the working set at 90% or more of the limit.
func squeezed(ws, limit *int64, hits int64) bool {
	return hits > 0 && ws != nil && limit != nil && *limit > 0 &&
		float64(*ws) >= SqueezedShare*float64(*limit)
}

// Decide applies the rule to one application. The node budget is applied
// across every decision afterwards, by ApplyBudget.
func Decide(in Input) Decision {
	d := Decision{
		Repository:  in.Repository,
		File:        in.File,
		Application: in.Application,
	}
	if in.Declared != "" {
		d.Current = ptr(in.Declared)
	}
	d.CurrentBytes = in.Current
	floor := in.Floor
	if floor > 0 {
		d.Floor = ptr(FormatSize(floor))
	}
	until := in.Until.UTC().Truncate(24 * time.Hour)
	raiseFrom := until.AddDate(0, 0, -(RaiseWindowDays - 1))
	d.Window = Window{From: raiseFrom.Format(dayLayout), Until: until.Format(dayLayout)}

	h := in.History
	if h != nil {
		d.PeakBytes = h.PeakBytes
		d.OOMKills = h.OOMKills
		d.LimitHits = h.LimitHits
	}

	switch {
	case in.Disabled:
		d.Reason = apigen.MemoryLimitDecisionDtoReasonDisabled
		reason := strings.TrimSpace(in.DisabledReason)
		if reason == "" {
			reason = "no reason given"
		}
		d.Explanation = "the repository opted out of memory limits in .config/qits/maintenance.yml: " + reason
		return d
	case in.Declared == "":
		d.Reason = apigen.MemoryLimitDecisionDtoReasonNoLimit
		d.Explanation = "no memory limit is declared; a missing limit is reported, never proposed"
		return d
	case in.Current == nil:
		d.Reason = apigen.MemoryLimitDecisionDtoReasonNoLimit
		d.Explanation = fmt.Sprintf("the declared memory limit '%s' is not a size qits-deployments reads", in.Declared)
		return d
	case h == nil:
		d.Reason = apigen.MemoryLimitDecisionDtoReasonNoHistory
		d.Explanation = "qits-observability holds no memory history for " + in.Application
		return d
	}
	current := *in.Current

	// The newest version and the 24-hour gate.
	gateOpen := false
	if v, ok := newest(h.Versions); ok {
		d.Version = ptr(v.Version)
		first := v.FirstDay.UTC().Add(24 * time.Hour)
		if v.FirstSeenAt != nil {
			first = v.FirstSeenAt.UTC()
		} else {
			d.FirstSeenEstimated = true
		}
		d.VersionFirstSeenAt = ptr(first.Format(time.RFC3339))
		opens := first.Add(Gate)
		d.GateOpensAt = ptr(opens.Format(time.RFC3339))
		gateOpen = !in.Now.Before(opens)
	}

	// The working-set peak and squeezed days over the raise window.
	var wsPeak *int64
	for _, day := range h.Days {
		if day.Day.Before(raiseFrom) || day.Day.After(until) {
			continue
		}
		if day.WorkingSetPeakBytes != nil {
			wsPeak = maxPtr(wsPeak, *day.WorkingSetPeakBytes)
		}
		if squeezed(day.WorkingSetPeakBytes, day.LimitBytes, day.LimitHits) {
			d.SqueezedDays++
		}
	}
	d.WorkingSetPeakBytes = wsPeak
	if wsPeak != nil {
		d.HeadroomBytes = ptr(current - *wsPeak)
	}

	// Evidence taken under a version's own limit: an OOM kill, or limit hits
	// with the working set at 90% of that limit, counts as a peak at it.
	var oomPeak, squeezedPeak *int64
	for _, v := range h.Versions {
		if v.LastDay.Before(raiseFrom) {
			continue
		}
		limit := versionLimit(v, h)
		if limit == nil {
			continue
		}
		if v.OOMKills > 0 {
			oomPeak = maxPtr(oomPeak, *limit)
		}
		if squeezed(v.WorkingSetPeakBytes, limit, v.LimitHits) {
			squeezedPeak = maxPtr(squeezedPeak, *limit)
		}
	}
	effective := wsPeak
	if oomPeak != nil {
		effective = maxPtr(effective, *oomPeak)
	}
	if squeezedPeak != nil {
		effective = maxPtr(effective, *squeezedPeak)
	}
	d.EffectivePeakBytes = effective

	target := floor
	if effective != nil {
		if t := Target(*effective); t > target {
			target = t
		}
	} else if target == 0 {
		target = current
	}
	d.Step = ptr(FormatSize(target))

	propose := func(r apigen.MemoryLimitDecisionDtoReason, b int64, why string) Decision {
		d.Reason = r
		d.Proposed = ptr(FormatSize(b))
		d.ProposedBytes = ptr(b)
		d.Explanation = why
		return d
	}
	held := func(r apigen.MemoryLimitDecisionDtoReason, because, why string) Decision {
		d.Reason = r
		d.HeldBecause = ptr(because)
		d.Explanation = why
		return d
	}

	if target > current {
		switch {
		case oomPeak != nil && Target(*oomPeak) > current:
			return propose(apigen.MemoryLimitDecisionDtoReasonRaiseOom, target, fmt.Sprintf(
				"OOM-killed at %s within %s..%s: a peak at the limit +10%% asks for %s",
				FormatSize(*oomPeak), d.Window.From, d.Window.Until, FormatSize(target)))
		case squeezedPeak != nil && Target(*squeezedPeak) > current:
			return propose(apigen.MemoryLimitDecisionDtoReasonRaiseSqueezed, target, fmt.Sprintf(
				"limit hits with the working set at 90%% or more of %s within %s..%s: a peak at the limit +10%% asks for %s",
				FormatSize(*squeezedPeak), d.Window.From, d.Window.Until, FormatSize(target)))
		case floor > current && (effective == nil || Target(*effective) <= current):
			return propose(apigen.MemoryLimitDecisionDtoReasonRaiseFloor, target, fmt.Sprintf(
				"the declared %s is below the repository's floor %s", FormatSize(current), FormatSize(floor)))
		}
		why := fmt.Sprintf("the 10-day working-set peak %s +10%% (%s..%s) passes %s: step %s",
			mibString(*wsPeak), d.Window.From, d.Window.Until, FormatSize(current), FormatSize(target))
		if !gateOpen {
			return held(apigen.MemoryLimitDecisionDtoReasonHeldGate, gateBecause(d), why)
		}
		return propose(apigen.MemoryLimitDecisionDtoReasonRaisePeak, target, why)
	}

	if target < current {
		below := StepBelow(current)
		quietPeak, why := quietDays(h, until, below)
		if quietPeak == nil {
			d.Reason = apigen.MemoryLimitDecisionDtoReasonKeep
			d.Explanation = why
			return d
		}
		if t := Target(*quietPeak); t > target {
			target = t
		}
		if floor > 0 && target < floor {
			target = floor
		}
		if target >= current {
			d.Reason = apigen.MemoryLimitDecisionDtoReasonKeep
			d.Explanation = fmt.Sprintf("the floor %s holds the limit at %s", FormatSize(floor), FormatSize(current))
			return d
		}
		lowerWhy := fmt.Sprintf("%d full days (%s..%s) with the working set +10%% at or below %s, peak %s: step %s",
			QuietDays, until.AddDate(0, 0, -QuietDays).Format(dayLayout), until.AddDate(0, 0, -1).Format(dayLayout),
			FormatSize(below), mibString(*quietPeak), FormatSize(target))
		if !gateOpen {
			return held(apigen.MemoryLimitDecisionDtoReasonHeldGate, gateBecause(d), lowerWhy)
		}
		return propose(apigen.MemoryLimitDecisionDtoReasonLower, target, lowerWhy)
	}

	d.Reason = apigen.MemoryLimitDecisionDtoReasonKeep
	if effective == nil {
		d.Explanation = "no working-set reading in the window; the declared limit stands"
	} else {
		d.Explanation = fmt.Sprintf("the 10-day peak %s +10%% asks for %s, the declared limit",
			mibString(*effective), FormatSize(target))
		if floor > 0 && floor == target && Target(*effective) < floor {
			d.Explanation = fmt.Sprintf("the 10-day peak %s +10%% asks for %s; the floor %s holds the limit",
				mibString(*effective), FormatSize(Target(*effective)), FormatSize(floor))
		} else if wsPeak == nil || *effective > *wsPeak {
			d.Explanation = fmt.Sprintf("the limit %s a version was OOM-killed or squeezed under +10%% asks for %s, the declared limit",
				FormatSize(*effective), FormatSize(target))
		}
	}
	return d
}

// newest is the version that ran last: the latest last day, then the
// highest calver. qits-observability orders versions by their spelling, in
// which 2026.1220.52843 sorts above 2026.1220.123909.
func newest(vs []Version) (Version, bool) {
	if len(vs) == 0 {
		return Version{}, false
	}
	best := vs[0]
	for _, v := range vs[1:] {
		if v.LastDay.After(best.LastDay) || (v.LastDay.Equal(best.LastDay) && compareVersions(v.Version, best.Version) > 0) {
			best = v
		}
	}
	return best, true
}

// compareVersions orders two calver spellings part by part, numerically
// where both parts are numbers.
func compareVersions(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		na, ea := strconv.ParseInt(pa[i], 10, 64)
		nb, eb := strconv.ParseInt(pb[i], 10, 64)
		switch {
		case ea == nil && eb == nil && na != nb:
			if na < nb {
				return -1
			}
			return 1
		case (ea != nil || eb != nil) && pa[i] != pb[i]:
			return strings.Compare(pa[i], pb[i])
		}
	}
	return len(pa) - len(pb)
}

// versionLimit is the limit a version ran under: its own reading, else the
// highest limit of the days it ran, else the service's. A version killed
// before its first memory reading carries counters and no limit.
func versionLimit(v Version, h *History) *int64 {
	if v.LimitBytes != nil {
		return v.LimitBytes
	}
	var out *int64
	for _, d := range h.Days {
		if d.LimitBytes == nil || d.Day.Before(v.FirstDay) || d.Day.After(v.LastDay) {
			continue
		}
		out = maxPtr(out, *d.LimitBytes)
	}
	if out != nil {
		return out
	}
	return h.LimitBytes
}

// quietDays answers the working-set peak of the QuietDays full days before
// until and of until itself so far, when each full day has a working-set
// reading whose +10% fits within below, with no OOM kill and no squeezed day;
// otherwise nil and why not.
func quietDays(h *History, until time.Time, below int64) (*int64, string) {
	if below == 0 {
		return nil, "the declared limit is the smallest step"
	}
	var peak *int64
	byDay := map[string]Day{}
	for _, day := range h.Days {
		byDay[day.Day.UTC().Format(dayLayout)] = day
	}
	first := until.AddDate(0, 0, -QuietDays)
	for day := first; !day.After(until); day = day.AddDate(0, 0, 1) {
		key := day.Format(dayLayout)
		row, ok := byDay[key]
		full := day.Before(until)
		if !ok || row.WorkingSetPeakBytes == nil {
			if full {
				return nil, fmt.Sprintf("waiting for %d full days of working-set history below %s: %s has none",
					QuietDays, FormatSize(below), key)
			}
			continue
		}
		if row.OOMKills > 0 {
			return nil, fmt.Sprintf("an OOM kill on %s keeps the limit", key)
		}
		if squeezed(row.WorkingSetPeakBytes, row.LimitBytes, row.LimitHits) {
			return nil, fmt.Sprintf("%s was squeezed at its limit", key)
		}
		if withHeadroom(*row.WorkingSetPeakBytes) > below {
			return nil, fmt.Sprintf("the working set on %s, %s +10%%, does not fit the next lower step %s",
				key, mibString(*row.WorkingSetPeakBytes), FormatSize(below))
		}
		peak = maxPtr(peak, *row.WorkingSetPeakBytes)
	}
	if peak == nil {
		return nil, "no working-set reading in the last ten days"
	}
	return peak, ""
}

func gateBecause(d Decision) string {
	v, at := "", ""
	if d.Version != nil {
		v = *d.Version
	}
	if d.GateOpensAt != nil {
		at = *d.GateOpensAt
	}
	return fmt.Sprintf("waiting for 24 h of %s, until %s", v, at)
}

func mibString(b int64) string {
	return strconv.FormatFloat(float64(b)/float64(MiB), 'f', 1, 64) + " MiB"
}

// Budget bounds raises: the summed declared limits may not pass Bytes after a
// raise, and no single limit may pass MaxLimit.
type Budget struct {
	NodeBytes int64
	Percent   int
	Bytes     int64
	MaxLimit  int64
	// DeclaredBytes is the sum of every declared limit before any raise;
	// AfterRaisesBytes the sum with every raise that fits.
	DeclaredBytes    int64
	AfterRaisesBytes int64
}

// NewBudget is percent of nodeBytes, with maxLimit per service.
func NewBudget(nodeBytes int64, percent int, maxLimit int64) Budget {
	return Budget{NodeBytes: nodeBytes, Percent: percent, Bytes: nodeBytes * int64(percent) / 100, MaxLimit: maxLimit}
}

// ApplyBudget holds every raise that would pass the budget, in place, and
// fills the budget's sums. Raises are admitted by evidence first (OOM kills,
// then squeezed days, then the floor, then peaks), then by application name,
// so the order is stable from one run to the next. A lowering is not counted
// as room: it may never land.
func ApplyBudget(ds []Decision, b *Budget) {
	var sum int64
	for _, d := range ds {
		if d.CurrentBytes != nil {
			sum += *d.CurrentBytes
		}
	}
	b.DeclaredBytes = sum
	order := make([]int, 0, len(ds))
	for i, d := range ds {
		if d.Raises() {
			order = append(order, i)
		}
	}
	rank := map[apigen.MemoryLimitDecisionDtoReason]int{apigen.MemoryLimitDecisionDtoReasonRaiseOom: 0, apigen.MemoryLimitDecisionDtoReasonRaiseSqueezed: 1, apigen.MemoryLimitDecisionDtoReasonRaiseFloor: 2, apigen.MemoryLimitDecisionDtoReasonRaisePeak: 3}
	sort.SliceStable(order, func(i, j int) bool {
		a, c := ds[order[i]], ds[order[j]]
		if rank[a.Reason] != rank[c.Reason] {
			return rank[a.Reason] < rank[c.Reason]
		}
		return a.Application < c.Application
	})
	for _, i := range order {
		d := &ds[i]
		delta := *d.ProposedBytes - *d.CurrentBytes
		switch {
		case b.MaxLimit > 0 && *d.ProposedBytes > b.MaxLimit:
			hold(d, fmt.Sprintf("%s would pass the per-service maximum %s; a person decides",
				*d.Proposed, FormatSize(b.MaxLimit)))
		case b.Bytes > 0 && sum+delta > b.Bytes:
			hold(d, fmt.Sprintf("%s would take the summed limits to %s, past %d%% of the node (%s); a person decides",
				*d.Proposed, FormatSize(roundUpMiB(sum+delta)), b.Percent, FormatSize(roundUpMiB(b.Bytes))))
		default:
			sum += delta
		}
	}
	b.AfterRaisesBytes = sum
}

func hold(d *Decision, because string) {
	d.Explanation = d.Explanation + " (held: " + because + ")"
	d.Reason = apigen.MemoryLimitDecisionDtoReasonHeldBudget
	d.HeldBecause = ptr(because)
	d.Proposed = nil
	d.ProposedBytes = nil
}

func roundUpMiB(b int64) int64 { return (b + MiB - 1) / MiB * MiB }
