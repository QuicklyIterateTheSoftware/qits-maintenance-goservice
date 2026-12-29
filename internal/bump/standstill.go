package bump

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// Bumps that do not open cost nothing and break nothing, so nobody notices (qits-5844). Tick therefore says a
// changed reason in the log once, and when the oldest bump has waited for standstillAlarm it files an issue,
// which it resolves when bumps open again or none waits.
//
// Nothing is stored for it. Since when a bump waits follows from what is stored anyway (waitingSince), so a
// restart does not begin anew. That an issue is there, qits-projects knows: it is found by the start of its
// title, and a lock in the database keeps two processes from filing at the same time.

const (
	// standstillAlarm is how long a bump waits before somebody is told.
	standstillAlarm = 2 * time.Hour
	// purposeAlarm is the same while somebody asked for the cause, as a maintenance of all nodes, which can be
	// forgotten; and for a bump whose request may still be open while qits-release does not say so.
	purposeAlarm = 12 * time.Hour
	// standstillSteady is how long this process has to see a standstill first, so that no passing state is told of.
	standstillSteady = 5 * time.Minute
	// issueRetry is the time between two tries to file or to resolve the issue.
	issueRetry = 2 * time.Minute
	// issueLook is the time between two looks for an issue that another process left open.
	issueLook = time.Hour
	// issueTimeout bounds the calls of one tick to qits-projects.
	issueTimeout = 20 * time.Second

	// issueProject is the project of this service, by its slug.
	issueProject = "qits"
	// issueTitleStart finds the issue again, so only an issue of this kind may have it.
	issueTitleStart = "Automatic dependency updates have waited since "

	reasonMaintenance = "MAINTENANCE"
	reasonNotOffered  = "NOT_OFFERED"
)

// Issues files the issues of qits-projects. *peers.Client is one.
type Issues interface {
	// OpenIssue files an issue in the project with the slug, and answers its qualified id.
	OpenIssue(ctx context.Context, projectSlug, title, description string) (string, error)
	// FindOpenIssue is the qualified id of the open issue whose title starts so, "" when there is none.
	FindOpenIssue(ctx context.Context, titleStart string) (string, error)
	// ResolveIssue resolves it; one that is closed or gone is no error.
	ResolveIssue(ctx context.Context, qualifiedID, reason string) error
}

// standstill is what this process remembers. All of it may be lost.
type standstill struct {
	said       string            // the key of the reason that the log has
	saidFailed map[string]string // the same for each repository whose request does not open
	purposeAt  time.Time         // when the cause was last one that somebody asked for
	seenSince  time.Time         // since when this process sees the standstill, zero while there is none
	told       bool
	issue      string // its qualified id, "" while none is known
	nextFile   time.Time
	nextSettle time.Time
	settleSaid bool // the log has that it could not be resolved
}

// watched is what one tick found.
type watched struct {
	candidates []Candidate
	producers  map[string]string
	refused    []string
	owedSince  map[string]*time.Time
	dec        decision
	failed     map[string]string // why a picked bump was not opened, by repository
}

// wait is one bump that could be under way and is not.
type wait struct {
	repository string
	since      time.Time
	why        string // its own cause, "" when it is that of all
	unsure     bool   // its request may still be open
}

func (w wait) due(now time.Time) bool {
	if w.unsure {
		return now.Sub(w.since) >= purposeAlarm
	}
	return now.Sub(w.since) >= standstillAlarm
}

// sayWhy logs why no bump opens, when that has changed.
func (d *Dispatcher) sayWhy(dec decision, opened bool, failed map[string]string) {
	if d.Log == nil {
		return
	}
	key := ""
	if dec.outcome != "DISPATCH" && dec.outcome != "NOTHING_OWED" {
		key = dec.outcome + " " + dec.key
	}
	if key != d.still.said {
		if key != "" {
			d.Log.Info("no dependency bump opens now", "outcome", dec.outcome, "reason", dec.summary)
		} else {
			d.Log.Info("nothing holds up the dependency bumps any more", "outcome", dec.outcome, "opened", opened)
		}
		d.still.said = key
	}
	if d.still.saidFailed == nil {
		d.still.saidFailed = map[string]string{}
	}
	for _, p := range dec.picks {
		name := p.Candidate.Repository
		why, is := failed[name]
		if !is {
			delete(d.still.saidFailed, name)
			continue
		}
		// What follows a colon is the detail of an error, which can differ each time.
		if key := strings.SplitN(why, ": ", 2)[0]; d.still.saidFailed[name] != key {
			d.Log.Info("the main-only release request is not opened", "repository", name, "reason", why)
			d.still.saidFailed[name] = key
		}
	}
}

