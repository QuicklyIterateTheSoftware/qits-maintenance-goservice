package bump_test

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
)

// Whatever the names and messages are, qits-projects takes the text, and what is cut has a mark (qits-5844).
func TestStandstillIssueFits(t *testing.T) {
	since := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
	for name := 1; name < 60; name += 3 {
		for _, others := range []int{0, 1, 2, 999} {
			for _, why := range []string{"qits-release knows no node", "for the first, qits-release does not say if it has a release open"} {
				for detail := 0; detail < 300; detail++ {
					said := strings.Repeat("ü", detail)
					_, text := bump.StandstillIssue(strings.Repeat("n", name), others, since, why, said)
					if n := utf8.RuneCountInString(text); n > 280 {
						t.Fatalf("%d characters: %s", n, text)
					}
					if !strings.Contains(text, "Why: "+why) || !strings.HasSuffix(text, ". Look with `qits maintenance bumps`. This issue resolves itself.") {
						t.Fatalf("a sentence is cut: %s", text)
					}
					if detail > 0 && !strings.Contains(text, " ("+said+").") && !strings.Contains(text, "…).") {
						t.Fatalf("cut without a mark: %s", text)
					}
				}
			}
		}
	}
}
