package version_test

import (
	"reflect"
	"sort"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// TestJavaCalver_Order ports the Java CalverTest ordering scenarios that
// TestCompareCalver does not already state.
func TestJavaCalver_Order(t *testing.T) {
	cases := []struct {
		name string
		a, b string
		want int
	}{
		{"a later time of day is newer though it sorts first as text", "2026.1007.61854", "2026.1007.171656", -1},
		{"a later month is newer though it is shorter", "2026.1006.10000", "2026.919.40352", 1},
		{"equal versions compare equal", "2026.1204.81632", "2026.1204.81632", 0},
		{"zero padding compares equal", "2026.0919.040352", "2026.919.40352", 0},
		{"a non-calver string sorts below every release", "main-SNAPSHOT", "2026.101.0", -1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := version.CompareCalver(c.a, c.b); got != c.want {
				t.Fatalf("CompareCalver(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
			}
			if got := version.CompareCalver(c.b, c.a); got != -c.want {
				t.Fatalf("CompareCalver(%q, %q) = %d, want %d", c.b, c.a, got, -c.want)
			}
		})
	}
}

// TestJavaCalver_TheOrderSortsAListOldestFirst: the calver order sorts a list
// of releases oldest first, numerically rather than as text.
func TestJavaCalver_TheOrderSortsAListOldestFirst(t *testing.T) {
	got := []string{"2026.1007.171656", "2026.919.40352", "2026.1007.61854", "2025.1231.235959", "2026.1101.1"}
	sort.Slice(got, func(i, j int) bool { return version.CompareCalver(got[i], got[j]) < 0 })
	want := []string{"2025.1231.235959", "2026.919.40352", "2026.1007.61854", "2026.1007.171656", "2026.1101.1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sorted = %v, want %v", got, want)
	}
}
