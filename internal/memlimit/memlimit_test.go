package memlimit_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/apigen"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
)

const mib = memlimit.MiB

func i64(v int64) *int64 { return &v }

func day(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

func at(s string) *time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return &t
}

func TestCeilStep(t *testing.T) {
	for _, c := range []struct{ in, want int64 }{
		{0, 128 * mib},
		{128 * mib, 128 * mib},
		{128*mib + 1, 192 * mib},
		{281 * mib, 384 * mib},
		{1024 * mib, 1024 * mib},
		{1025 * mib, 1536 * mib},
		{2048 * mib, 2048 * mib},
		{2049 * mib, 2560 * mib},
	} {
		if got := memlimit.CeilStep(c.in); got != c.want {
			t.Errorf("CeilStep(%d MiB) = %d MiB, want %d MiB", c.in/mib, got/mib, c.want/mib)
		}
	}
}

func TestStepBelow(t *testing.T) {
	for _, c := range []struct{ in, want int64 }{
		{128 * mib, 0},
		{192 * mib, 128 * mib},
		{256 * mib, 192 * mib},
		{320 * mib, 256 * mib},
		{512 * mib, 384 * mib},
		{1536 * mib, 1024 * mib},
		{2048 * mib, 1536 * mib},
	} {
		if got := memlimit.StepBelow(c.in); got != c.want {
			t.Errorf("StepBelow(%d MiB) = %d MiB, want %d MiB", c.in/mib, got/mib, c.want/mib)
		}
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"256m": 256 * mib, "1g": 1 << 30, "6m": 6 * mib, "268435456": 256 * mib, "6144k": 6 * mib} {
		got, err := memlimit.ParseSize(in)
		if err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "5m", "0256m", "256M", "256 m", "-1m", "1.5g", "256mb"} {
		if _, err := memlimit.ParseSize(in); err == nil {
			t.Errorf("ParseSize(%q) accepted", in)
		}
	}
	if got := memlimit.FormatSize(384 * mib); got != "384m" {
		t.Errorf("FormatSize = %q", got)
	}
}

// now is the afternoon of 2026-12-20, when the figures below were read from
// GET /observability/api/memory?days=11.
var (
	now   = *at("2026-12-20T16:30:00Z")
	until = day("2026-12-20")
)

func input(app, declared string, h *memlimit.History) memlimit.Input {
	in := memlimit.Input{Repository: app, File: ".config/qits/deployments.yml", Application: app, Declared: declared, History: h, Until: until, Now: now}
	if declared != "" {
		if b, err := memlimit.ParseSize(declared); err == nil {
			in.Current = &b
		}
	}
	return in
}

// artifacts is qits-artifacts-goservice on 2026-12-20: OOM-killed twice on
// 2026-12-19 by a version with no memory reading of its own, at 256m, and a
// working set far below the limit since.
func artifacts() *memlimit.History {
	lim := i64(256 * mib)
	return &memlimit.History{
		Service: "qits-artifacts-goservice", PeakBytes: i64(286011392), WorkingSetPeakBytes: i64(43651072), LimitBytes: lim,
		OOMKills: 2, LimitHits: 1665403,
		Versions: []memlimit.Version{
			{Version: "2026.1220.52843", LimitBytes: lim, LimitHits: 708618, FirstDay: until, LastDay: until},
			{Version: "2026.1220.3335", LimitBytes: lim, LimitHits: 376083, FirstDay: until, LastDay: until},
			{Version: "2026.1220.123909", WorkingSetPeakBytes: i64(43651072), LimitBytes: lim, LimitHits: 525423, FirstDay: until, LastDay: until, FirstSeenAt: at("2026-12-20T16:11:14Z")},
			{Version: "2026.1219.215002", LimitBytes: lim, LimitHits: 55279, FirstDay: day("2026-12-19"), LastDay: until},
			{Version: "2026.1219.180109", OOMKills: 2, FirstDay: day("2026-12-19"), LastDay: day("2026-12-19")},
		},
		Days: []memlimit.Day{
			{Day: day("2026-12-19"), PeakBytes: i64(268726272), LimitBytes: lim, OOMKills: 2, LimitHits: 39718},
			{Day: until, PeakBytes: i64(286011392), WorkingSetPeakBytes: i64(43651072), LimitBytes: lim, LimitHits: 1625685},
		},
	}
}

