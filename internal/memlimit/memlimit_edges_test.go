package memlimit_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/apigen"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

func TestParseSizeRejectsOverflowAndFormatsOddSizes(t *testing.T) {
	for _, in := range []string{"99999999999999999999", "99999999999999g", "9999999999999m"} {
		_, err := memlimit.ParseSize(in)
		if err == nil || !strings.Contains(err.Error(), "too large") {
			t.Errorf("ParseSize(%q) = %v, want a too-large error", in, err)
		}
	}
	if got := memlimit.FormatSize(6*mib + 1); got != "6291457b" {
		t.Errorf("FormatSize of a non-MiB size = %q", got)
	}
}

func TestDecideEdges(t *testing.T) {
	// A reading-less history: days carry no working set at all.
	bare := &memlimit.History{Service: "bare", Days: []memlimit.Day{{Day: until}}}
	// A history whose newest version predates the raise window and has no limit anywhere.
	stale := &memlimit.History{Service: "stale", Versions: []memlimit.Version{
		{Version: "1", OOMKills: 3, FirstDay: until.AddDate(0, 0, -30), LastDay: until.AddDate(0, 0, -20)},
	}}
	// A version killed in the window whose limit is known from no reading, day or service.
	limitless := &memlimit.History{Service: "limitless", Versions: []memlimit.Version{
		{Version: "1", OOMKills: 3, FirstDay: until, LastDay: until},
	}}
	// A version without its own limit that takes the highest limit of the days it ran.
	byDays := &memlimit.History{Service: "bydays",
		Versions: []memlimit.Version{{Version: "1", OOMKills: 1, FirstDay: until.AddDate(0, 0, -1), LastDay: until}},
		Days: []memlimit.Day{
			{Day: until.AddDate(0, 0, -2), LimitBytes: i64(1024 * mib)}, // before the version: ignored
			{Day: until.AddDate(0, 0, -1), LimitBytes: i64(128 * mib)},
			{Day: until, LimitBytes: i64(256 * mib)},
			{Day: until.AddDate(0, 0, 1)}, // after the version, no limit
		}}
	// A version without its own or per-day limit takes the service's.
	byService := &memlimit.History{Service: "byservice", LimitBytes: i64(256 * mib),
		Versions: []memlimit.Version{{Version: "1", OOMKills: 1, FirstDay: until, LastDay: until}}}

	// Eleven quiet days, adjusted per case; day 0 is only in the quiet window, not the raise window.
	oldDay := func(mutate func(*memlimit.Day)) *memlimit.History {
		h := quiet(100*mib, 512*mib, "2026-12-01T08:00:00Z")
		mutate(&h.Days[0])
		return h
	}

	for _, c := range []struct {
		name     string
		in       memlimit.Input
		reason   apigen.MemoryLimitDecisionDtoReason
		proposed string
		explains string
	}{
		{"opt-out without a reason", func() memlimit.Input {
			in := input("a", "256m", nil)
			in.Disabled, in.DisabledReason = true, "  "
			return in
		}(), apigen.MemoryLimitDecisionDtoReasonDisabled, "", "no reason given"},
		{"an unreadable declared limit", func() memlimit.Input {
			in := input("a", "256mb", quiet(10*mib, 256*mib, "2026-12-01T08:00:00Z"))
			in.Current = nil
			return in
		}(), apigen.MemoryLimitDecisionDtoReasonNoLimit, "", "not a size qits-deployments reads"},
		{"no versions at all", input("a", "256m", bare), apigen.MemoryLimitDecisionDtoReasonKeep, "", "no working-set reading in the window"},
		{"an old version is no evidence", input("a", "256m", stale), apigen.MemoryLimitDecisionDtoReasonKeep, "", "no working-set reading in the window"},
		{"a kill with no known limit is no evidence", input("a", "256m", limitless), apigen.MemoryLimitDecisionDtoReasonKeep, "", "no working-set reading"},
		{"a kill takes the highest limit of its days", input("a", "256m", byDays), apigen.MemoryLimitDecisionDtoReasonRaiseOom, "384m", "OOM-killed at 256m"},
		{"a kill takes the service's limit", input("a", "256m", byService), apigen.MemoryLimitDecisionDtoReasonRaiseOom, "384m", "OOM-killed at 256m"},
		{"a floor holds a declared limit that is otherwise lowerable", func() memlimit.Input {
			in := input("a", "256m", quiet(10*mib, 256*mib, "2026-12-01T08:00:00Z"))
			in.Floor = 256 * mib
			return in
		}(), apigen.MemoryLimitDecisionDtoReasonKeep, "", "the floor 256m holds the limit"},
		{"an older busy day sets the lower step", input("a", "512m", oldDay(func(d *memlimit.Day) {
			d.WorkingSetPeakBytes = i64(300 * mib)
		})), apigen.MemoryLimitDecisionDtoReasonLower, "384m", "step 384m"},
		{"an old OOM kill keeps the limit", input("a", "512m", oldDay(func(d *memlimit.Day) { d.OOMKills = 1 })),
			apigen.MemoryLimitDecisionDtoReasonKeep, "", "an OOM kill on 2026-12-10 keeps the limit"},
		{"an old busy day above the next lower step keeps the limit", input("a", "512m", oldDay(func(d *memlimit.Day) {
			d.WorkingSetPeakBytes = i64(400 * mib)
		})), apigen.MemoryLimitDecisionDtoReasonKeep, "", "does not fit the next lower step"},
		{"an old squeezed day keeps the limit", input("a", "512m", oldDay(func(d *memlimit.Day) {
			d.WorkingSetPeakBytes = i64(480 * mib)
		})), apigen.MemoryLimitDecisionDtoReasonKeep, "", "was squeezed at its limit"},
		{"a missing reading on an old day waits", input("a", "512m", oldDay(func(d *memlimit.Day) { d.WorkingSetPeakBytes = nil })),
			apigen.MemoryLimitDecisionDtoReasonKeep, "", "2026-12-10 has none"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := memlimit.Decide(c.in)
			got := ""
			if d.Proposed != nil {
				got = *d.Proposed
			}
			if d.Reason != c.reason || got != c.proposed || !strings.Contains(d.Explanation, c.explains) {
				t.Errorf("decision = %s %q %q, want %s %q containing %q", d.Reason, got, d.Explanation, c.reason, c.proposed, c.explains)
			}
		})
	}
}

