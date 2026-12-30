package bump

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// Bumps that do not open cost nothing and break nothing, so nobody notices (qits-5844). Tick therefore says a
// changed reason in the log once, and when the oldest bump has waited for standstillAlarm it files an issue.
// The issue is about the bumps that stood still then, and stays until no bump is due and each of them opened or
// no longer waits, or until nothing has stood still for standstillOver. So it does not come and go with the room
// on the nodes.
//
// Bumps held by an open or in-flight release request (including failed or stalled ones) are intentionally out of
// scope here: release-request monitoring already surfaces them (qits-5886).
//
// Since when a bump waits follows from what is stored anyway (waitingSince), and mt_repository.bump_stuck_since
// remembers when a single repository first failed or went unread, so restarts do not begin anew (qits-5886).
// That an issue is there, qits-projects knows: it is found by the start of its title, and a lock in the database
// keeps two processes from filing at the same time.

const (
	// standstillAlarm is how long a bump waits before somebody is told.
	standstillAlarm = 2 * time.Hour
	// purposeAlarm is the same while somebody asked for the cause, as a maintenance of all nodes, which can be
	// forgotten; and for a bump whose request may still be open while qits-release does not say so.
	purposeAlarm = 12 * time.Hour
	// standstillSteady is how long this process has to see a standstill first, so that no passing state is told of.
	standstillSteady = 5 * time.Minute
	// standstillOver is how long nothing may stand still until it is over although some of the bumps still wait.
	// It is longer than standstillAlarm, so that a queue in which a bump opens now and then keeps its one issue.
	standstillOver = 2 * standstillAlarm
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

// cause is why a bump does not open, for a reader who does not know the dispatch.
type cause struct {
	text    string // our own words, of at most causeMost characters
	detail  string // the message of an error or another service, of any length
	certain bool   // qits-release said no, so nothing has to show that it lasts
}

// whole is the cause with its detail, for the log.
func (c cause) whole() string {
	if c.detail == "" {
		return c.text
	}
	return c.text + " (" + shortened(c.detail, 200) + ")"
}

// stuckOn is what keeps one repository's bump from opening while others may open.
type stuckOn struct {
	cause
	unread      bool // the cause is that its requests cannot be read, which each tick finds out anew
	first, last time.Time
}

// standstill is what this process remembers. All of it may be lost.
type standstill struct {
	said       string             // the key of the reason that the log has
	saidFailed map[string]string  // the same for each repository whose request does not open
	stuck      map[string]stuckOn // by repository, until it opens or no longer waits
	purposeAt  time.Time          // when the cause was last one that somebody asked for
	seenSince  time.Time          // since when this process sees the standstill, zero while there is none
	quietSince time.Time          // since when it sees none, zero while there is one
	about      map[string]bool    // the repositories that stood still when it was told of, nil while it was not
	issue      string             // its qualified id, "" while none is known
	nextFile   time.Time
	nextSettle time.Time
	fileSaid   map[string]bool // the errors of filing that the log has
	settleSaid bool            // the log has that it could not be resolved
}

// watched is what one tick found.
type watched struct {
	candidates []Candidate
	producers  map[string]string
	refused    []string
	owedSince  map[string]*time.Time
	dec        decision
	failed     map[string]cause // why a picked bump was not opened, by repository
}

// wait is one bump that could be under way and is not.
type wait struct {
	repository string
	since      time.Time // what a reader is told: without a cause of its own, since the last bump opened
	waited     time.Time // since when it waits itself
	why        cause     // its own, empty when it is that of all
	due        bool      // it has waited for too long
	// asked: it is due, but the cause is or was just one that somebody asked for.
	asked bool
}

// sayWhy logs why no bump opens, when that has changed.
func (d *Dispatcher) sayWhy(dec decision, opened bool, failed map[string]cause) {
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
		if key := why.text + beforeColon(why.detail); d.still.saidFailed[name] != key {
			d.Log.Info("the main-only release request is not opened", "repository", name, "reason", why.whole())
			d.still.saidFailed[name] = key
		}
	}
}