// containers is qits-containers: limit hits with its working set at 90.5%
// of 256m.
func containers() *memlimit.History {
	lim := i64(256 * mib)
	return &memlimit.History{
		Service: "qits-containers", PeakBytes: lim, WorkingSetPeakBytes: i64(242909184), LimitBytes: lim, LimitHits: 5702,
		Versions: []memlimit.Version{
			{Version: "2026.1219.222331", WorkingSetPeakBytes: i64(242909184), LimitBytes: lim, LimitHits: 4212, FirstDay: day("2026-12-19"), LastDay: until},
			{Version: "2026.1219.184355", LimitBytes: lim, LimitHits: 1490, FirstDay: day("2026-12-19"), LastDay: until},
		},
		Days: []memlimit.Day{
			{Day: day("2026-12-19"), PeakBytes: lim, LimitBytes: lim, LimitHits: 1490},
			{Day: until, PeakBytes: lim, WorkingSetPeakBytes: i64(242909184), LimitBytes: lim, LimitHits: 4212},
		},
	}
}

// githost is qits-githost-goservice: a million limit hits that are page-cache
// reclaim, with a 29 MiB working set.
func githost() *memlimit.History {
	lim := i64(256 * mib)
	return &memlimit.History{
		Service: "qits-githost-goservice", PeakBytes: i64(268857344), WorkingSetPeakBytes: i64(30785536), LimitBytes: lim, LimitHits: 1141276,
		Versions: []memlimit.Version{
			{Version: "2026.1220.84924", WorkingSetPeakBytes: i64(30785536), LimitBytes: lim, LimitHits: 510305, FirstDay: until, LastDay: until, FirstSeenAt: at("2026-12-20T16:11:14Z")},
			{Version: "2026.1219.203635", LimitBytes: lim, LimitHits: 434204, FirstDay: day("2026-12-19"), LastDay: until},
		},
		Days: []memlimit.Day{
			{Day: day("2026-12-19"), PeakBytes: i64(268455936), LimitBytes: lim, LimitHits: 361586},
			{Day: until, PeakBytes: i64(268857344), WorkingSetPeakBytes: i64(30785536), LimitBytes: lim, LimitHits: 779690},
		},
	}
}

// quiet is a service with eleven days of history whose working set peaked at
// ws every day under limit, its newest version first seen at firstSeen.
func quiet(ws, limit int64, firstSeen string) *memlimit.History {
	h := &memlimit.History{Service: "qits-quiet", LimitBytes: i64(limit)}
	for d := until.AddDate(0, 0, -10); !d.After(until); d = d.AddDate(0, 0, 1) {
		h.Days = append(h.Days, memlimit.Day{Day: d, PeakBytes: i64(limit), WorkingSetPeakBytes: i64(ws), LimitBytes: i64(limit), LimitHits: 50})
	}
	fs := at(firstSeen)
	h.Versions = []memlimit.Version{{Version: "2026.1201.1", WorkingSetPeakBytes: i64(ws), LimitBytes: i64(limit), FirstDay: fs.Truncate(24 * time.Hour), LastDay: until, FirstSeenAt: fs}}
	return h
}

