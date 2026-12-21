package inventory_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

const (
	bumpGroup      = "11111111-1111-4111-8111-111111111111"
	bumpAutomation = "22222222-2222-4222-8222-222222222222"
	bumpBlankMode  = "33333333-3333-4333-8333-333333333333"
	bumpOther      = "44444444-4444-4444-8444-444444444444"
)

func seedBumps(t *testing.T) inventory.Service {
	t.Helper()
	pool := testkit.OpenDB(t)
	base := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	exec(t, pool, `INSERT INTO mt_bump (id, repository, group_name, branch, environment, trigger, mode, status, started_at,
			ci_run_id, changes, finished_at, release_request_id, release_state, release_state_at,
			failed_step_index, failed_step_image, failed_step_exit, failure_excerpt)
		VALUES ($1, 'svc-a', 'dependencies', 'maintenance/dependencies', 'dev', 'SCAN', 'GROUP', 'SUCCEEDED', $2,
			' run-1,run-2 ', '[{"ecosystem":"maven","manifestPath":"pom.xml","name":"eu.wohlben.qits:lib","from":"1.0","to":"1.1","location":null}]',
			$3, 'rr-1', 'PENDING', $3, 2, 'golang:1.25', 1, 'FAIL ok')`,
		bumpGroup, base, base.Add(time.Hour))
	exec(t, pool, `INSERT INTO mt_bump (id, repository, group_name, branch, environment, trigger, mode, status, started_at, automation_kind, changes)
		VALUES ($1, 'svc-a', 'automation', 'maintenance/automation', 'dev', 'MANUAL', 'AUTOMATION', 'RUNNING', $2, ' renovate ', 'not json')`,
		bumpAutomation, base.Add(2*time.Hour))
	exec(t, pool, `INSERT INTO mt_bump (id, repository, group_name, branch, environment, trigger, mode, status, started_at, changes)
		VALUES ($1, 'svc-b', 'external', 'maintenance/external', 'dev', 'SCAN', '  ', 'FAILED', $2, 'null')`,
		bumpBlankMode, base.Add(3*time.Hour))
	exec(t, pool, `INSERT INTO mt_bump (id, repository, group_name, branch, environment, trigger, mode, status, started_at, automation_kind)
		VALUES ($1, 'svc-b', 'automation', 'maintenance/automation', 'dev', 'SCAN', 'AUTOMATION', 'REQUESTED', $2, '  ')`,
		bumpOther, base.Add(4*time.Hour))
	return inventory.Service{Q: newService(pool, "").Q}
}

func TestBumpsShapesEveryRowKind(t *testing.T) {
	svc := seedBumps(t)
	ctx := context.Background()

	all, err := svc.Bumps(ctx, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 4 || all[0].ID != bumpOther || all[3].ID != bumpGroup {
		t.Fatalf("newest first, all four: %+v", all)
	}

	byID := map[string]inventory.BumpDTO{}
	for _, b := range all {
		byID[b.ID] = b
	}

	g := byID[bumpGroup]
	if g.Mode != "GROUP" || g.ConfigPath != "ci/src/main/resources/platform-pipelines/maintenance-bump.yml" {
		t.Fatalf("group mode/config: %+v", g)
	}
	if len(g.CIRunIDs) != 2 || g.CIRunIDs[0] != "run-1" || g.CIRunIDs[1] != "run-2" {
		t.Fatalf("ciRunIds: %#v", g.CIRunIDs)
	}
	if len(g.Changes) != 1 || g.Changes[0].To != "1.1" || g.Changes[0].From == nil || *g.Changes[0].From != "1.0" {
		t.Fatalf("changes: %+v", g.Changes)
	}
	if g.Failure == nil || g.Failure.StepIndex == nil || *g.Failure.StepIndex != 2 || g.Failure.ExitCode == nil || *g.Failure.ExitCode != 1 ||
		g.Failure.Image == nil || *g.Failure.Image != "golang:1.25" || g.Failure.Excerpt == nil || *g.Failure.Excerpt != "FAIL ok" {
		t.Fatalf("failure: %+v", g.Failure)
	}
	if g.FinishedAt == nil || g.ReleaseStateAt == nil || g.StartedAt.Location() != time.UTC {
		t.Fatalf("times: %+v", g)
	}

	a := byID[bumpAutomation]
	if a.ConfigPath != "ci/src/main/resources/platform-pipelines/automations/renovate.yml" {
		t.Fatalf("automation config path: %s", a.ConfigPath)
	}
	if a.Changes == nil || len(a.Changes) != 0 || a.CIRunIDs == nil || len(a.CIRunIDs) != 0 || a.Failure != nil {
		t.Fatalf("automation empties: %+v", a)
	}

	blank := byID[bumpBlankMode]
	if blank.Mode != "GROUP" || blank.Changes == nil || len(blank.Changes) != 0 {
		t.Fatalf("blank mode defaults to GROUP and null changes to []: %+v", blank)
	}

	other := byID[bumpOther]
	if other.ConfigPath != "ci/src/main/resources/platform-pipelines/maintenance-bump.yml" {
		t.Fatalf("automation without a kind keeps the bump config: %s", other.ConfigPath)
	}

	onlyA, err := svc.Bumps(ctx, " svc-a ", 1000)
	if err != nil || len(onlyA) != 2 {
		t.Fatalf("filtered: %+v, %v", onlyA, err)
	}
	one, err := svc.Bumps(ctx, "", 1)
	if err != nil || len(one) != 1 {
		t.Fatalf("limited: %+v, %v", one, err)
	}
}

func TestPendingBumpsKeepsInFlightAndAwaitingRelease(t *testing.T) {
	svc := seedBumps(t)
	ctx := context.Background()
	for _, limit := range []int{-1, 9999} {
		p, err := svc.PendingBumps(ctx, limit)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, b := range p.Bumps {
			ids = append(ids, b.ID)
		}
		want := []string{bumpOther, bumpAutomation, bumpGroup}
		if len(ids) != len(want) {
			t.Fatalf("pending: %v", ids)
		}
		for i := range want {
			if ids[i] != want[i] {
				t.Fatalf("pending: %v want %v", ids, want)
			}
		}
	}
}

func TestBumpByID(t *testing.T) {
	svc := seedBumps(t)
	ctx := context.Background()

	b, err := svc.Bump(ctx, " "+bumpAutomation+" ")
	if err != nil || b.ID != bumpAutomation || b.Mode != "AUTOMATION" {
		t.Fatalf("found: %+v, %v", b, err)
	}
	for _, missing := range []string{"not-a-uuid", "99999999-9999-4999-8999-999999999999"} {
		_, err := svc.Bump(ctx, missing)
		var de *inventory.DomainError
		if !errors.As(err, &de) || !errors.Is(err, inventory.ErrNotFound) || de.Error() != "no bump '"+missing+"'" {
			t.Fatalf("%s: %v", missing, err)
		}
	}
}

func TestApplicationOf(t *testing.T) {
	for in, want := range map[string]string{
		"":                        "",
		"   ":                     "",
		"qits-ci":                 "qits-ci",
		" registry/qits/qits-ci ": "qits-ci",
	} {
		if got := inventory.ApplicationOf(in); got != want {
			t.Errorf("ApplicationOf(%q) = %q, want %q", in, got, want)
		}
	}
}
