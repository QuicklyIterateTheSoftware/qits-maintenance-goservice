package sbomcheck

import "testing"

// The projects service refuses a ticket without an impetus (qits-4057); the text is the Java one.
func TestTicketImpetus(t *testing.T) {
	got := ticketImpetus("left-pad", "1.0.0", "MISSING")
	want := "left-pad 1.0.0 is in qits-artifacts with no usable SBOM (MISSING)."
	if got != want {
		t.Fatalf("ticketImpetus = %q, want %q", got, want)
	}
}
