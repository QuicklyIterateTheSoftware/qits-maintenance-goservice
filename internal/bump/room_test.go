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
// (qits-3831): the quiet hours, a readable qits-system, and a free slot
// beyond the per-node reserve.
func TestRoomFollowsTheBumpRules(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.OpenDB(t))
	noon := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	d := &bump.Dispatcher{Q: q, Clock: func() time.Time { return noon },
		Cfg: config.Config{BumpReservePerNode: 1, TimeZone: "UTC"}}
	node := func(free int) bump.TargetInfo {
		return bump.TargetInfo{Connected: true, RequestsAtOnce: 3, RequestsFree: free}
	}

	if ok, why := d.Room(ctx); ok || !strings.Contains(why, "not configured") {
		t.Fatalf("no qits-system: %v %q", ok, why)
	}
	d.CIRoom = fixedRoom{Readable: false, Error: "qits-system answered 503"}
	if ok, why := d.Room(ctx); ok || !strings.Contains(why, "503") {
		t.Fatalf("unreadable: %v %q", ok, why)
	}
	d.CIRoom = fixedRoom{Readable: true, Targets: []bump.TargetInfo{node(1)}}
	if ok, _ := d.Room(ctx); ok {
		t.Fatal("the reserve is all that is free, and there was room")
	}
	d.CIRoom = fixedRoom{Readable: true, Targets: []bump.TargetInfo{node(2)}}
	if ok, why := d.Room(ctx); !ok {
		t.Fatalf("one slot beyond the reserve: %q", why)
	}
	d.Cfg.BumpQuietHours = "11:00-13:00"
	if ok, why := d.Room(ctx); ok || !strings.Contains(why, "quiet") {
		t.Fatalf("quiet hours: %v %q", ok, why)
	}
}