// watchStandstill tells of bumps that have waited for too long, and settles that when it is over.
func (d *Dispatcher) watchStandstill(ctx context.Context, now time.Time, w watched) {
	waits, err := d.waits(ctx, w)
	if err != nil {
		if d.Log != nil && ctx.Err() == nil {
			d.Log.Warn("could not find out how long bumps have waited; the next tick does", "error", err)
		}
		return
	}
	if w.dec.onPurpose {
		d.still.purposeAt = now
	}
	var due []wait
	var oldest *wait
	for _, one := range waits {
		if !one.due(now) {
			continue
		}
		due = append(due, one)
		asked := one.why == "" && now.Sub(d.still.purposeAt) < standstillAlarm && now.Sub(one.since) < purposeAlarm
		if oldest == nil && !asked {
			oldest = &one
		}
	}
	switch {
	case len(due) == 0:
		d.still.seenSince = time.Time{}
		over := "Automatic dependency updates start again."
		if w.dec.outcome == "DISABLED" {
			over = "Automatic dependency updates are switched off."
		} else if len(waits) == 0 {
			over = "No automatic dependency update waits any more."
		}
		d.settle(ctx, now, over)
	case oldest == nil:
		d.still.seenSince = time.Time{}
	case d.still.seenSince.IsZero():
		d.still.seenSince = now
	case now.Sub(d.still.seenSince) >= standstillSteady:
		d.tell(ctx, now, *oldest, due, w)
	}
}

// waits are the bumps that nothing but the dispatch keeps from opening, the longest first: those that are READY
// or in a CYCLE, those that wait only for such ones, those that qits-release refused, and those that are held
// only because qits-release does not answer. One that a release carries, or that waits for its next release on
// purpose (NEXT_RELEASE), is none.
func (d *Dispatcher) waits(ctx context.Context, w watched) ([]wait, error) {
	if w.dec.outcome == "DISABLED" {
		return nil, nil
	}
	refused := map[string]string{}
	d.mu.Lock()
	for _, name := range w.refused {
		if why := d.refused[name].why; why != "" {
			refused[name] = why
		}
	}
	d.mu.Unlock()

	ordered := Standing(w.candidates, w.producers)
	asked := make([]string, 0, len(ordered)+len(refused))
	for name := range refused {
		asked = append(asked, name)
	}
	for _, o := range ordered {
		asked = append(asked, o.Candidate.Repository)
		asked = append(asked, producersOf(o.Candidate, w.producers)...)
	}
	if len(asked) == 0 {
		return nil, nil
	}
	rows, err := d.Q.ListBumpProgress(ctx, asked)
	if err != nil {
		return nil, err
	}
	progress := make(map[string]store.ListBumpProgressRow, len(rows))
	for _, r := range rows {
		progress[r.Repository] = r
	}
	dispatched, err := d.Q.ListLastDispatchedByRepository(ctx)
	if err != nil {
		return nil, err
	}
	var lastOpened time.Time
	for _, r := range dispatched {
		lastOpened = latest(lastOpened, r.LastStartedAt)
	}

	var out []wait
	found := map[string]wait{}
	add := func(one wait, c Candidate) {
		found[one.repository] = one
		owed := w.owedSince[one.repository]
		if owed == nil {
			return // not owed for a whole tick yet
		}
		one.since = waitingSince(*owed, c, w.producers, progress)
		if one.why == "" {
			// While bumps open one after the other, the queue is long and nothing stands still.
			one.since = latest(one.since, lastOpened)
		}
		out = append(out, one)
	}
	for name, why := range refused {
		add(wait{repository: name, why: why}, Candidate{Repository: name})
	}
	for _, o := range ordered {
		c := o.Candidate
		switch {
		case o.Reason == "READY" || o.Reason == "CYCLE":
			add(wait{repository: c.Repository, why: w.failed[c.Repository]}, c)
		case c.Unread && len(o.BlockedBy) == 0:
			p := progress[c.Repository]
			add(wait{repository: c.Repository, unsure: p.AskedAt.After(p.FinalizedAt)}, c)
		}
	}
	for more := true; more; {
		more = false
		for _, o := range ordered {
			c := o.Candidate
			if _, is := found[c.Repository]; is || len(o.BlockedBy) == 0 || c.Held && !c.Unread {
				continue
			}
			unsure, all := false, true
			for _, b := range o.BlockedBy {
				blocker, is := found[b]
				all, unsure = all && is, unsure || blocker.unsure
			}
			if all {
				add(wait{repository: c.Repository, unsure: unsure}, c)
				more = true
			}
		}
	}
	slices.SortFunc(out, func(a, b wait) int {
		if by := a.since.Compare(b.since); by != 0 {
			return by
		}
		return strings.Compare(a.repository, b.repository)
	})
	return out, nil
}

