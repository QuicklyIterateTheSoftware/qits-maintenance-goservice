package bump

import (
	"encoding/json"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
)

func change(name, to string, loc *string) pending.Change {
	return pending.Change{Ecosystem: "docker", ManifestPath: "Dockerfile", Name: name, To: to, Location: loc}
}

func stored(t *testing.T, cs ...pending.Change) string {
	t.Helper()
	b, err := json.Marshal(cs)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSameChanges(t *testing.T) {
	from, arg := "FROM:qits/build-images/node-browser-base", "arg:BROWSER_BASE"
	a := change("qits/build-images/node-browser-base", "2026.1210.1", &from)
	b := change("qits/other", "2026.1210.2", nil)

	cases := []struct {
		name    string
		stored  string
		current []pending.Change
		want    bool
	}{
		{"same lists", stored(t, a, b), []pending.Change{a, b}, true},
		{"order differs", stored(t, a, b), []pending.Change{b, a}, true},
		{"nil location against nil", stored(t, b), []pending.Change{b}, true},
		{"location differs", stored(t, a), []pending.Change{change(a.Name, a.To, &arg)}, false},
		{"location against nil", stored(t, a), []pending.Change{change(a.Name, a.To, nil)}, false},
		{"length differs", stored(t, a), []pending.Change{a, b}, false},
		{"unreadable stored list", "not json", []pending.Change{a}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := sameChanges(c.stored, c.current); got != c.want {
				t.Fatalf("sameChanges = %v, want %v", got, c.want)
			}
		})
	}
}
