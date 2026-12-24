package memlimit_test

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/apigen"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

type files []store.MtDeploymentFile

func (f files) ListDeploymentFiles(context.Context) ([]store.MtDeploymentFile, error) { return f, nil }

type reports memlimit.Report

func (r reports) MemoryReport(_ context.Context, days int) (memlimit.Report, error) {
	if days != memlimit.ReportDays {
		panic("asked for the wrong window")
	}
	return memlimit.Report(r), nil
}

func str(s string) *string { return &s }

func TestServiceDecisions(t *testing.T) {
	rep := memlimit.Report{Days: 11, From: day("2026-12-10"), Until: until, Services: []memlimit.History{
		*artifacts(), *containers(), *githost(),
		{Service: "qits-network-access", LimitBytes: i64(384 * mib), Days: []memlimit.Day{{Day: day("2026-12-19")}}},
	}}
	svc := memlimit.Service{
		Files: files{
			{Repository: "qits-artifacts-goservice", Path: ".config/qits/deployments.yml", Application: "qits-artifacts-goservice", Memory: str("256m"), MemoryLimitEnabled: true},
			{Repository: "qits-containers-service", Path: ".config/qits/deployments.yml", Application: "qits-containers", Memory: str("256m"), MemoryLimitEnabled: true},
			{Repository: "qits-githost-goservice", Path: ".config/qits/deployments.yml", Application: "qits-githost-goservice", Memory: str("256m"), MemoryLimitEnabled: true},
			{Repository: "qits-landing-app", Path: ".config/qits/deployments.yml", Application: "qits-landing", MemoryLimitEnabled: true},
		},
		Reports:   reports(rep),
		NodeBytes: 16379617280, BudgetPercent: 60, MaxLimit: 2048 * mib,
		Clock: func() time.Time { return now },
	}
	ans, err := svc.Decisions(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]apigen.MemoryLimitDecisionDtoReason{
		"qits-artifacts-goservice": apigen.MemoryLimitDecisionDtoReasonRaiseOom,
		"qits-containers":          apigen.MemoryLimitDecisionDtoReasonRaiseSqueezed,
		"qits-githost-goservice":   apigen.MemoryLimitDecisionDtoReasonKeep,
		"qits-landing":             apigen.MemoryLimitDecisionDtoReasonNoLimit,
	}
	if len(ans.Decisions) != len(want) {
		t.Fatalf("decisions = %+v", ans.Decisions)
	}
	for _, d := range ans.Decisions {
		if want[d.Application] != d.Reason {
			t.Errorf("%s = %s, want %s", d.Application, d.Reason, want[d.Application])
		}
	}
	if ans.Window.From != "2026-12-11" || ans.Window.Until != "2026-12-20" {
		t.Errorf("window = %+v", ans.Window)
	}
	if ans.Budget.DeclaredBytes != 768*mib || ans.Budget.AfterRaisesBytes != 1024*mib {
		t.Errorf("budget = %+v", ans.Budget)
	}
	if len(ans.Unclaimed) != 1 || ans.Unclaimed[0].Service != "qits-network-access" {
		t.Errorf("unclaimed = %+v", ans.Unclaimed)
	}

	ans, err = svc.Decisions(context.Background(), "qits-githost-goservice")
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Decisions) != 1 || ans.Decisions[0].Application != "qits-githost-goservice" || len(ans.Unclaimed) != 0 {
		t.Errorf("one repository = %+v", ans)
	}
}