// waitingSince is since when a bump could have opened. owed_since alone can be older: it stays while a request of
// somebody else is open, and while an upstream is released first.
func waitingSince(owed time.Time, c Candidate, producers map[string]string, progress map[string]store.ListBumpProgressRow) time.Time {
	own := progress[c.Repository]
	since := latest(owed.UTC(), own.FinalizedAt, own.WithdrawnAt, own.AskedAt)
	for _, name := range producersOf(c, producers) {
		// Only an upstream that had a bump of its own kept this one back.
		if up := progress[name]; name != c.Repository && up.AskedAt.After(owed) {
			since = latest(since, up.FinalizedAt)
		}
	}
	return since
}

// producersOf are the repositories that publish what the candidate's bump takes.
func producersOf(c Candidate, producers map[string]string) []string {
	var out []string
	for _, ch := range withoutPactStates(c.Changes) {
		if name := producerOf(ch, producers); name != "" {
			out = append(out, name)
		}
	}
	return out
}

func producerOf(ch pending.Change, producers map[string]string) string {
	if strings.EqualFold(ch.Ecosystem, version.EcosystemGitlink) {
		return ch.Name
	}
	return producers[strings.ToLower(ch.Ecosystem)+" "+ch.Name]
}

func latest(first time.Time, others ...time.Time) time.Time {
	for _, t := range others {
		if t.After(first) {
			first = t.UTC()
		}
	}
	return first
}

// tell warns once, and files the issue unless it is there.
func (d *Dispatcher) tell(ctx context.Context, now time.Time, oldest wait, due []wait, w watched) {
	title, text := standstillIssue(oldest, due, w)
	if !d.still.told {
		d.still.told = true
		if d.Log != nil {
			d.Log.Warn("dependency bumps stand still", "since", oldest.since, "repository", oldest.repository, "waiting", len(due),
				"outcome", w.dec.outcome, "reason", whyInWords(oldest, w))
		}
	}
	// An issue that somebody closed meanwhile stays closed.
	if d.Issues == nil || d.still.issue != "" || now.Before(d.still.nextFile) {
		return
	}
	d.still.nextFile = now.Add(issueRetry)
	ctx, cancel := context.WithTimeout(ctx, issueTimeout)
	defer cancel()
	err := d.Q.InTx(ctx, func(q *store.Queries) error {
		locked, err := q.TryLockBumpIssue(ctx)
		if err != nil {
			return err
		}
		if !locked { // the other process of a deploy is at it, and the next try finds its issue
			return nil
		}
		if d.still.issue, err = d.Issues.FindOpenIssue(ctx, issueTitleStart); err != nil || d.still.issue != "" {
			return err
		}
		d.still.issue, err = d.Issues.OpenIssue(ctx, issueProject, title, text)
		return err
	})
	if d.still.issue == "" && err != nil && d.Log != nil {
		d.Log.Warn("no issue could be filed for bumps that stand still; it is tried again", "error", err)
	}
}

