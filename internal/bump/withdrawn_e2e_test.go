package bump_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bus"
)

// TestAWithdrawalTheBusRecordsIsWhatTheTickReads: a request the tick opened,
// then withdrawn as qits-release announces it on ReleaseRequestStateChanged
// and recorded by maintenance-release-released, holds the repository on the
// next tick when the fold was empty and frees it when a person withdrew it
// (qits-4317). The write and the read meet.
func TestAWithdrawalTheBusRecordsIsWhatTheTickReads(t *testing.T) {
	for reason, opens := range map[string]int{emptyFold: 0, "Withdrawn by alice": 1} {
		t.Run(reason, func(t *testing.T) {
			e := newEstate(t)
			e.owes("app", catalog("cat-app"))
			rel := &scripted{mainOnly: bump.RequestOutcome{Outcome: "REQUESTED"}, listings: map[string]bump.RequestListing{}}
			now := noon
			d := newDispatcher(e, rel, slots(4), &now)
			id := onlyOpened(t, d)

			payload, _ := json.Marshal(map[string]any{
				"releaseRequestId": id, "repoId": "cat-app", "repoName": "app", "state": "WITHDRAWN",
				"previousState": "FOLDED", "branches": []string{"main"}, "detail": reason,
				"changedAt": noon.Add(time.Minute).Format(time.RFC3339Nano),
			})
			var handled bool
			for _, l := range bus.Listeners(bus.Deps{Q: e.q}) {
				if l.ConsumerID == bus.ConsumerReleaseReleased {
					if err := l.Handle(context.Background(), nil, eventstream.Frame{ID: "e-1",
						Name: "ReleaseRequestStateChanged", Payload: string(payload)}); err != nil {
						t.Fatal(err)
					}
					handled = true
				}
			}
			if !handled {
				t.Fatal("no maintenance-release-released listener")
			}

			now = noon.Add(2 * time.Minute)
			opened, err := d.Tick(context.Background())
			if err != nil || len(opened) != opens || len(rel.opens) != 1+opens {
				t.Fatalf("second tick opened %v (asks %d), %v; want %d", opened, len(rel.opens), err, opens)
			}
		})
	}
}
