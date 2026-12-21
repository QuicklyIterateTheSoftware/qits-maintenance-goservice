package bump_test

import (
	"reflect"
	"testing"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
)

// cand is a candidate whose changes pin the named maven libraries.
func cand(repo string, held bool, libs ...string) bump.Candidate {
	c := bump.Candidate{Repository: repo, Group: "internal", Held: held}
	for _, l := range libs {
		c.Changes = append(c.Changes, pending.Change{Ecosystem: "maven", Name: l, To: "2"})
	}
	return c
}

func pickNames(ps []bump.Pick) []string {
	out := []string{}
	for _, p := range ps {
		out = append(out, p.Candidate.Repository)
	}
	return out
}

func TestNextUpTo(t *testing.T) {
	producers := map[string]string{
		"maven a-lib": "a", "maven b-lib": "b", "maven c-lib": "c", "maven d-lib": "d", "maven self-lib": "self",
	}
	cases := []struct {
		name       string
		candidates []bump.Candidate
		limit      int
		want       []string
		cycle      bool
	}{
		{"no limit", []bump.Candidate{cand("a", false)}, 0, nil, false},
		{"no candidates", nil, 3, nil, false},
		{"ready ones up to the limit", []bump.Candidate{cand("a", false), cand("b", false), cand("c", false)}, 2, []string{"a", "b"}, false},
		{"held is never picked", []bump.Candidate{cand("a", true), cand("b", false)}, 2, []string{"b"}, false},
		{"own artifact does not block", []bump.Candidate{cand("self", false, "self-lib")}, 1, []string{"self"}, false},
		{"blocked waits on its owed producer", []bump.Candidate{cand("a", false, "b-lib"), cand("b", false)}, 2, []string{"b"}, false},
		{"producer not owed does not block", []bump.Candidate{cand("a", false, "b-lib")}, 1, []string{"a"}, false},
		{"knot is broken at its least-blocked member",
			[]bump.Candidate{cand("a", false, "b-lib", "c-lib"), cand("b", false, "a-lib"), cand("c", false, "a-lib")}, 1, []string{"b"}, true},
		{"a knot through a held repository is not broken",
			[]bump.Candidate{cand("a", false, "b-lib"), cand("b", false, "d-lib"), cand("d", true, "a-lib")}, 2, []string{}, false},
		{"gitlinks name their repository",
			[]bump.Candidate{{Repository: "a", Changes: []pending.Change{{Ecosystem: "GITLINK", Name: "b", To: "sha"}}}, cand("b", false)}, 2, []string{"b"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			picks := bump.NextUpTo(c.candidates, producers, c.limit)
			if c.want == nil {
				if picks != nil {
					t.Fatalf("picks = %+v, want nil", picks)
				}
				return
			}
			if got := pickNames(picks); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("picks = %v, want %v", got, c.want)
			}
			if c.cycle {
				last := picks[len(picks)-1]
				if !last.CycleBroken || !reflect.DeepEqual(last.BlockedBy, []string{"a"}) {
					t.Fatalf("cycle pick = %+v", last)
				}
			}
		})
	}
}

func TestStandingClassifies(t *testing.T) {
	producers := map[string]string{"maven a-lib": "a", "maven b-lib": "b", "maven r-lib": "r", "maven h-lib": "h"}
	candidates := []bump.Candidate{
		cand("r", false),
		cand("h", true),
		cand("blocked", false, "r-lib"),
		cand("waits-on-held", false, "h-lib"),
		cand("a", false, "b-lib"),
		cand("b", false, "a-lib"),
	}
	got := map[string]string{}
	for _, s := range bump.Standing(candidates, producers) {
		got[s.Candidate.Repository] = s.Reason
	}
	want := map[string]string{"r": "READY", "h": "HELD", "blocked": "BLOCKED", "waits-on-held": "BLOCKED", "a": "CYCLE", "b": "CYCLE"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("standing = %v, want %v", got, want)
	}
}

func TestCoversQuietHours(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 12, 20, h, m, 0, 0, time.UTC) }
	cases := []struct {
		name, spec, tz string
		now            time.Time
		want           bool
	}{
		{"empty spec", "  ", "UTC", at(3, 0), false},
		{"inside a day window", "09:00-17:00", "UTC", at(12, 0), true},
		{"end is exclusive", "09:00-17:00", "UTC", at(17, 0), false},
		{"wrapping window late", "22:00-06:00", "UTC", at(23, 30), true},
		{"wrapping window early", "22:00-06:00", "UTC", at(5, 59), true},
		{"wrapping window outside", "22:00-06:00", "UTC", at(12, 0), false},
		{"second of several windows", "01:00-02:00, 11:00-13:00", "UTC", at(12, 0), true},
		{"time zone applies", "12:00-13:00", "Europe/Berlin", at(11, 30), true},
		{"unknown zone falls back to UTC", "12:00-13:00", "Nowhere/Never", at(12, 30), true},
		{"no dash", "1200", "UTC", at(12, 0), false},
		{"leading dash", "-13:00", "UTC", at(12, 0), false},
		{"no colon", "12-13:00", "UTC", at(12, 30), false},
		{"not a number", "aa:00-13:00", "UTC", at(12, 30), false},
		{"hour out of range", "24:00-13:00", "UTC", at(12, 30), false},
		{"minute out of range", "12:60-13:00", "UTC", at(12, 30), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := bump.CoversQuietHours(c.spec, c.tz, c.now); got != c.want {
				t.Fatalf("CoversQuietHours(%q) = %v, want %v", c.spec, got, c.want)
			}
		})
	}
}
