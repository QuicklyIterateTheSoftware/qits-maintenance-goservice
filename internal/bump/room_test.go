package bump_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

type fixedRoom bump.CIRoomReading

func (r fixedRoom) ReadCIRoom(context.Context) bump.CIRoomReading { return bump.CIRoomReading(r) }

// Room applies the bump dispatch's rules to another automation's request
// (qits-3831): the quiet hours, a readable qits-release, and at least one
// release node with free memory.
func TestRoomFollowsTheBumpRules(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.OpenDB(t))
	noon := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	d := &bump.Dispatcher{Q: q, Clock: func() time.Time { return noon },
		Cfg: config.Config{TimeZone: "UTC"}}
	node := func(freeMB int) bump.TargetInfo {
		return bump.TargetInfo{TakesRequests: freeMB > 0, AtMost: 3, FreeMB: freeMB}
	}

	if ok, why := d.Room(ctx); ok || !strings.Contains(why, "not configured") {
		t.Fatalf("no qits-release: %v %q", ok, why)
	}
	d.CIRoom = fixedRoom{Readable: false, Error: "qits-release answered 503"}
	if ok, why := d.Room(ctx); ok || !strings.Contains(why, "503") {
		t.Fatalf("unreadable: %v %q", ok, why)
	}
	d.CIRoom = fixedRoom{Readable: true, Targets: []bump.TargetInfo{node(0)}}
	if ok, why := d.Room(ctx); ok || why != "no release room is free" {
		t.Fatalf("no memory free: %v %q", ok, why)
	}
	d.CIRoom = fixedRoom{Readable: true, Targets: []bump.TargetInfo{node(4000)}}
	if ok, why := d.Room(ctx); !ok {
		t.Fatalf("one node with free memory: %q", why)
	}
	d.CIRoom = fixedRoom{Readable: true, Targets: []bump.TargetInfo{
		{Name: "laptop", TakesRequests: true, AtMost: 2, Fits: 1, Running: 0, FreeMB: 6000},
		{Name: "ws-proof", TakesRequests: true, AtMost: 2, Fits: 1, Running: 0, FreeMB: 6000},
	}}
	if ok, why := d.Room(ctx); !ok {
		t.Fatalf("two idle nodes each with free memory: %q", why)
	}
	d.Cfg.BumpQuietHours = "11:00-13:00"
	if ok, why := d.Room(ctx); ok || !strings.Contains(why, "quiet") {
		t.Fatalf("quiet hours: %v %q", ok, why)
	}
}

// While qits-release does not answer nothing is opened, though much is owed, and the
// first tick that reads it again opens what fits (qits-5764): neither a flood nor a
// stop for good.
func TestNoBumpWhileTheRoomIsUnreadable(t *testing.T) {
	ctx := context.Background()
	e := newEstate(t)
	for _, r := range []string{"r0", "r1", "r2", "r3"} {
		e.owes(r, catalog("cat-"+r))
	}
	now := noon
	rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}}
	d := newDispatcher(e, rel, fixedRoom{Error: "qits-release answered 503"}, &now)
	for range 3 {
		if opened, err := d.Tick(ctx); err != nil || len(opened) != 0 || len(rel.opens) != 0 {
			t.Fatalf("unreadable: opened %v, %v", opened, err)
		}
		now = now.Add(15 * time.Second)
	}
	if s := standing(t, d); s.Outcome != "CI_UNREADABLE" || s.Owed != 4 {
		t.Fatalf("standing = %s, %d owed", s.Outcome, s.Owed)
	}
	d.CIRoom = fixedRoom{Readable: true, Targets: []bump.TargetInfo{
		{Name: "laptop", AtMost: 2, Fits: 1, Running: 0},
		{Name: "ws-proof", AtMost: 2, Fits: 1, Running: 0},
	}}
	if opened, err := d.Tick(ctx); err != nil || len(opened) != 2 {
		t.Fatalf("readable again: opened %v, %v", opened, err)
	}
}
