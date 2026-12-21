package manifest

import (
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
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

// TestJavaGroupConfig_RetiredGroupsAndIgnore ports GroupConfigTest's retired
// groups key and covers the ignore list (qits-4318).
func TestJavaGroupConfig_RetiredGroupsAndIgnore(t *testing.T) {
	t.Run("aRetiredGroupsKeyIsIgnoredAndTheSplitStands", func(t *testing.T) {
		got, err := ParseMaintenanceConfig("groups:\n  - name: qits\n    mode: grouped\n    deps: ['eu.wohlben.qits:*']\n")
		if err != nil || len(got.Holds) != 0 || len(got.Ignore) != 0 {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
	t.Run("aGroupsKeyThatUsedToBeInvalidIsIgnoredToo", func(t *testing.T) {
		for _, raw := range []string{"groups: nope\n", "groups: [1, [2], x]\n", "groups: {a: b}\n", "groups:\n  - name: [a]\n    deps: 7\n"} {
			if _, err := ParseMaintenanceConfig(raw); err != nil {
				t.Errorf("%q: %v", raw, err)
			}
		}
	})
	t.Run("aHoldSitsBesideIgnoreAndARetiredGroupsKey", func(t *testing.T) {
		no := false
		got, err := ParseMaintenanceConfig("groups: nope\nhold: [' left-pad ', '']\nignore: [npm]\ndependency-bumps: false\n")
		if err != nil || !reflect.DeepEqual(got.Holds, []string{"left-pad"}) || !reflect.DeepEqual(got.Ignore, []string{version.EcosystemNPM}) ||
			got.DependencyBumps == nil || *got.DependencyBumps != no {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
	t.Run("ignoreStillAppliesBesideARetiredGroupsKey", func(t *testing.T) {
		got, err := ParseMaintenanceConfig("ignore: [docker]\ngroups:\n  - name: x\n")
		if err != nil || !reflect.DeepEqual(got.Ignore, []string{version.EcosystemDocker}) {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
	t.Run("several ecosystems, any case, deduplicated", func(t *testing.T) {
		got, err := ParseMaintenanceConfig("ignore: [Maven, ' NPM ', go, maven, Docker, GITLINK]\n")
		want := []string{version.EcosystemMaven, version.EcosystemNPM, version.EcosystemGo, version.EcosystemDocker, version.EcosystemGitlink}
		if err != nil || !reflect.DeepEqual(got.Ignore, want) {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
	t.Run("nothing said ignores nothing", func(t *testing.T) {
		for _, raw := range []string{"hold: [x]\n", "ignore:\n", "ignore: []\n", "ignore: ~\n"} {
			got, err := ParseMaintenanceConfig(raw)
			if err != nil || len(got.Ignore) != 0 {
				t.Errorf("%q: %+v, %v", raw, got, err)
			}
		}
	})
	for name, tc := range map[string]struct{ raw, want string }{
		"an unknown ecosystem refuses":        {"ignore: [cobol]\n", "names an unknown ecosystem 'cobol' (maven, npm, go, docker, gitlink)"},
		"a blank entry refuses":               {"ignore: ['  ']\n", "must be a list of non-empty ecosystem names"},
		"a non-string entry refuses":          {"ignore: [{a: b}]\n", "must be a list of non-empty ecosystem names"},
		"a numeric entry refuses":             {"ignore: [7]\n", "must be a list of non-empty ecosystem names"},
		"ignore that is not a list refuses":   {"ignore: npm\n", "`ignore` in .config/qits/maintenance.yml must be a list"},
		"a root that is not a mapping":        {"- hold\n- ignore\n", ".config/qits/maintenance.yml is not a mapping of hold, ignore, dependency-bumps, dependency-bumps-reason and memory-limit"},
		"a scalar root is not a mapping":      {"hello\n", "is not a mapping of hold, ignore"},
		"broken yaml is a sentence naming it": {"hold: [a\n", ".config/qits/maintenance.yml does not parse: "},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseMaintenanceConfig(tc.raw)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
	t.Run("only comments is the zero value", func(t *testing.T) {
		got, err := ParseMaintenanceConfig("# nothing here\n")
		if err != nil || !reflect.DeepEqual(got, MaintenanceFile{}) {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
}
