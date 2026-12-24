package config

import (
	"reflect"
	"testing"
	"time"
)

// keys is every variable Load reads; each test starts from a clean slate.
var keys = []string{
	"QITS_DOMAIN", "QITS_ENVIRONMENT", "QITS_ADDR", "QITS_TLS_ADDR",
	"QITS_DB_RETRY_DEADLINE", "QITS_MAINTENANCE_CALL_TIMEOUT", "QITS_MAINTENANCE_TIME_ZONE",
	"QITS_MAINTENANCE_TARGETS_PROJECTS_URL", "QITS_MAINTENANCE_TARGETS_RELEASE_URL",
	"QITS_MAINTENANCE_TARGETS_GITHOST_URL", "QITS_MAINTENANCE_TARGETS_DEPLOYMENTS_URL",
	"QITS_MAINTENANCE_TARGETS_SYSTEM_URL", "QITS_MAINTENANCE_TARGETS_NODES_URL", "QITS_MAINTENANCE_TARGETS_ARTIFACTS_URL",
	"QITS_MAINTENANCE_TARGETS_OBSERVABILITY_URL", "QITS_MAINTENANCE_ARTIFACTS_DAEMON_REPOSITORY",
	"QITS_MAINTENANCE_REGISTRIES_MAVEN_URL", "QITS_MAINTENANCE_REGISTRIES_NPM_URL",
	"QITS_MAINTENANCE_REGISTRIES_OCI_URL", "QITS_MAINTENANCE_REGISTRIES_GO_URL",
	"QITS_MAINTENANCE_MIRROR_MAVEN_URL", "QITS_MAINTENANCE_MIRROR_NPM_URL", "QITS_MAINTENANCE_MIRROR_GO_URL",
	"QITS_MAINTENANCE_INTERNAL_MAVEN_GROUPS", "QITS_MAINTENANCE_INTERNAL_NPM_SCOPES",
	"QITS_MAINTENANCE_INTERNAL_IMAGE_PREFIXES", "QITS_MAINTENANCE_INTERNAL_GO_PREFIXES",
	"QITS_MAINTENANCE_ADOPTION_LATEST_CACHE", "QITS_MAINTENANCE_ADOPTION_REFRESH_EVERY",
	"QITS_MAINTENANCE_SBOM_CHECK_PENDING_GRACE", "QITS_MAINTENANCE_SBOM_CHECK_FILE_TICKETS",
	"QITS_MAINTENANCE_BUMP_ENABLED", "QITS_MAINTENANCE_BUMP_INTERNAL_AUTO",
	"QITS_MAINTENANCE_BUMP_DISPATCH_RESERVE_PER_NODE", "QITS_MAINTENANCE_BUMP_DISPATCH_RELEASE_STATE_TTL",
	"QITS_MAINTENANCE_BUMP_DISPATCH_REFUSAL_TTL", "QITS_MAINTENANCE_BUMP_DISPATCH_NOTHING_FOUND_HOLD",
	"QITS_MAINTENANCE_BUMP_DISPATCH_RETRY_ATTEMPTS", "QITS_MAINTENANCE_BUMP_DISPATCH_RETRY_BACKOFF",
	"QITS_MAINTENANCE_BUMP_CHANGELOG_WAIT", "QITS_MAINTENANCE_BUMP_POLL_INTERVAL",
	"QITS_MAINTENANCE_BUMP_DISPATCH_QUIET_HOURS",
	"QITS_MAINTENANCE_MEMORY_LIMIT_NODE_MEMORY", "QITS_MAINTENANCE_MEMORY_LIMIT_BUDGET_PERCENT",
	"QITS_MAINTENANCE_MEMORY_LIMIT_MAX", "QITS_MAINTENANCE_MEMORY_LIMIT_ENABLED",
	"QITS_MAINTENANCE_MEMORY_LIMIT_EVERY", "QITS_MAINTENANCE_MEMORY_LIMIT_RECHECK_AFTER",
	"QITS_MAINTENANCE_MEMORY_LIMIT_FOLLOW_EVERY",
	"QITS_INGRESS_TLS_ENABLED", "QITS_INGRESS_AUTH_ENABLED", "QITS_INGRESS_CORS_ENABLED",
}

func clean(t *testing.T) {
	t.Helper()
	for _, k := range keys {
		t.Setenv(k, "")
	}
}

