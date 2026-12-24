// Package memtrigger acts on the memory-limit decisions (qits-3831, slice 4):
// on a schedule, after each deploy and again when a deployed version's
// history gate opens, it asks qits-release for the memory-limit automation on
// each repository whose decision proposes a limit that differs and is not
// held. The automation (qits-release-service) then reads the decision and
// commits the memory: edits on the request's rel/<request>/auto/memory-limit.
//
// The ask goes on the repository's open release request when it has one, as
// the bump does (qits-4064); otherwise a main-only LOWEST request is opened
// under the bump dispatch's room rules, and the ask follows once its fold is
// decided. One memory-limit change is pending per repository at a time
// (mt_memory_limit_ask): while its request is open or in flight nothing is
// asked again.
package memtrigger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
)

// Kind is the qits-release automation kind the trigger asks for.
const Kind = "memory-limit"

// Store is what the trigger reads and writes of the service's database.
type Store interface {
	GetRepository(ctx context.Context, name string) (store.MtRepository, error)
	ListDeploymentFiles(ctx context.Context) ([]store.MtDeploymentFile, error)
	GetMemoryLimitAsk(ctx context.Context, repository string) (store.MtMemoryLimitAsk, error)
	ListMemoryLimitAsks(ctx context.Context) ([]store.MtMemoryLimitAsk, error)
	UpsertMemoryLimitAsk(ctx context.Context, arg store.UpsertMemoryLimitAskParams) error
	DeleteMemoryLimitAsk(ctx context.Context, repository string) error
	BookMemoryLimitRecheck(ctx context.Context, arg store.BookMemoryLimitRecheckParams) error
	ListDueMemoryLimitRechecks(ctx context.Context, dueAt time.Time) ([]store.MtMemoryLimitRecheck, error)
	DeleteMemoryLimitRecheck(ctx context.Context, arg store.DeleteMemoryLimitRecheckParams) error
}

// Decider answers the memory-limit decisions of one repository, or all.
type Decider interface {
	Decisions(ctx context.Context, repository string) (memlimit.Answer, error)
}

// AskAnswer is qits-release's answer to the memory-limit ask on a request
// (POST …/release-requests/{requestId}/automations/memory-limit/runs).
type AskAnswer struct {
	// Status is the HTTP status; 0 when qits-release was not reached.
	Status  int
	Message string
}

// Releases is the trigger's view of qits-release.
type Releases interface {
	ListRequests(ctx context.Context, repoID string) bump.RequestListing
	// OpenMainOnly opens (or answers) a LOWEST-priority main-only request.
	OpenMainOnly(ctx context.Context, repoID, branch string) bump.RequestOutcome
	AskMemoryLimit(ctx context.Context, repoID, requestID string) AskAnswer
}

// Room says whether a new release request may be opened now: the bump
// dispatch's quiet hours and release room (bump.Dispatcher.Room).
type Room interface {
	Room(ctx context.Context) (bool, string)
}

// Trigger runs the checks.
type Trigger struct {
	Q        Store
	Decide   Decider
	Releases Releases
	Room     Room
	// Enabled is the kill switch (QITS_MAINTENANCE_MEMORY_LIMIT_ENABLED).
	Enabled bool
	// RecheckAfter is how long after a deploy the second check runs.
	RecheckAfter time.Duration
	Clock        func() time.Time
	Log          *slog.Logger

	mu sync.Mutex // one check at a time: the schedule, deploys and follow-ups share it
}

func (t *Trigger) now() time.Time {
	if t.Clock != nil {
		return t.Clock().UTC()
	}
	return time.Now().UTC()
}

func (t *Trigger) log() *slog.Logger {
	if t.Log != nil {
		return t.Log
	}
	return slog.Default()
}

// Outcome is what one check did for one repository.
type Outcome struct {
	Repository string
	// Action is ASKED, OPENED (a request opened, the ask follows), PENDING
	// (a change is already pending), WAITING (a release is in flight, or the
	// fold is not decided yet), NO_ROOM, REFUSED or FAILED.
	Action    string
	RequestID string // the qualified id, qx-rr-5
	Detail    string
}