func TestDecide(t *testing.T) {
	for _, c := range []struct {
		name     string
		in       memlimit.Input
		reason   apigen.MemoryLimitDecisionDtoReason
		proposed string
		explains string
	}{
		{"an OOM kill raises at once, gate or not", input("qits-artifacts-goservice", "256m", artifacts()),
			apigen.MemoryLimitDecisionDtoReasonRaiseOom, "384m", "OOM-killed at 256m"},
		{"the raise is not repeated once the limit is above the OOM", input("qits-artifacts-goservice", "384m", artifacts()),
			apigen.MemoryLimitDecisionDtoReasonKeep, "", "OOM-killed or squeezed under +10% asks for 384m"},
		{"a squeezed day raises at once", input("qits-containers", "256m", containers()),
			apigen.MemoryLimitDecisionDtoReasonRaiseSqueezed, "384m", "90% or more of 256m"},
		{"page-cache reclaim is no pressure, and two days cannot lower", input("qits-githost-goservice", "256m", githost()),
			apigen.MemoryLimitDecisionDtoReasonKeep, "", "waiting for 10 full days of working-set history below 192m"},
		{"ten quiet days lower, more than one step", input("qits-quiet", "512m", quiet(100*mib, 512*mib, "2026-12-01T08:00:00Z")),
			apigen.MemoryLimitDecisionDtoReasonLower, "128m", "10 full days (2026-12-10..2026-12-19)"},
		{"a lowering waits for the newest version's day", input("qits-quiet", "512m", quiet(100*mib, 512*mib, "2026-12-20T08:00:00Z")),
			apigen.MemoryLimitDecisionDtoReasonHeldGate, "", "working set +10%"},
		{"one day above the next lower step keeps", func() memlimit.Input {
			h := quiet(100*mib, 256*mib, "2026-12-01T08:00:00Z")
			h.Days[0].WorkingSetPeakBytes = i64(180 * mib) // 2026-12-10: in the quiet window, not the raise window
			return input("qits-quiet", "256m", h)
		}(), apigen.MemoryLimitDecisionDtoReasonKeep, "", "does not fit the next lower step 192m"},
		{"a peak past the step raises after the gate", input("qits-quiet", "256m", quiet(240*mib, 256*mib, "2026-12-01T08:00:00Z")),
			apigen.MemoryLimitDecisionDtoReasonRaisePeak, "384m", "working-set peak 240.0 MiB +10%"},
		{"a peak past the step waits for the gate", input("qits-quiet", "256m", quiet(240*mib, 256*mib, "2026-12-20T08:00:00Z")),
			apigen.MemoryLimitDecisionDtoReasonHeldGate, "", "working-set peak"},
		{"a floor stops a lowering", func() memlimit.Input {
			in := input("qits-quiet", "512m", quiet(100*mib, 512*mib, "2026-12-01T08:00:00Z"))
			in.Floor = 256 * mib
			return in
		}(), apigen.MemoryLimitDecisionDtoReasonLower, "256m", "step 256m"},
		{"a floor above the declared limit raises", func() memlimit.Input {
			in := input("qits-quiet", "128m", quiet(50*mib, 128*mib, "2026-12-20T08:00:00Z"))
			in.Floor = 256 * mib
			return in
		}(), apigen.MemoryLimitDecisionDtoReasonRaiseFloor, "256m", "below the repository's floor 256m"},
		{"no declared limit is only reported", input("qits-oci-postgresql-private", "", quiet(800*mib, 0, "2026-12-01T08:00:00Z")),
			apigen.MemoryLimitDecisionDtoReasonNoLimit, "", "never proposed"},
		{"no history", input("qits-new-goservice", "256m", nil), apigen.MemoryLimitDecisionDtoReasonNoHistory, "", "no memory history"},
		{"an opt-out", func() memlimit.Input {
			in := input("qits-artifacts-goservice", "256m", artifacts())
			in.Disabled, in.DisabledReason = true, "sized by hand"
			return in
		}(), apigen.MemoryLimitDecisionDtoReasonDisabled, "", "sized by hand"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := memlimit.Decide(c.in)
			got := ""
			if d.Proposed != nil {
				got = *d.Proposed
			}
			if d.Reason != c.reason || got != c.proposed {
				t.Errorf("decision = %s %q, want %s %q (%s)", d.Reason, got, c.reason, c.proposed, d.Explanation)
			}
			if !strings.Contains(d.Explanation, c.explains) {
				t.Errorf("explanation %q does not say %q", d.Explanation, c.explains)
			}
		})
	}
}

func TestDecideNamesNewestVersionAndGate(t *testing.T) {
	d := memlimit.Decide(input("qits-artifacts-goservice", "256m", artifacts()))
	if d.Version == nil || *d.Version != "2026.1220.123909" {
		t.Errorf("newest version = %v, want 2026.1220.123909 (calver order, not spelling)", d.Version)
	}
	if d.GateOpensAt == nil || *d.GateOpensAt != "2026-12-21T16:11:14Z" {
		t.Errorf("gate opens at %v", d.GateOpensAt)
	}
	if d.HeadroomBytes == nil || *d.HeadroomBytes != 256*mib-43651072 {
		t.Errorf("headroom = %v", d.HeadroomBytes)
	}
	if d.EffectivePeakBytes == nil || *d.EffectivePeakBytes != 256*mib {
		t.Errorf("effective peak = %v, want the limit the OOM-killed version ran under", d.EffectivePeakBytes)
	}

	// A version with no first sighting is taken as first seen at the end of
	// its first day.
	h := githost()
	h.Versions[0].FirstSeenAt = nil
	d = memlimit.Decide(input("qits-githost-goservice", "256m", h))
	if !d.FirstSeenEstimated || d.GateOpensAt == nil || *d.GateOpensAt != "2026-12-22T00:00:00Z" {
		t.Errorf("estimated gate = %v %v", d.FirstSeenEstimated, d.GateOpensAt)
	}
}

