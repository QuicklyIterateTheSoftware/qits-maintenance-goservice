package inventory_test

import (
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
)

func TestApplicationOf(t *testing.T) {
	for in, want := range map[string]string{
		"":                        "",
		"   ":                     "",
		"qits-ci":                 "qits-ci",
		" registry/qits/qits-ci ": "qits-ci",
	} {
		if got := inventory.ApplicationOf(in); got != want {
			t.Errorf("ApplicationOf(%q) = %q, want %q", in, got, want)
		}
	}
}