// watchStandstill tells of bumps that have waited for too long, and settles that when it is over.
func (d *Dispatcher) watchStandstill(ctx context.Context, now time.Time, w watched) {
	waits, err := d.waits(ctx, now, w)
	if err != nil {
		if d.Log != nil && ctx.Err() == nil {
			d.Log.Warn("could not find out how long bumps have waited; the next tick does", "error", err)
		}
		return
	}
	var due []wait
	var oldest *wait
	still := false // one of those that were told of still waits
	for _, one := range waits {
		still = still || d.still.about[one.repository]
		if !one.due {
			continue
		}
		due = append(due, one)
		if oldest == nil && !one.asked {
			oldest = &one
		}
	}
	if len(due) > 0 {
		d.still.quietSince = time.Time{}
	} else if d.still.quietSince.IsZero() {
		d.still.quietSince = now
	}
	if len(due) == 0 {
		d.still.seenSince = time.Time{}
		if !still || now.Sub(d.still.quietSince) >= standstillOver {
			d.settle(ctx, now, waits, overBecause(w, waits))
		}
		return
	}
	if d.still.about != nil {
		about := make(map[string]bool, len(due))
		for _, one := range due {
			about[one.repository] = true
		}
		d.still.about = about
	}
	switch {
	case oldest == nil:
		d.still.seenSince = time.Time{}
	case d.still.seenSince.IsZero():
		d.still.seenSince = now
	case now.Sub(d.still.seenSince) >= standstillSteady:
		d.tell(ctx, now, *oldest, due, w)
	}
}

// overBecause is the reason to resolve the issue with.
func overBecause(w watched, waits []wait) string {
	switch {
	case w.dec.outcome == "DISABLED":
		return "Automatic dependency updates are switched off."
	case len(w.dec.picks) > len(w.failed):
		return "Automatic dependency updates start again."
	case len(waits) == 0:
		return "No automatic dependency update waits any more."
	}
	return "The updates that stood still do not wait any more."
}