// proposal is one application's change, as the ask remembers it.
type proposal struct {
	File        string `json:"file"`
	Application string `json:"application"`
	From        string `json:"from"`
	To          string `json:"to"`
	Reason      string `json:"reason"`
}

// Check decides every repository (repository "") or one, and asks for the
// memory-limit automation where a decision proposes a change. It opens at
// most one new release request per check, so a check never floods the queue.
func (t *Trigger) Check(ctx context.Context, repository, why string) ([]Outcome, error) {
	if !t.Enabled {
		return nil, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	ans, err := t.Decide.Decisions(ctx, repository)
	if err != nil {
		return nil, err
	}
	byRepo := map[string][]proposal{}
	for _, d := range ans.Decisions {
		if d.Proposed == nil || d.HeldBecause != nil || d.Current == nil || *d.Proposed == *d.Current {
			continue
		}
		byRepo[d.Repository] = append(byRepo[d.Repository], proposal{
			File: d.File, Application: d.Application, From: *d.Current, To: *d.Proposed, Reason: d.Reason.String(),
		})
	}
	repos := make([]string, 0, len(byRepo))
	for r := range byRepo {
		repos = append(repos, r)
	}
	sort.Strings(repos)
	opened := false
	var out []Outcome
	for _, repo := range repos {
		o := t.handle(ctx, repo, byRepo[repo], !opened)
		if o.Action == "OPENED" {
			opened = true
		}
		out = append(out, o)
		t.log().Info("memory-limit check", "why", why, "repository", repo, "action", o.Action,
			"requestId", o.RequestID, "detail", o.Detail, "proposals", len(byRepo[repo]))
	}
	return out, nil
}

// handle asks for one repository's proposals.
func (t *Trigger) handle(ctx context.Context, repo string, props []proposal, mayOpen bool) Outcome {
	o := Outcome{Repository: repo}
	row, err := t.Q.GetRepository(ctx, repo)
	if err != nil || row.CatalogID == nil || strings.TrimSpace(*row.CatalogID) == "" {
		o.Action, o.Detail = "FAILED", "the repository has no catalog id yet"
		return o
	}
	switch strings.ToUpper(strings.TrimSpace(row.Status)) {
	case "ABSENT", "UNDECLARED", "ARCHIVED":
		o.Action, o.Detail = "REFUSED", "the repository is "+row.Status
		return o
	}
	catalogID := strings.TrimSpace(*row.CatalogID)
	listing := t.Releases.ListRequests(ctx, catalogID)
	if !listing.Readable {
		o.Action, o.Detail = "WAITING", "qits-release's requests of the repository could not be read"
		return o
	}
	var open *bump.ListedRequest
	inFlight := false
	live := map[string]bool{}
	for i, r := range listing.Requests {
		if r.Open || r.InFlight {
			live[r.ID] = true
		}
		if r.InFlight {
			inFlight = true
		}
		if r.Open && open == nil {
			open = &listing.Requests[i]
		}
	}
	now := t.now()
	propsJSON, _ := json.Marshal(props)

	// One memory-limit change pending per repository: its request still
	// open or in flight holds every new ask, unless it was opened and the
	// ask has not been taken yet, which is retried.
	pending, err := t.Q.GetMemoryLimitAsk(ctx, repo)
	switch {
	case err == nil && live[pending.RequestID]:
		if pending.AskedAt != nil {
			o.Action, o.RequestID, o.Detail = "PENDING", pending.RequestID, "a memory-limit change is already asked on this request"
			return o
		}
		return t.ask(ctx, o, catalogID, pending.RequestID, pending.Opened, string(propsJSON), pending, true)
	case err == nil:
		// Its request ended (finalized, withdrawn, obsolete), or the row is from
		// before qits-4926 and names it by its UUID: decide afresh.
		_ = t.Q.DeleteMemoryLimitAsk(ctx, repo)
	case !errors.Is(err, pgx.ErrNoRows):
		o.Action, o.Detail = "FAILED", err.Error()
		return o
	}

	if open != nil {
		// Join the open request, as the bump does: a fold not decided yet
		// is remembered unasked, and the follow-up asks again.
		return t.ask(ctx, o, catalogID, open.ID, false, string(propsJSON), store.MtMemoryLimitAsk{}, true)
	}
	if inFlight {
		o.Action, o.Detail = "WAITING", "a release of the repository is in flight; its tag is cut"
		return o
	}
	if !mayOpen {
		o.Action, o.Detail = "NO_ROOM", "this check already opened a release request; the next check opens this one"
		return o
	}
	if t.Room != nil {
		if ok, why := t.Room.Room(ctx); !ok {
			o.Action, o.Detail = "NO_ROOM", why
			return o
		}
	}
	branch := "main"
	if row.MainBranch != nil && strings.TrimSpace(*row.MainBranch) != "" {
		branch = strings.TrimSpace(*row.MainBranch)
	}
	res := t.Releases.OpenMainOnly(ctx, catalogID, branch)
	if res.Outcome != "REQUESTED" || res.RequestID == "" {
		o.Action, o.Detail = "FAILED", fmt.Sprintf("opening a main-only request: %s %s", res.Outcome, res.Message)
		if res.Outcome == "REFUSED" {
			o.Action = "REFUSED"
		}
		return o
	}
	if err := t.Q.UpsertMemoryLimitAsk(ctx, store.UpsertMemoryLimitAskParams{
		Repository: repo, RequestID: res.RequestID, Proposals: string(propsJSON), Opened: res.Placement == "CREATED", CreatedAt: now,
	}); err != nil {
		o.Action, o.Detail = "FAILED", err.Error()
		return o
	}
	o.Action, o.RequestID = "OPENED", res.RequestID
	// The fold of a request just opened is usually decided by now: ask at
	// once, and the follow-up retries when it is not.
	asked := t.ask(ctx, o, catalogID, res.RequestID, res.Placement == "CREATED", string(propsJSON),
		store.MtMemoryLimitAsk{Repository: repo, RequestID: res.RequestID, CreatedAt: now}, true)
	if asked.Action == "ASKED" {
		asked.Action = "OPENED"
		asked.Detail = "opened a main-only request and asked for the memory limit on it"
	} else if asked.Action == "WAITING" {
		asked.Action = "OPENED"
	}
	return asked
}

// ask asks qits-release for the memory-limit automation on requestID and
// remembers it. known is a remembered row for the same request.
func (t *Trigger) ask(ctx context.Context, o Outcome, catalogID, requestID string, opened bool, props string, prior store.MtMemoryLimitAsk, known bool) Outcome {
	now := t.now()
	o.RequestID = requestID
	a := t.Releases.AskMemoryLimit(ctx, catalogID, requestID)
	params := store.UpsertMemoryLimitAskParams{
		Repository: o.Repository, RequestID: requestID, Proposals: props, Opened: opened, CreatedAt: now,
	}
	if known {
		params.Attempts = prior.Attempts
	}
	params.Attempts++
	switch {
	case a.Status == http.StatusAccepted || a.Status == http.StatusOK:
		params.AskedAt = &now
		o.Action, o.Detail = "ASKED", "qits-release owes the request's fold a memory-limit run"
	case a.Status == http.StatusConflict && alreadyRuns(a.Message):
		// The kind already runs on this fold, so it was asked before.
		params.AskedAt = &now
		o.Action, o.Detail = "ASKED", a.Message
	case a.Status == 0 || a.Status >= 500 || a.Status == http.StatusTooManyRequests || (a.Status == http.StatusConflict && notDecidedYet(a.Message)):
		msg := strings.TrimSpace(a.Message)
		params.LastError = &msg
		o.Action, o.Detail = "WAITING", "the ask is retried: "+msg
		if !known {
			// Nothing of ours is on that request yet: remember nothing, so
			// the next check asks the request that is open then.
			return o
		}
	default:
		msg := fmt.Sprintf("HTTP %d: %s", a.Status, strings.TrimSpace(a.Message))
		params.LastError = &msg
		o.Action, o.Detail = "REFUSED", msg
		if !known {
			return o
		}
		// A request we opened that refuses the ask (its fold does not deploy,
		// it is no longer open): keep the row so it is not asked again while
		// the request lives; it is dropped when the request ends.
		params.AskedAt = &now
	}
	if err := t.Q.UpsertMemoryLimitAsk(ctx, params); err != nil {
		o.Action, o.Detail = "FAILED", err.Error()
	}
	return o
}

func notDecidedYet(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "not decided yet") || strings.Contains(m, "no fold yet")
}