func TestApplyBudget(t *testing.T) {
	raise := func(app string, r apigen.MemoryLimitDecisionDtoReason, from, to int64) memlimit.Decision {
		p := memlimit.FormatSize(to)
		return memlimit.Decision{Application: app, Reason: r, CurrentBytes: i64(from), Proposed: &p, ProposedBytes: i64(to)}
	}
	keep := memlimit.Decision{Application: "qits-big", Reason: apigen.MemoryLimitDecisionDtoReasonKeep, CurrentBytes: i64(5000 * mib)}
	ds := []memlimit.Decision{
		keep,
		raise("qits-b", apigen.MemoryLimitDecisionDtoReasonRaisePeak, 256*mib, 768*mib),
		raise("qits-a", apigen.MemoryLimitDecisionDtoReasonRaiseOom, 256*mib, 384*mib),
		raise("qits-huge", apigen.MemoryLimitDecisionDtoReasonRaiseOom, 2048*mib, 2560*mib),
	}
	b := memlimit.NewBudget(10000*mib, 60, 2048*mib)
	memlimit.ApplyBudget(ds, &b)
	if b.Bytes != 6000*mib || b.DeclaredBytes != (5000+256+256+2048)*mib {
		t.Errorf("budget = %+v", b)
	}
	// qits-a (OOM) is admitted first: 7560 + 128 already passes 6000, so it
	// is held too; nothing fits.
	for _, d := range ds[1:] {
		if d.Reason != apigen.MemoryLimitDecisionDtoReasonHeldBudget || d.Proposed != nil || d.HeldBecause == nil {
			t.Errorf("%s = %s, want held", d.Application, d.Reason)
		}
	}
	if !strings.Contains(*ds[3].HeldBecause, "per-service maximum 2048m") {
		t.Errorf("qits-huge held because %q", *ds[3].HeldBecause)
	}

	ds = []memlimit.Decision{
		raise("qits-b", apigen.MemoryLimitDecisionDtoReasonRaisePeak, 256*mib, 768*mib),
		raise("qits-a", apigen.MemoryLimitDecisionDtoReasonRaiseOom, 256*mib, 384*mib),
	}
	b = memlimit.NewBudget(1500*mib, 60, 2048*mib) // 900 MiB
	memlimit.ApplyBudget(ds, &b)
	if ds[1].Reason != apigen.MemoryLimitDecisionDtoReasonRaiseOom {
		t.Errorf("qits-a = %s, want admitted (512 + 128 <= 900)", ds[1].Reason)
	}
	if ds[0].Reason != apigen.MemoryLimitDecisionDtoReasonHeldBudget || !strings.Contains(*ds[0].HeldBecause, "past 60% of the node") {
		t.Errorf("qits-b = %s %v, want held on the budget", ds[0].Reason, ds[0].HeldBecause)
	}
	if b.AfterRaisesBytes != 640*mib {
		t.Errorf("after raises = %d MiB", b.AfterRaisesBytes/mib)
	}
}

func TestParseDeploymentFile(t *testing.T) {
	f := memlimit.ParseDeploymentFile("qits-artifacts-goservice", ".config/qits/deployments.yml", "host: registry\nmemory: 256m\n")
	if f.Application != "qits-artifacts-goservice" || f.Memory != "256m" || f.Problem != "" {
		t.Errorf("main file = %+v", f)
	}
	f = memlimit.ParseDeploymentFile("qits-database-oci", ".config/qits/deployments.private.yml", "application: qits-oci-postgresql-private\nimage: qits-oci-postgresql\n")
	if f.Application != "qits-oci-postgresql-private" || f.Memory != "" {
		t.Errorf("variant file = %+v", f)
	}
	f = memlimit.ParseDeploymentFile("qits-x", ".config/qits/deployments.yml", "memory: 256MB\n")
	if f.Problem == "" {
		t.Errorf("a bad memory value raised no problem: %+v", f)
	}
	for p, want := range map[string]bool{
		".config/qits/deployments.yml": true, ".config/qits/deployments.private.yml": true,
		"deployments.yml": false, ".config/qits/release.yml": false, "x/.config/qits/deployments.yml": false,
	} {
		if _, ok := memlimit.IsDeploymentFile(p); ok != want {
			t.Errorf("IsDeploymentFile(%q) = %v", p, ok)
		}
	}
}
