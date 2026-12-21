package scan_test

// RecordResolvedRelease (qits-4316): the event path's ledger write, with the
// retired Java ReleaseLedgerTest scenarios that the Go port had retired for
// want of a tree read at event time.

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

const releasedSha = "0011223344556677889900aabbccddeeff001122"

func releasedAt(t *testing.T, pool *db.Pool, repo, ver string) time.Time {
	t.Helper()
	var at time.Time
	if err := pool.QueryRow(context.Background(),
		`SELECT occurred_at FROM mt_release WHERE repository = $1 AND version = $2`, repo, ver).Scan(&at); err != nil {
		t.Fatalf("release %s %s: %v", repo, ver, err)
	}
	return at
}

func releaseRows(t *testing.T, pool *db.Pool, repo string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM mt_release WHERE repository = $1`, repo).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// ReleaseLedgerTest.aCallerResolvedShaIsReadDirectlyEvenWhenTheTagWouldAnswer404:
// the commit the event carries is read, the tag is never resolved, and the
// row takes the event's time rather than the moment it was written.
func TestRecordResolvedRelease_ReadsTheCommitDirectlyEvenWhenTheTagWouldAnswer404(t *testing.T) {
	pool := testkit.OpenDB(t)
	gh := &fakeRepo{
		files:    estateFiles(),
		gitlinks: map[string]string{"sub": "sha-sub"},
		held:     map[string]bool{releasedSha: true},
	}
	svc := scan.Service{Q: store.New(pool), GitHost: gh, Ownership: owned}
	event := time.Date(2026, 12, 18, 9, 30, 0, 0, time.UTC)

	if err := svc.RecordResolvedRelease(context.Background(), "qits", "qits-x-service", "2026.1218.93000", releasedSha, event); err != nil {
		t.Fatal(err)
	}
	if len(gh.refs) != 0 {
		t.Errorf("tags resolved = %v, want none: the commit is the event's", gh.refs)
	}
	if !reflect.DeepEqual(gh.treeRefs, []string{releasedSha}) {
		t.Errorf("trees read = %v, want only the released commit", gh.treeRefs)
	}
	sha, pins := releasePins(t, pool, "qits-x-service", "2026.1218.93000")
	if sha != releasedSha {
		t.Errorf("sha = %q", sha)
	}
	want := []relPin{
		{"docker", "alpine", "3.20"},
		{"docker", "postgres", "16"},
		{"docker", "qits/base", "2026.1.1"},
		{"gitlink", "qits-sub", "sha-sub"},
		{"go", "qits.wohlben.eu/qits-lib", "v1.2.3"},
		{"maven", "eu.wohlben.qits:qits-lib", "1.0.0"},
		{"maven", "eu.wohlben.qits:qits-other", "2.0.0"},
		{"npm", "@qits/ui", "3.1.0"},
	}
	if !reflect.DeepEqual(pins, want) {
		t.Errorf("release pins =\n%v\nwant\n%v", pins, want)
	}
	if at := releasedAt(t, pool, "qits-x-service", "2026.1218.93000"); !at.Equal(event) {
		t.Errorf("occurred_at = %v, want the event's %v", at, event)
	}
}

// ReleaseLedgerTest.aCallerResolvedShaThatTheTreeReadDoesNotFindIsThrown, with
// the Go rule this item settled on: a commit the git host does not hold is
// reported as such (the caller logs and settles it), and nothing is recorded.
func TestRecordResolvedRelease_ACommitTheHostDoesNotHoldRecordsNothing(t *testing.T) {
	pool := testkit.OpenDB(t)
	gh := &fakeRepo{files: estateFiles(), held: map[string]bool{}}
	svc := scan.Service{Q: store.New(pool), GitHost: gh, Ownership: owned}

	err := svc.RecordResolvedRelease(context.Background(), "qits", "qits-race-miss", "1.0.0", releasedSha, time.Now())
	if !errors.Is(err, scan.ErrNotHeld) {
		t.Fatalf("err = %v, want ErrNotHeld", err)
	}
	if n := releaseRows(t, pool, "qits-race-miss"); n != 0 {
		t.Errorf("rows = %d, want none", n)
	}
}

// ReleaseLedgerTest.aGitHostThatWillNotAnswerIsLeftToThrow and a manifest the
// tree lists but the host will not serve: both are worth asking again, so
// neither is ErrNotHeld, and nothing is recorded.
func TestRecordResolvedRelease_AnUnreadableTreeIsReturnedToRetry(t *testing.T) {
	ctx := context.Background()
	for name, gh := range map[string]*fakeRepo{
		"tree":     {treeErr: errors.New("githost tree answered 503")},
		"manifest": {files: map[string]string{"go.mod": "module x\n"}, blobErr: map[string]error{"package.json": errors.New("blob 500")}},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testkit.OpenDB(t)
			svc := scan.Service{Q: store.New(pool), GitHost: gh, Ownership: owned}
			err := svc.RecordResolvedRelease(ctx, "qits", "qits-dark-host", "1.0.0", releasedSha, time.Now())
			if err == nil || errors.Is(err, scan.ErrNotHeld) {
				t.Fatalf("err = %v, want an error worth asking again", err)
			}
			if n := releaseRows(t, pool, "qits-dark-host"); n != 0 {
				t.Errorf("rows = %d, want none", n)
			}
		})
	}
}

// ReleaseLedgerTest.recordResolvedRefusesABlankSha, the Go way: a release
// event without a commit is read at its tag (refs/tags/<v>, then the bare
// name), at the event's time.
func TestRecordResolvedRelease_ABlankShaReadsTheTag(t *testing.T) {
	pool := testkit.OpenDB(t)
	gh := &fakeRepo{shas: map[string]string{"refs/tags/1.0.0": "sha-tag"}, files: map[string]string{"go.mod": "module x\nrequire qits.wohlben.eu/qits-lib v1.2.4\n"}}
	svc := scan.Service{Q: store.New(pool), GitHost: gh, Ownership: owned}
	event := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

	if err := svc.RecordResolvedRelease(context.Background(), "qits", "qits-c", "1.0.0", "  ", event); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gh.treeRefs, []string{"sha-tag"}) {
		t.Errorf("trees read = %v", gh.treeRefs)
	}
	if sha, pins := releasePins(t, pool, "qits-c", "1.0.0"); sha != "sha-tag" || len(pins) != 1 {
		t.Errorf("release = %q %v", sha, pins)
	}
	if at := releasedAt(t, pool, "qits-c", "1.0.0"); !at.Equal(event) {
		t.Errorf("occurred_at = %v, want %v", at, event)
	}
}

// ReleaseLedgerTest.aShaGivenButATagTheGitHostDoesNotHoldStillRecordsNothingAndDoesNotThrow,
// and its counterpart: a tag neither spelling of which is held is ErrNotHeld,
// but a git host that could not be asked about refs/tags/<v> is that error,
// even when the bare name answers 404.
func TestRecordResolvedRelease_TagResolutionFailures(t *testing.T) {
	ctx := context.Background()
	notHeld := &fakeRepo{headErr: scan.ErrNotHeld}
	svc := scan.Service{Q: store.New(testkit.OpenDB(t)), GitHost: notHeld}
	if err := svc.RecordResolvedRelease(ctx, "qits", "qits-no-tag", "1.0.0", "", time.Now()); !errors.Is(err, scan.ErrNotHeld) {
		t.Errorf("no tag: %v, want ErrNotHeld", err)
	}

	dark := &darkTagRepo{fakeRepo: fakeRepo{}}
	svc.GitHost = dark
	err := svc.RecordResolvedRelease(ctx, "qits", "qits-no-tag", "1.0.0", "", time.Now())
	if err == nil || errors.Is(err, scan.ErrNotHeld) || !strings.Contains(err.Error(), "503") {
		t.Errorf("unreachable: %v, want the 503", err)
	}
}

// darkTagRepo answers 503 for refs/tags/<v> and 404 for any other ref.
type darkTagRepo struct{ fakeRepo }

func (d *darkTagRepo) HeadSha(_ context.Context, _, _, ref string) (string, error) {
	if strings.HasPrefix(ref, "refs/tags/") {
		return "", errors.New("githost tree answered 503")
	}
	return "", scan.ErrNotHeld
}

func TestRecordResolvedRelease_Unaddressable(t *testing.T) {
	ctx := context.Background()
	if err := (scan.Service{}).RecordResolvedRelease(ctx, "p", "r", "v", "s", time.Now()); !errors.Is(err, scan.ErrNoGitHost) {
		t.Errorf("no githost: %v", err)
	}
	gh := &fakeRepo{}
	for _, args := range [][3]string{{"", "r", "v"}, {"p", " ", "v"}, {"p", "r", ""}} {
		if err := (scan.Service{GitHost: gh}).RecordResolvedRelease(ctx, args[0], args[1], args[2], "s", time.Now()); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	if len(gh.refs)+len(gh.treeRefs) != 0 {
		t.Errorf("githost asked %v %v", gh.refs, gh.treeRefs)
	}
}

// The row and its pins are written together or not at all: a pin the store
// refuses (a name past mt_release_pin's 512 characters) leaves the release
// exactly as the previous record left it, and the error is returned rather
// than dropped (heal.go used to discard it).
func TestRecordResolvedRelease_TheRowAndItsPinsLandTogetherOrNotAtAll(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	gh := &fakeRepo{files: map[string]string{"go.mod": "module x\nrequire qits.wohlben.eu/qits-lib v1.2.3\n"}}
	svc := scan.Service{Q: store.New(pool), GitHost: gh, Ownership: owned}
	first := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	if err := svc.RecordResolvedRelease(ctx, "qits", "qits-atomic", "1.0.0", "sha-1", first); err != nil {
		t.Fatal(err)
	}

	gh.files = map[string]string{"web/package.json": `{"dependencies":{"@qits/ok":"1.0.0","@qits/` + strings.Repeat("x", 600) + `":"1.0.0"}}`}
	err := svc.RecordResolvedRelease(ctx, "qits", "qits-atomic", "1.0.0", "sha-2", first.Add(-time.Hour))
	if err == nil {
		t.Fatal("a pin the store refuses: no error")
	}
	sha, pins := releasePins(t, pool, "qits-atomic", "1.0.0")
	if sha != "sha-1" || !reflect.DeepEqual(pins, []relPin{{"go", "qits.wohlben.eu/qits-lib", "v1.2.3"}}) {
		t.Errorf("after a failed record: %q %v, want the first record untouched", sha, pins)
	}
	if at := releasedAt(t, pool, "qits-atomic", "1.0.0"); !at.Equal(first) {
		t.Errorf("occurred_at = %v, want %v", at, first)
	}
}

// A release happened once: a heal stamps the moment it read the tag, and the
// release's event, replayed later, moves the row back to the release's own
// time. A later write never moves it forward.
func TestRecordResolvedRelease_TheEarliestTimeWins(t *testing.T) {
	pool := testkit.OpenDB(t)
	ctx := context.Background()
	healedAt := time.Date(2026, 12, 20, 20, 52, 55, 0, time.UTC)
	gh := &fakeRepo{shas: map[string]string{"refs/tags/1.0.0": "sha-1"}}
	svc := scan.Service{Q: store.New(pool), GitHost: gh, Clock: func() time.Time { return healedAt }}
	if err := svc.RecordRelease(ctx, "qits", "qits-healed", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if at := releasedAt(t, pool, "qits-healed", "1.0.0"); !at.Equal(healedAt) {
		t.Fatalf("healed occurred_at = %v", at)
	}
	event := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	if err := svc.RecordResolvedRelease(ctx, "qits", "qits-healed", "1.0.0", "sha-1", event); err != nil {
		t.Fatal(err)
	}
	if at := releasedAt(t, pool, "qits-healed", "1.0.0"); !at.Equal(event) {
		t.Errorf("after the event: %v, want %v", at, event)
	}
	if err := svc.RecordRelease(ctx, "qits", "qits-healed", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if at := releasedAt(t, pool, "qits-healed", "1.0.0"); !at.Equal(event) {
		t.Errorf("after a later heal: %v, want %v", at, event)
	}
}