func alreadyRuns(msg string) bool {
	return strings.Contains(strings.ToLower(msg), "already runs")
}

// Deployed handles a DeploymentActive: it checks the repository that deploys
// the application now, and books a second check RecheckAfter the deploy
// finished, when the new version's history gate opens.
func (t *Trigger) Deployed(ctx context.Context, application string, finishedAt time.Time) error {
	if !t.Enabled {
		return nil
	}
	repo, err := t.repositoryOf(ctx, application)
	if err != nil || repo == "" {
		return err
	}
	if finishedAt.IsZero() {
		finishedAt = t.now()
	}
	after := t.RecheckAfter
	if after <= 0 {
		after = memlimit.Gate
	}
	if err := t.Q.BookMemoryLimitRecheck(ctx, store.BookMemoryLimitRecheckParams{
		Repository: repo,
		DueAt:      finishedAt.UTC().Add(after),
		Reason:     fmt.Sprintf("the history gate of %s's deploy of %s", application, finishedAt.UTC().Format(time.RFC3339)),
	}); err != nil {
		return err
	}
	_, err = t.Check(ctx, repo, "deploy of "+application)
	return err
}

// repositoryOf names the repository whose deployment file declares the
// application; "" when none does.
func (t *Trigger) repositoryOf(ctx context.Context, application string) (string, error) {
	files, err := t.Q.ListDeploymentFiles(ctx)
	if err != nil {
		return "", err
	}
	application = strings.TrimSpace(application)
	for _, f := range files {
		if f.Application == application {
			return f.Repository, nil
		}
	}
	return "", nil
}

