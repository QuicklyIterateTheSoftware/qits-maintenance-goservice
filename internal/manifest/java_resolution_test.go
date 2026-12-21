package manifest

import (
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
)

// Ported from the retired Java PendingChangesTest and GroupConfigTest (qits-4301).

// aPinStillCarryingAnExpressionIsNeverPending: the parser classifies a version
// that still carries ${...} as UNRESOLVED, and an UNRESOLVED pin is never
// pending, whatever the registry says.
func TestJavaPendingChanges_APinStillCarryingAnExpressionIsNeverPending(t *testing.T) {
	content := `<project><properties><nested>${undefined.elsewhere}</nested></properties><dependencies>
<dependency><groupId>eu.wohlben.qits</groupId><artifactId>a</artifactId><version>${missing.version}</version></dependency>
<dependency><groupId>eu.wohlben.qits</groupId><artifactId>b</artifactId><version>1.0-${suffix}</version></dependency>
<dependency><groupId>eu.wohlben.qits</groupId><artifactId>c</artifactId><version>${nested}</version></dependency>
</dependencies></project>`
	pins, _ := ParsePom("pom.xml", content, OwnershipRules{MavenGroups: []string{"eu.wohlben.qits"}}, nil)
	if len(pins) != 3 {
		t.Fatalf("pins = %+v", pins)
	}
	for _, p := range pins {
		if p.Kind != pending.KindUnresolved {
			t.Errorf("%s@%s kind = %s, want UNRESOLVED", p.Name, p.Version, p.Kind)
		}
		pin := pending.Pin{Ecosystem: p.Ecosystem, Name: p.Name, Version: p.Version, Kind: p.Kind}
		latest := map[string]pending.Latest{pending.Key(p.Ecosystem, p.Name): {Ecosystem: p.Ecosystem, Name: p.Name, Latest: "2026.1201.1"}}
		if v, ok := pending.NewerVersion(pin, latest); ok {
			t.Errorf("%s@%s pending at %q", p.Name, p.Version, v)
		}
	}
}

func TestJavaGroupConfig(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name    string
		raw     string
		wantErr bool
		bumps   *bool
	}{
		{"dependency-bumps true is carried", "dependency-bumps: true\n", false, &yes},
		{"dependency-bumps false is carried", "dependency-bumps: false\n", false, &no},
		{"an absent switch is unset, not false", "hold: [x]\n", false, nil},
		{"an empty file says what an absent one says", "", false, nil},
		{"a switch that is not a boolean refuses the file", "dependency-bumps: maybe\n", true, nil},
		{"a hold that does not parse refuses the file", "hold:\n  a: b\n", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseMaintenanceConfig(tc.raw)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			switch {
			case tc.bumps == nil && got.DependencyBumps != nil:
				t.Errorf("DependencyBumps = %v, want unset", *got.DependencyBumps)
			case tc.bumps != nil && (got.DependencyBumps == nil || *got.DependencyBumps != *tc.bumps):
				t.Errorf("DependencyBumps = %v, want %v", got.DependencyBumps, *tc.bumps)
			}
		})
	}
}