// settle resolves the issue. One that a process before this one filed is looked for.
func (d *Dispatcher) settle(ctx context.Context, now time.Time, why string) {
	if d.still.told {
		d.still.told = false
		d.still.nextSettle = time.Time{}
		if d.Log != nil {
			d.Log.Info("dependency bumps do not stand still any more", "why", why)
		}
	}
	if d.Issues == nil || now.Before(d.still.nextSettle) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, issueTimeout)
	defer cancel()
	err := func() (err error) {
		if d.still.issue == "" {
			if d.still.issue, err = d.Issues.FindOpenIssue(ctx, issueTitleStart); err != nil || d.still.issue == "" {
				return err
			}
		}
		return d.Issues.ResolveIssue(ctx, d.still.issue, why)
	}()
	if err != nil {
		d.still.nextSettle = now.Add(issueRetry)
		if !d.still.settleSaid && d.Log != nil {
			d.Log.Warn("could not look for the issue of bumps that stood still, or not resolve it; it is tried again, and only the first try says so",
				"issue", d.still.issue, "error", err)
		}
		d.still.settleSaid = true
		return
	}
	d.still.issue, d.still.settleSaid, d.still.nextFile = "", false, time.Time{}
	d.still.nextSettle = now.Add(issueLook)
}

// standstillIssue is the title and the text of the issue.
func standstillIssue(oldest wait, due []wait, w watched) (title, text string) {
	since := oldest.since.UTC().Format("2006-01-02 15:04 UTC")
	const most = 5
	names := make([]string, 0, most+1)
	for i, one := range due {
		if i == most {
			names = append(names, fmt.Sprintf("%d more", len(due)-most))
			break
		}
		names = append(names, one.repository)
	}
	repositories := "one repository"
	if len(due) > 1 {
		repositories = fmt.Sprintf("%d repositories", len(due))
	}
	text = "When a repository of the platform releases a new version, qits-maintenance opens the releases that bring it to the repositories that use it (bumps). " +
		"Some of them do not start.\n\n" +
		"**What stands still:** the automatic dependency updates of " + repositories + ": " + joined(names) + ". They keep older versions until then.\n\n" +
		"**Why:** " + whyInWords(oldest, w) + ".\n\n" +
		"**Since:** " + since + ".\n\n" +
		"**Where to look:** `qits maintenance bumps` says what waits, and what holds it up now. " + whereToLook(oldest, w) + "\n\n" +
		"Nothing is lost: the updates start by themselves once the cause is gone, and this issue is resolved by itself then."
	return issueTitleStart + since + " and do not start", text
}

// whyInWords is the cause for a reader who does not know the dispatch.
func whyInWords(oldest wait, w watched) string {
	switch {
	case oldest.why != "":
		return "the update of " + oldest.repository + " cannot be opened: " + oldest.why
	case w.dec.why != "":
		return w.dec.why
	case w.dec.outcome == "DISPATCH" && len(w.failed) > 0:
		var all []string
		for _, p := range w.dec.picks {
			if why := w.failed[p.Candidate.Repository]; why != "" {
				all = append(all, p.Candidate.Repository+": "+why)
			}
		}
		return "the updates whose turn it is cannot be opened (" + strings.Join(all, "; ") + ")"
	}
	return "qits-release does not say which releases of these repositories are open"
}

func whereToLook(oldest wait, w watched) string {
	switch {
	case oldest.why != "" || w.dec.outcome == "DISPATCH":
		return "The log of qits-maintenance names each change of the reason."
	case w.dec.outcome == "NO_SLOTS":
		text := "`qits targets list` and `qits nodes list` say how the nodes are."
		if strings.Contains(w.dec.key, reasonMaintenance) {
			text += " `qits targets maintenance end` ends a maintenance that is not needed any more."
		}
		return text
	case w.dec.outcome == "CI_BUSY":
		return "`qits release-request list` says which releases run, and `qits targets list` how the nodes are."
	}
	return "`qits deployments list` says whether qits-release runs. If it alone was rolled back, it may be too old for this version of qits-maintenance: " +
		"then roll it forward, or qits-maintenance back too."
}

// closedInWords says why a node takes no release, after its name.
func closedInWords(reason string) string {
	switch reason {
	case reasonMaintenance:
		return "is in maintenance"
	case reasonNotOffered:
		return "has no memory set aside for releases"
	case "AWAY":
		return "is away"
	case "QUARANTINED":
		return "is in quarantine"
	case "UNKNOWN":
		return "does not report its load"
	}
	return "does not take any (" + reason + ")"
}

func noNodeInWords(closed []string) string {
	if len(closed) == 0 {
		return "no node takes a release, as qits-release knows no node"
	}
	return "no node takes a release: " + joined(closed)
}

func joined(parts []string) string {
	if len(parts) < 2 {
		return strings.Join(parts, "")
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// shortened is a message of another service on one line, for a log line or an issue.
func shortened(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return s
}