func TestQuietDayWithoutTodaysReadingStillLowers(t *testing.T) {
	h := quiet(100*mib, 512*mib, "2026-12-01T08:00:00Z")
	h.Days = h.Days[:len(h.Days)-1] // today has no row yet
	d := memlimit.Decide(input("a", "512m", h))
	if d.Reason != apigen.MemoryLimitDecisionDtoReasonLower || d.Proposed == nil || *d.Proposed != "128m" {
		t.Fatalf("decision = %s %v (%s)", d.Reason, d.Proposed, d.Explanation)
	}
}

func TestNewestVersionOrder(t *testing.T) {
	versions := func(vs ...string) *memlimit.History {
		h := &memlimit.History{Service: "v"}
		for _, v := range vs {
			h.Versions = append(h.Versions, memlimit.Version{Version: v, FirstDay: until, LastDay: until})
		}
		return h
	}
	for _, c := range []struct {
		name string
		in   []string
		want string
	}{
		{"numeric parts compare as numbers", []string{"2026.1220.52843", "2026.1220.123909"}, "2026.1220.123909"},
		{"text parts compare as text", []string{"2026.1220.a", "2026.1220.b", "2026.1220.9"}, "2026.1220.b"},
		{"a longer version wins a shared prefix", []string{"1.2", "1.2.1", "1.2"}, "1.2.1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := memlimit.Decide(input("a", "256m", versions(c.in...)))
			if d.Version == nil || *d.Version != c.want {
				t.Fatalf("newest = %v, want %s", d.Version, c.want)
			}
		})
	}
}

type failingFiles struct{ err error }

func (f failingFiles) ListDeploymentFiles(context.Context) ([]store.MtDeploymentFile, error) {
	return nil, f.err
}

type failingReports struct{ err error }

func (f failingReports) MemoryReport(context.Context, int) (memlimit.Report, error) {
	return memlimit.Report{}, f.err
}

func TestServicePropagatesPeerFailures(t *testing.T) {
	errFiles, errReport := errors.New("files down"), errors.New("observability down")
	if _, err := (memlimit.Service{Files: failingFiles{errFiles}, Reports: failingReports{}}).Decisions(context.Background(), ""); !errors.Is(err, errFiles) {
		t.Errorf("files: %v", err)
	}
	if _, err := (memlimit.Service{Files: files{}, Reports: failingReports{errReport}}).Decisions(context.Background(), ""); !errors.Is(err, errReport) {
		t.Errorf("report: %v", err)
	}
}

