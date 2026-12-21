package manifest

import (
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
)

// TestJavaMaintenanceConfig_GoModuleOwnership: a module at or below the
// configured prefix is internal; a path that is not a valid module path never is.
func TestJavaMaintenanceConfig_GoModuleOwnership(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"qits.wohlben.eu/qits-system-golib", pending.KindInternal},
		{"qits.wohlben.eu/a/b/v2", pending.KindInternal},
		{"qits.wohlben.eu", pending.KindInternal},
		{"qits.wohlben.eux/lib", pending.KindExternal},
		{"qits.wohlben.eu.evil/lib", pending.KindExternal},
		{"", pending.KindExternal},
		{" ", pending.KindExternal},
		{"not a module path", pending.KindExternal},
		{"qits.wohlben.eu\n/lib", pending.KindExternal},
	} {
		if got := allRules.Classify("go", tc.name); got != tc.want {
			t.Errorf("Classify(go, %q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestJavaMaintenanceConfig_ThreeNameRulesAndGitlink: the maven/npm/docker
// rules split internal from external and a gitlink is internal whatever it is named.
func TestJavaMaintenanceConfig_ThreeNameRulesAndGitlink(t *testing.T) {
	for _, tc := range []struct{ eco, name, want string }{
		{"maven", "eu.wohlben.qits.x:lib", pending.KindInternal},
		{"maven", "com.example:lib", pending.KindExternal},
		{"npm", "@qits/ui", pending.KindInternal},
		{"npm", "@other/ui", pending.KindExternal},
		{"docker", "qits/app", pending.KindInternal},
		{"docker", "library/app", pending.KindExternal},
		{"gitlink", "", pending.KindInternal},
		{"gitlink", "components/anything", pending.KindInternal},
		{"gitlink", "@other/ui", pending.KindInternal},
	} {
		if got := allRules.Classify(tc.eco, tc.name); got != tc.want {
			t.Errorf("Classify(%s, %q) = %q, want %q", tc.eco, tc.name, got, tc.want)
		}
	}
}