func load(t *testing.T) Config {
	t.Helper()
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestLoadDefaults(t *testing.T) {
	clean(t)
	c := load(t)
	checks := []struct {
		name      string
		got, want any
	}{
		{"Addr", c.Addr, ":8080"},
		{"TLSAddr", c.TLSAddr, ":443"},
		{"Domain", c.Domain, ""},
		{"Environment", c.Environment, "dev"},
		{"DBRetryDeadline", c.DBRetryDeadline, 15 * time.Second},
		{"CallTimeout", c.CallTimeout, 60 * time.Second},
		{"TimeZone", c.TimeZone, "UTC"},
		{"ProjectsURL", c.ProjectsURL, ""},
		{"MavenRegistryURL", c.MavenRegistryURL, ""},
		{"DaemonRepository", c.DaemonRepository, "daemons"},
		{"InternalMavenGroups", c.InternalMavenGroups, []string{"eu.wohlben.qits"}},
		{"InternalNPMScopes", c.InternalNPMScopes, []string{"@qits"}},
		{"InternalImagePrefixes", c.InternalImagePrefixes, []string{"qits/"}},
		{"InternalGoPrefixes", c.InternalGoPrefixes, []string(nil)},
		{"AdoptionLatestCache", c.AdoptionLatestCache, true},
		{"AdoptionRefreshEvery", c.AdoptionRefreshEvery, 60 * time.Second},
		{"SbomCheckPendingGrace", c.SbomCheckPendingGrace, 24 * time.Hour},
		{"SbomCheckFileTickets", c.SbomCheckFileTickets, true},
		{"BumpEnabled", c.BumpEnabled, true},
		{"BumpInternalAuto", c.BumpInternalAuto, true},
		{"BumpReservePerNode", c.BumpReservePerNode, 1},
		{"BumpReleaseStateTTL", c.BumpReleaseStateTTL, 60 * time.Second},
		{"BumpRefusalTTL", c.BumpRefusalTTL, 6 * time.Hour},
		{"BumpNothingFoundHold", c.BumpNothingFoundHold, 6 * time.Hour},
		{"BumpRetryAttempts", c.BumpRetryAttempts, 5},
		{"BumpRetryBackoff", c.BumpRetryBackoff, 30 * time.Second},
		{"BumpChangelogWait", c.BumpChangelogWait, time.Hour},
		{"BumpPollInterval", c.BumpPollInterval, 15 * time.Second},
		{"BumpQuietHours", c.BumpQuietHours, ""},
		{"MemoryLimitNodeBytes", c.MemoryLimitNodeBytes, int64(16379617280)},
		{"MemoryLimitBudgetPercent", c.MemoryLimitBudgetPercent, 60},
		{"MemoryLimitMaxBytes", c.MemoryLimitMaxBytes, int64(2048 << 20)},
		{"MemoryLimitEnabled", c.MemoryLimitEnabled, true},
		{"MemoryLimitEvery", c.MemoryLimitEvery, 6 * time.Hour},
		{"MemoryLimitRecheckAfter", c.MemoryLimitRecheckAfter, 24 * time.Hour},
		{"MemoryLimitFollowEvery", c.MemoryLimitFollowEvery, time.Minute},
		{"Ingress", c.Ingress, IngressConfig{TLS: true, Gate: true, CORS: true}},
	}
	for _, tc := range checks {
		if !reflect.DeepEqual(tc.got, tc.want) {
			t.Errorf("%s = %#v, want %#v", tc.name, tc.got, tc.want)
		}
	}
}

func TestLoadDomainDerivesPeers(t *testing.T) {
	clean(t)
	t.Setenv("QITS_DOMAIN", "  example.test ")
	t.Setenv("QITS_MAINTENANCE_TARGETS_GITHOST_URL", "http://githost:8080///")
	c := load(t)
	want := map[string]string{
		"projects":    c.ProjectsURL,
		"release":     c.ReleaseURL,
		"deployments": c.DeploymentsURL,
		"system":      c.SystemURL,
		"nodes":       c.NodesURL,
		"registry":    c.ArtifactsURL,
		"observabil.": c.ObservabilityURL,
	}
	exp := map[string]string{
		"projects":    "https://projects.qits.example.test",
		"release":     "https://release.qits.example.test",
		"deployments": "https://deployments.qits.example.test",
		"system":      "https://system.qits.example.test",
		"nodes":       "https://nodes.example.test",
		"registry":    "https://registry.qits.example.test",
		"observabil.": "https://observability.qits.example.test",
	}
	for k, got := range want {
		if got != exp[k] {
			t.Errorf("%s = %q, want %q", k, got, exp[k])
		}
	}
	if c.GithostURL != "http://githost:8080" {
		t.Errorf("GithostURL = %q (override must win and lose its trailing slashes)", c.GithostURL)
	}
	for name, p := range map[string][2]string{
		"maven":  {c.MavenRegistryURL, "https://registry.qits.example.test/artifacts/maven/maven"},
		"npm":    {c.NPMRegistryURL, "https://registry.qits.example.test/artifacts/npm/npm"},
		"oci":    {c.OCIRegistryURL, "https://registry.qits.example.test/v2"},
		"go":     {c.GoRegistryURL, "https://registry.qits.example.test/artifacts/go/go"},
		"mmaven": {c.MavenMirrorURL, "https://registry.qits.example.test/artifacts/maven/central"},
		"mnpm":   {c.NPMMirrorURL, "https://registry.qits.example.test/artifacts/npm/npmjs"},
		"mgo":    {c.GoMirrorURL, "https://registry.qits.example.test/artifacts/go/golang"},
	} {
		if p[0] != p[1] {
			t.Errorf("%s = %q, want %q", name, p[0], p[1])
		}
	}
	if !reflect.DeepEqual(c.InternalGoPrefixes, []string{"qits.example.test"}) {
		t.Errorf("InternalGoPrefixes = %v", c.InternalGoPrefixes)
	}
}

func TestLoadGoPrefixesOverrideWinsOverDomain(t *testing.T) {
	clean(t)
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("QITS_MAINTENANCE_INTERNAL_GO_PREFIXES", " a.example , ,b.example")
	if got := load(t).InternalGoPrefixes; !reflect.DeepEqual(got, []string{"a.example", "b.example"}) {
		t.Fatalf("got %v", got)
	}
}

func TestLoadOverrides(t *testing.T) {
	clean(t)
	env := map[string]string{
		"QITS_ENVIRONMENT":                                  "prod",
		"QITS_ADDR":                                         ":9000",
		"QITS_TLS_ADDR":                                     ":9443",
		"QITS_DB_RETRY_DEADLINE":                            "3s",
		"QITS_MAINTENANCE_CALL_TIMEOUT":                     "2m",
		"QITS_MAINTENANCE_TIME_ZONE":                        "Europe/Berlin",
		"QITS_MAINTENANCE_ARTIFACTS_DAEMON_REPOSITORY":      "bins",
		"QITS_MAINTENANCE_INTERNAL_MAVEN_GROUPS":            "a.b, c.d",
		"QITS_MAINTENANCE_INTERNAL_NPM_SCOPES":              "@x",
		"QITS_MAINTENANCE_INTERNAL_IMAGE_PREFIXES":          "p/,q/",
		"QITS_MAINTENANCE_ADOPTION_LATEST_CACHE":            "false",
		"QITS_MAINTENANCE_ADOPTION_REFRESH_EVERY":           "5s",
		"QITS_MAINTENANCE_SBOM_CHECK_PENDING_GRACE":         "1h",
		"QITS_MAINTENANCE_SBOM_CHECK_FILE_TICKETS":          "0",
		"QITS_MAINTENANCE_BUMP_ENABLED":                     "false",
		"QITS_MAINTENANCE_BUMP_INTERNAL_AUTO":               "f",
		"QITS_MAINTENANCE_BUMP_DISPATCH_RESERVE_PER_NODE":   "4",
		"QITS_MAINTENANCE_BUMP_DISPATCH_RELEASE_STATE_TTL":  "1s",
		"QITS_MAINTENANCE_BUMP_DISPATCH_REFUSAL_TTL":        "2s",
		"QITS_MAINTENANCE_BUMP_DISPATCH_NOTHING_FOUND_HOLD": "3s",
		"QITS_MAINTENANCE_BUMP_DISPATCH_RETRY_ATTEMPTS":     "9",
		"QITS_MAINTENANCE_BUMP_DISPATCH_RETRY_BACKOFF":      "4s",
		"QITS_MAINTENANCE_BUMP_CHANGELOG_WAIT":              "5s",
		"QITS_MAINTENANCE_BUMP_POLL_INTERVAL":               "6s",
		"QITS_MAINTENANCE_BUMP_DISPATCH_QUIET_HOURS":        " 22:00-06:00 ",
		"QITS_MAINTENANCE_MEMORY_LIMIT_NODE_MEMORY":         "8g",
		"QITS_MAINTENANCE_MEMORY_LIMIT_BUDGET_PERCENT":      "75",
		"QITS_MAINTENANCE_MEMORY_LIMIT_MAX":                 "512m",
		"QITS_MAINTENANCE_MEMORY_LIMIT_ENABLED":             "false",
		"QITS_MAINTENANCE_MEMORY_LIMIT_EVERY":               "7s",
		"QITS_MAINTENANCE_MEMORY_LIMIT_RECHECK_AFTER":       "8s",
		"QITS_MAINTENANCE_MEMORY_LIMIT_FOLLOW_EVERY":        "9s",
		"QITS_INGRESS_TLS_ENABLED":                          "false",
		"QITS_INGRESS_AUTH_ENABLED":                         "false",
		"QITS_INGRESS_CORS_ENABLED":                         "false",
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	c := load(t)
	checks := []struct {
		name      string
		got, want any
	}{
		{"Environment", c.Environment, "prod"},
		{"Addr", c.Addr, ":9000"},
		{"TLSAddr", c.TLSAddr, ":9443"},
		{"DBRetryDeadline", c.DBRetryDeadline, 3 * time.Second},
		{"CallTimeout", c.CallTimeout, 2 * time.Minute},
		{"TimeZone", c.TimeZone, "Europe/Berlin"},
		{"DaemonRepository", c.DaemonRepository, "bins"},
		{"Groups", c.InternalMavenGroups, []string{"a.b", "c.d"}},
		{"Scopes", c.InternalNPMScopes, []string{"@x"}},
		{"Images", c.InternalImagePrefixes, []string{"p/", "q/"}},
		{"AdoptionLatestCache", c.AdoptionLatestCache, false},
		{"AdoptionRefreshEvery", c.AdoptionRefreshEvery, 5 * time.Second},
		{"SbomCheckPendingGrace", c.SbomCheckPendingGrace, time.Hour},
		{"SbomCheckFileTickets", c.SbomCheckFileTickets, false},
		{"BumpEnabled", c.BumpEnabled, false},
		{"BumpInternalAuto", c.BumpInternalAuto, false},
		{"BumpReservePerNode", c.BumpReservePerNode, 4},
		{"BumpReleaseStateTTL", c.BumpReleaseStateTTL, time.Second},
		{"BumpRefusalTTL", c.BumpRefusalTTL, 2 * time.Second},
		{"BumpNothingFoundHold", c.BumpNothingFoundHold, 3 * time.Second},
		{"BumpRetryAttempts", c.BumpRetryAttempts, 9},
		{"BumpRetryBackoff", c.BumpRetryBackoff, 4 * time.Second},
		{"BumpChangelogWait", c.BumpChangelogWait, 5 * time.Second},
		{"BumpPollInterval", c.BumpPollInterval, 6 * time.Second},
		{"BumpQuietHours", c.BumpQuietHours, "22:00-06:00"},
		{"MemoryLimitNodeBytes", c.MemoryLimitNodeBytes, int64(8 << 30)},
		{"MemoryLimitBudgetPercent", c.MemoryLimitBudgetPercent, 75},
		{"MemoryLimitMaxBytes", c.MemoryLimitMaxBytes, int64(512 << 20)},
		{"MemoryLimitEnabled", c.MemoryLimitEnabled, false},
		{"MemoryLimitEvery", c.MemoryLimitEvery, 7 * time.Second},
		{"MemoryLimitRecheckAfter", c.MemoryLimitRecheckAfter, 8 * time.Second},
		{"MemoryLimitFollowEvery", c.MemoryLimitFollowEvery, 9 * time.Second},
		{"Ingress", c.Ingress, IngressConfig{}},
	}
	for _, tc := range checks {
		if !reflect.DeepEqual(tc.got, tc.want) {
			t.Errorf("%s = %#v, want %#v", tc.name, tc.got, tc.want)
		}
	}
}

func TestLoadMalformedValuesFallBackToDefaults(t *testing.T) {
	clean(t)
	t.Setenv("QITS_DB_RETRY_DEADLINE", "soon")
	t.Setenv("QITS_MAINTENANCE_BUMP_ENABLED", "maybe")
	t.Setenv("QITS_MAINTENANCE_BUMP_DISPATCH_RETRY_ATTEMPTS", "many")
	t.Setenv("QITS_MAINTENANCE_MEMORY_LIMIT_MAX", "huge")
	c := load(t)
	if c.DBRetryDeadline != 15*time.Second {
		t.Errorf("duration = %v", c.DBRetryDeadline)
	}
	if !c.BumpEnabled {
		t.Error("bool should fall back to true")
	}
	if c.BumpRetryAttempts != 5 {
		t.Errorf("int = %d", c.BumpRetryAttempts)
	}
	if c.MemoryLimitMaxBytes != 2048<<20 {
		t.Errorf("size = %d", c.MemoryLimitMaxBytes)
	}
}

func TestSplitCSV(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"", nil},
		{" , ,", nil},
		{"a", []string{"a"}},
		{" a , b,,c ", []string{"a", "b", "c"}},
	} {
		if got := splitCSV(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("splitCSV(%q) = %#v, want %#v", tc.in, got, tc.want)
		}
	}
}