func TestServiceDefaultsToWallClock(t *testing.T) {
	before := time.Now().UTC().Add(-time.Second)
	ans, err := memlimit.Service{Files: files{}, Reports: reports(memlimit.Report{Until: until})}.Decisions(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	evaluated, err := time.Parse(time.RFC3339, ans.EvaluatedAt)
	if err != nil || evaluated.Before(before.Truncate(time.Second)) {
		t.Fatalf("evaluatedAt %q (%v) is not wall-clock now", ans.EvaluatedAt, err)
	}
	if len(ans.Decisions) != 0 || len(ans.Unclaimed) != 0 {
		t.Fatalf("empty estate: %+v", ans)
	}
}

func TestDecideAllReadsFilesAndOrdersThem(t *testing.T) {
	rep := memlimit.Report{Until: until, Services: []memlimit.History{*quiet(10*mib, 512*mib, "2026-12-01T08:00:00Z")}}
	rep.Services[0].Service = "svc-a"
	fs := []store.MtDeploymentFile{
		{Repository: "b-repo", Path: ".config/qits/deployments.yml", Application: "svc-b", Memory: str("256m"), MemoryLimitEnabled: true},
		{Repository: "a-repo", Path: ".config/qits/deployments.yml", Application: "svc-a", Memory: str("512m"), Floor: str("256m"), MemoryLimitEnabled: true, Problem: str("careful")},
		{Repository: "a-repo", Path: ".config/qits/deployments.alt.yml", Application: "svc-a-alt", Memory: str("garbage"), Floor: str("garbage"), MemoryLimitEnabled: true},
		{Repository: "a-repo", Path: ".config/qits/deployments.off.yml", Application: "svc-off", MemoryLimitEnabled: false, MemoryLimitReason: str("by hand")},
	}
	got := memlimit.DecideAll(fs, rep, now)
	var order []string
	for _, d := range got {
		order = append(order, d.Repository+":"+d.File)
	}
	want := []string{
		"a-repo:.config/qits/deployments.alt.yml", "a-repo:.config/qits/deployments.off.yml",
		"a-repo:.config/qits/deployments.yml", "b-repo:.config/qits/deployments.yml",
	}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v", order)
	}
	alt, off, main := got[0], got[1], got[2]
	if alt.Reason != apigen.MemoryLimitDecisionDtoReasonNoLimit || alt.CurrentBytes != nil || alt.Floor != nil {
		t.Errorf("an unparseable limit and floor are dropped: %+v", alt)
	}
	if off.Reason != apigen.MemoryLimitDecisionDtoReasonDisabled || !strings.Contains(off.Explanation, "by hand") {
		t.Errorf("opt-out: %+v", off)
	}
	if main.Problem == nil || *main.Problem != "careful" || main.Floor == nil || *main.Floor != "256m" || main.Reason != apigen.MemoryLimitDecisionDtoReasonLower || *main.Proposed != "256m" {
		t.Errorf("main: %+v", main)
	}
}

func TestParseDeploymentFileEdges(t *testing.T) {
	for _, c := range []struct {
		name, repo, path, content string
		app, memory               string
		problem                   bool
	}{
		{"unparseable yaml", "r", ".config/qits/deployments.yml", "memory: [unclosed", "r", "", true},
		{"variant keeps repo-variant name", "r", ".config/qits/deployments.blue.yml", "memory: 256m\n", "r-blue", "256m", false},
		{"blank application falls back", "r", ".config/qits/deployments.yml", "application: '  '\n", "r", "", false},
		{"non-string application falls back", "r", ".config/qits/deployments.yml", "application: 12\n", "r", "", false},
		{"null memory is absent", "r", ".config/qits/deployments.yml", "memory: ~\n", "r", "", false},
		{"numeric memory is spelled and checked", "r", ".config/qits/deployments.yml", "memory: 268435456\n", "r", "268435456", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := memlimit.ParseDeploymentFile(c.repo, c.path, c.content)
			if f.Application != c.app || f.Memory != c.memory || (f.Problem != "") != c.problem {
				t.Fatalf("got %+v", f)
			}
		})
	}
}
