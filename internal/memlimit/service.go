package memlimit

import (
	"context"
	"sort"
	"strings"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// ReportDays is the window asked of qits-observability: the ten full days a
// lowering needs, and today.
const ReportDays = QuietDays + 1

// ReportReader reads qits-observability's memory report.
type ReportReader interface {
	MemoryReport(ctx context.Context, days int) (Report, error)
}

// FileLister lists the deployment files the scan recorded.
type FileLister interface {
	ListDeploymentFiles(ctx context.Context) ([]store.MtDeploymentFile, error)
}

// Service answers GET /maintenance/api/memory-limits: the decision for every
// application a repository deploys. It proposes and writes nothing; it is the
// dry run the memory-limit automation will act on (qits-3831).
type Service struct {
	Files   FileLister
	Reports ReportReader
	// NodeBytes, BudgetPercent and MaxLimit bound raises (see Budget).
	NodeBytes     int64
	BudgetPercent int
	MaxLimit      int64
	Clock         func() time.Time
}

// Unclaimed is a service qits-observability measures that no repository's
// deployment file declares: a retired service still in the window, or one
// the scan has not read yet. It is reported, never proposed.
type Unclaimed struct {
	Service             string `json:"service"`
	LimitBytes          *int64 `json:"limitBytes"`
	PeakBytes           *int64 `json:"peakBytes"`
	WorkingSetPeakBytes *int64 `json:"workingSetPeakBytes"`
	LastDay             string `json:"lastDay"`
}

// Answer is the decisions answer.
type Answer struct {
	EvaluatedAt string      `json:"evaluatedAt"`
	Window      Window      `json:"window"`
	Budget      Budget      `json:"budget"`
	Decisions   []Decision  `json:"decisions"`
	Unclaimed   []Unclaimed `json:"unclaimed"`
}

func (s Service) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}

// Decisions decides every recorded application, applies the budget across all
// of them, and answers those of repository alone when it is not empty.
func (s Service) Decisions(ctx context.Context, repository string) (Answer, error) {
	return s.DecisionsOf(ctx, repository, "")
}

// DecisionsOf is Decisions for one application too. What is unclaimed has no
// repository: with repository that list is empty.
func (s Service) DecisionsOf(ctx context.Context, repository, application string) (Answer, error) {
	files, err := s.Files.ListDeploymentFiles(ctx)
	if err != nil {
		return Answer{}, err
	}
	report, err := s.Reports.MemoryReport(ctx, ReportDays)
	if err != nil {
		return Answer{}, err
	}
	now := s.now()
	ds := DecideAll(files, report, now)
	budget := NewBudget(s.NodeBytes, s.BudgetPercent, s.MaxLimit)
	ApplyBudget(ds, &budget)

	claimed := map[string]bool{}
	for _, f := range files {
		claimed[f.Application] = true
	}
	ans := Answer{
		EvaluatedAt: now.Format(time.RFC3339),
		Window: Window{
			From:  report.Until.AddDate(0, 0, -(RaiseWindowDays - 1)).Format(dayLayout),
			Until: report.Until.Format(dayLayout),
		},
		Budget:    budget,
		Decisions: []Decision{},
		Unclaimed: []Unclaimed{},
	}
	repository, application = strings.TrimSpace(repository), strings.TrimSpace(application)
	for _, d := range ds {
		if (repository == "" || d.Repository == repository) && (application == "" || d.Application == application) {
			ans.Decisions = append(ans.Decisions, d)
		}
	}
	if repository == "" {
		for _, h := range report.Services {
			if claimed[h.Service] || application != "" && h.Service != application {
				continue
			}
			u := Unclaimed{Service: h.Service, LimitBytes: h.LimitBytes, PeakBytes: h.PeakBytes, WorkingSetPeakBytes: h.WorkingSetPeakBytes}
			if n := len(h.Days); n > 0 {
				u.LastDay = h.Days[n-1].Day.Format(dayLayout)
			}
			ans.Unclaimed = append(ans.Unclaimed, u)
		}
	}
	return ans, nil
}

// DecideAll is the rule over every recorded deployment file, ordered by
// repository and file.
func DecideAll(files []store.MtDeploymentFile, report Report, now time.Time) []Decision {
	out := make([]Decision, 0, len(files))
	for _, f := range files {
		in := Input{
			Repository:  f.Repository,
			File:        f.Path,
			Application: f.Application,
			Disabled:    !f.MemoryLimitEnabled,
			History:     report.Service(f.Application),
			Until:       report.Until,
			Now:         now,
		}
		if f.MemoryLimitReason != nil {
			in.DisabledReason = *f.MemoryLimitReason
		}
		if f.Memory != nil {
			in.Declared = *f.Memory
			if b, err := ParseSize(*f.Memory); err == nil {
				in.Current = &b
			}
		}
		if f.Floor != nil {
			if b, err := ParseSize(*f.Floor); err == nil {
				in.Floor = b
			}
		}
		d := Decide(in)
		d.Problem = f.Problem
		out = append(out, d)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Repository != out[j].Repository {
			return out[i].Repository < out[j].Repository
		}
		return out[i].File < out[j].File
	})
	return out
}