// waits are the bumps that nothing but the dispatch keeps from opening, the longest first: those that are READY
// or in a breakable CYCLE, those that wait only for such ones (including non-breakable rings whose external
// blockers wait here), those that qits-release refused, and those that are held only because qits-release does
// not answer. One that an open or in-flight release carries (open/failed release requests are surfaced by
// release-request monitoring and are out of scope for standstill alerts), or that waits for its next release on
// purpose (NEXT_RELEASE), is none, and neither is one that this tick opened.
//
// A bump waits for too long when it and every other has not opened for standstillAlarm, or when it has a cause of
// its own that was found again and again for as long while others opened.
func (d *Dispatcher) waits(ctx context.Context, now time.Time, w watched) ([]wait, error) {
	if w.dec.onPurpose {
		d.still.purposeAt = now
	}
	if w.dec.outcome == "DISABLED" {
		d.still.stuck = nil
		return nil, nil
	}
	refused := map[string]cause{}
	d.mu.Lock()
	for _, name := range w.refused {
		if why := d.refused[name].why; why.text != "" {
			refused[name] = why
		}
	}
	d.mu.Unlock()

	ordered := Standing(w.candidates, w.producers)
	owed := make(map[string]bool, len(w.candidates))
	held := make(map[string]bool)
	for _, c := range owedOf(w.candidates) {
		owed[c.Repository] = true
		if c.Held {
			held[c.Repository] = true
		}
	}
	blockers := computeBlockers(w.candidates, owed, w.producers)
	_, breakable, rings := knotRings(w.candidates, blockers, held)
	asked := make([]string, 0, len(ordered)+len(refused))
	for name := range refused {
		asked = append(asked, name)
	}
	for _, o := range ordered {
		asked = append(asked, o.Candidate.Repository)
		asked = append(asked, producersOf(o.Candidate, w.producers)...)
	}
	if len(asked) == 0 {
		d.still.stuck = nil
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

	justOpened := map[string]bool{}
	for _, p := range w.dec.picks {
		if _, is := w.failed[p.Candidate.Repository]; !is {
			justOpened[p.Candidate.Repository] = true
		}
	}

	var out []wait
	stuck := map[string]stuckOn{} // of those that still wait
	unsure := map[string]bool{}   // by all that wait: whether a request of it may still be open
	add := func(c Candidate, own cause, mayBeOpen bool) {
		name := c.Repository
		unsure[name] = mayBeOpen
		owed := w.owedSince[name]
		if owed == nil {
			return // not owed for a whole tick yet
		}
		on, has := d.still.stuck[name]
		persisted := progress[name].BumpStuckSince
		switch {
		case own.text != "":
			if !has {
				if persisted != nil {
					on.first = persisted.UTC()
				} else {
					on.first = now
					t := now
					_ = d.Q.SetRepositoryBumpStuckSince(ctx, store.SetRepositoryBumpStuckSinceParams{Name: name, BumpStuckSince: &t})
				}
			}
			on.cause, on.unread, on.last = own, c.Unread, now
			has = true
		case on.unread:
			has = false // they can be read again
			if persisted != nil {
				_ = d.Q.SetRepositoryBumpStuckSince(ctx, store.SetRepositoryBumpStuckSinceParams{Name: name, BumpStuckSince: nil})
			}
		}
		if has {
			stuck[name] = on
		}
		limit := standstillAlarm
		if mayBeOpen {
			limit = purposeAlarm
		}
		since := waitingSince(*owed, c, w.producers, progress)
		one := wait{repository: name, since: since, waited: since}
		// While bumps open one after the other, the queue is long and nothing stands still.
		allSince := latest(one.since, lastOpened)
		allDue := now.Sub(allSince) >= limit
		ownDue := has && now.Sub(one.since) >= limit && (on.certain || on.last.Sub(on.first) >= standstillAlarm)
		one.due = allDue || ownDue
		one.asked = one.due && !(has && on.certain) && now.Sub(d.still.purposeAt) < standstillAlarm && now.Sub(allSince) < purposeAlarm
		if has && (on.certain || !allDue || w.dec.why.text == "") {
			one.why = on.cause
		} else {
			one.since = allSince
		}
		out = append(out, one)
	}
	for name, why := range refused {
		add(Candidate{Repository: name}, why, false)
	}
	for _, o := range ordered {
		c := o.Candidate
		switch {
		case justOpened[c.Repository]:
		case o.Reason == "READY" || (o.Reason == "CYCLE" && breakable[c.Repository]):
			add(c, w.failed[c.Repository], false)
		case c.Unread && len(o.BlockedBy) == 0:
			p := progress[c.Repository]
			add(c, cause{text: "qits-release does not say if it has a release open"}, p.AskedAt.After(p.FinalizedAt))
		}
	}
	for more := true; more; {
		more = false
		for _, o := range ordered {
			c := o.Candidate
			if _, is := unsure[c.Repository]; is || justOpened[c.Repository] || len(o.BlockedBy) == 0 || c.Held && !c.Unread {
				continue
			}
			mayBeOpen, all := false, true
			for _, b := range o.BlockedBy {
				blocker, is := unsure[b]
				all, mayBeOpen = all && is, mayBeOpen || blocker
			}
			if !all && o.Reason == "CYCLE" {
				// A non-breakable ring waits on its external blockers: include it only
				// when every external blocker of the ring is itself in unsure (and no
				// member of the ring just opened).
				ring := rings[c.Repository]
				mayBeOpen, all = false, len(ring) > 0
				for y := range ring {
					if justOpened[y] {
						all = false
						break
					}
					for _, b := range blockers[y] {
						if ring[b] {
							continue
						}
						blocker, is := unsure[b]
						all, mayBeOpen = all && is, mayBeOpen || blocker
					}
				}
			}
			if all {
				add(c, cause{}, mayBeOpen)
				more = true
			}
		}
	}
	d.still.stuck = stuck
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
	names := make([]string, 0, len(due))
	about := make(map[string]bool, len(due))
	for _, one := range due {
		names = append(names, one.repository)
		about[one.repository] = true
	}
	lead, why, own := leadOf(oldest, w)
	if d.still.about == nil && d.Log != nil {
		d.Log.Warn("dependency bumps stand still", "since", oldest.since, "repository", lead, "waiting", len(due),
			"repositories", strings.Join(names, ", "), "outcome", w.dec.outcome, "reason", why.whole(), "summary", w.dec.summary)
	}
	d.still.about = about
	// An issue that somebody closed meanwhile stays closed.
	if d.Issues == nil || d.still.issue != "" || now.Before(d.still.nextFile) {
		return
	}
	d.still.nextFile, d.still.nextSettle = now.Add(issueRetry), time.Time{}
	others := len(about)
	if about[lead] {
		others--
	}
	reason := why.text
	if own && others > 0 {
		reason = "for the first, " + reason
	}
	title, text := StandstillIssue(lead, others, oldest.since, reason, why.detail)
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
	if d.still.issue != "" || err == nil {
		return
	}
	if key := beforeColon(err.Error()); !d.still.fileSaid[key] && d.Log != nil {
		d.Log.Warn("no issue could be filed for bumps that stand still; it is tried again, and only another error is logged", "error", err)
		if d.still.fileSaid == nil {
			d.still.fileSaid = map[string]bool{}
		}
		d.still.fileSaid[key] = true
	}
}

// settle resolves the issue. One that a process before this one filed is looked for, and stays while a bump has
// waited for long enough to be meant by it.
func (d *Dispatcher) settle(ctx context.Context, now time.Time, waits []wait, why string) {
	if d.Issues != nil {
		if now.Before(d.still.nextSettle) {
			return
		}
		ctx, cancel := context.WithTimeout(ctx, issueTimeout)
		defer cancel()
		err := func() (err error) {
			if d.still.issue == "" {
				if d.still.issue, err = d.Issues.FindOpenIssue(ctx, issueTitleStart); err != nil || d.still.issue == "" {
					return err
				}
				if d.still.about == nil {
					for _, one := range waits {
						if now.Sub(one.waited) >= standstillAlarm {
							if d.still.about == nil {
								d.still.about = map[string]bool{}
							}
							d.still.about[one.repository] = true
						}
					}
					if d.still.about != nil {
						return nil
					}
				}
			}
			if err = d.Issues.ResolveIssue(ctx, d.still.issue, why); err == nil {
				d.still.issue = ""
			}
			return err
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
		d.still.settleSaid = false
		if d.still.issue != "" {
			return // the one of a process before
		}
		d.still.nextSettle = now.Add(issueLook)
	}
	if d.still.about != nil && d.Log != nil {
		d.Log.Info("dependency bumps do not stand still any more", "why", why)
	}
	d.still.about, d.still.fileSaid, d.still.nextFile = nil, nil, time.Time{}
}

// leadOf is the repository that the issue names, and why its bump does not open. When the oldest one waits for
// another whose turn it is, it is that one. own tells that the cause is of this repository alone.
func leadOf(oldest wait, w watched) (repository string, why cause, own bool) {
	switch {
	case oldest.why.text != "":
		return oldest.repository, oldest.why, true
	case w.dec.why.text != "":
		return oldest.repository, w.dec.why, false
	}
	for _, p := range w.dec.picks {
		if why, is := w.failed[p.Candidate.Repository]; is {
			return p.Candidate.Repository, why, true
		}
	}
	return oldest.repository, cause{text: "qits-release does not say which releases are open"}, false
}

const (
	// issueMost is how many characters (code points) qits-projects takes in the description of an issue. It has no
	// limit for a title.
	issueMost = 280
	// nameMost is how many of a repository's name the issue has, and causeMost how many a cause may have.
	nameMost  = 36
	causeMost = 65
	// detailLeast is how many characters of a detail say anything.
	detailLeast = 8
)

// StandstillIssue is the title and the text of the issue. It is about the repository lead and so many others; why
// is one of the causes here, and detail, which may have any length, gets the room that is left. The whole detail
// and all names are in the log.
func StandstillIssue(lead string, others int, since time.Time, why, detail string) (title, text string) {
	at := since.UTC().Format("2006-01-02 15:04 UTC")
	who := shortened(lead, nameMost)
	switch {
	case others == 1:
		who += " and 1 more repository"
	case others > 1:
		who += fmt.Sprintf(" and %d more repositories", others)
	}
	before := "Automatic dependency updates of " + who + " have not started since " + at + ". Why: " + shortened(why, causeMost)
	const after = ". Look with `qits maintenance bumps`. This issue resolves itself."
	if detail != "" {
		if room := issueMost - utf8.RuneCountInString(before+after) - len(" ()"); room >= detailLeast {
			before += " (" + shortened(detail, room) + ")"
		} else {
			before += " (…)"
		}
	}
	return issueTitleStart + at + " and do not start", before + after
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

func noNodeInWords(closed []string) cause {
	if len(closed) == 0 {
		return cause{text: "qits-release knows no node"}
	}
	return cause{text: "no node takes a release", detail: strings.Join(closed, ", ")}
}

// beforeColon is a message without what follows a colon, which is the detail of an error and can differ each time.
func beforeColon(s string) string { return strings.SplitN(s, ": ", 2)[0] }

// shortened is a text of another service on one line and with at most so many characters. A cut one ends with "…".
func shortened(s string, most int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= most {
		return s
	}
	return strings.TrimRight(string(r[:most-1]), " ,:;(") + "…"
}