// Follow runs the checks that are due (the second check after a deploy)
// and retries the asks qits-release has not taken yet (a request opened
// before its fold was decided). It runs often and is cheap when nothing is
// due.
func (t *Trigger) Follow(ctx context.Context) error {
	if !t.Enabled {
		return nil
	}
	now := t.now()
	due, err := t.Q.ListDueMemoryLimitRechecks(ctx, now)
	if err != nil {
		return err
	}
	for _, r := range due {
		if _, err := t.Check(ctx, r.Repository, r.Reason); err != nil {
			t.log().Warn("the booked memory-limit check failed; it runs again on the next follow-up",
				"repository", r.Repository, "error", err)
			continue
		}
		_ = t.Q.DeleteMemoryLimitRecheck(ctx, store.DeleteMemoryLimitRecheckParams{Repository: r.Repository, DueAt: r.DueAt})
	}
	asks, err := t.Q.ListMemoryLimitAsks(ctx)
	if err != nil {
		return err
	}
	for _, a := range asks {
		if a.AskedAt == nil {
			t.retry(ctx, a)
		}
	}
	return nil
}

// retry asks again on a request the trigger opened before its fold was
// decided. The proposals need no new decision: qits-release reads the
// decision afresh when the kind runs. A request that ended drops the row, and so
// does one the row names by its UUID (before qits-4926).
func (t *Trigger) retry(ctx context.Context, a store.MtMemoryLimitAsk) {
	t.mu.Lock()
	defer t.mu.Unlock()
	row, err := t.Q.GetRepository(ctx, a.Repository)
	if err != nil || row.CatalogID == nil || strings.TrimSpace(*row.CatalogID) == "" {
		return
	}
	catalogID := strings.TrimSpace(*row.CatalogID)
	listing := t.Releases.ListRequests(ctx, catalogID)
	if !listing.Readable {
		return
	}
	for _, r := range listing.Requests {
		if r.ID == a.RequestID && (r.Open || r.InFlight) {
			o := t.ask(ctx, Outcome{Repository: a.Repository}, catalogID, a.RequestID, a.Opened, a.Proposals, a, true)
			t.log().Info("memory-limit ask retried", "repository", a.Repository, "requestId", a.RequestID,
				"action", o.Action, "detail", o.Detail)
			return
		}
	}
	_ = t.Q.DeleteMemoryLimitAsk(ctx, a.Repository)
}
