// Package config reads qits-maintenance-goservice's runtime configuration from
// environment variables, matching the defaults of qits-maintenance-service.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
)

// Config holds the service's runtime settings.
type Config struct {
	Addr            string
	TLSAddr         string
	Domain          string
	Environment     string
	DBRetryDeadline time.Duration
	CallTimeout     time.Duration
	TimeZone        string

	// Peer service origins.
	ProjectsURL    string
	ReleaseURL     string
	GithostURL     string
	DeploymentsURL string
	SystemURL      string
	NodesURL       string // the nodes control service, of the project nodes; it has a landing host of its own
	ArtifactsURL   string
	// DaemonRepository is the qits-artifacts repository of type daemon-binaries
	// whose browse listing the SBOM check reads for a daemon's stored versions
	// (qits-4321; the retired Java service hard-coded "daemons").
	DaemonRepository string
	// ObservabilityURL is qits-observability, whose memory report the
	// memory-limit decisions read (qits-3831).
	ObservabilityURL string

	// Registries and mirrors.
	MavenRegistryURL string
	NPMRegistryURL   string
	OCIRegistryURL   string
	GoRegistryURL    string
	MavenMirrorURL   string
	NPMMirrorURL     string
	GoMirrorURL      string

	// Internal coordinate ownership rules.
	InternalMavenGroups   []string
	InternalNPMScopes     []string
	InternalImagePrefixes []string
	InternalGoPrefixes    []string

	// Schedules & policy.
	AdoptionLatestCache   bool
	AdoptionRefreshEvery  time.Duration
	SbomCheckPendingGrace time.Duration
	SbomCheckFileTickets  bool

	// Bumping policy.
	BumpEnabled          bool
	BumpInternalAuto     bool
	BumpReservePerNode   int
	BumpReleaseStateTTL  time.Duration
	BumpRefusalTTL       time.Duration
	BumpNothingFoundHold time.Duration
	BumpRetryAttempts    int
	BumpRetryBackoff     time.Duration
	BumpChangelogWait    time.Duration
	BumpPollInterval     time.Duration
	BumpQuietHours       string

	// Memory-limit policy (qits-3831). A raise is held when the summed
	// declared limits would pass MemoryLimitBudgetPercent of
	// MemoryLimitNodeBytes, or one limit would pass MemoryLimitMaxBytes.
	MemoryLimitNodeBytes     int64
	MemoryLimitBudgetPercent int
	MemoryLimitMaxBytes      int64
	// The memory-limit triggers (qits-3831, slice 4). MemoryLimitEnabled is
	// the kill switch: false and no check asks qits-release for anything
	// (GET /maintenance/api/memory-limits still answers). A full check runs
	// every MemoryLimitEvery and after each deploy, a second one
	// MemoryLimitRecheckAfter a deploy (when the history gate opens); asks
	// not yet taken and booked checks are retried every MemoryLimitFollowEvery.
	MemoryLimitEnabled      bool
	MemoryLimitEvery        time.Duration
	MemoryLimitRecheckAfter time.Duration
	MemoryLimitFollowEvery  time.Duration

	// Direct ingress (tls: wildcard).
	Ingress IngressConfig
}

// IngressConfig toggles direct-ingress features.
type IngressConfig struct {
	TLS  bool
	Gate bool
	CORS bool
}

// Load reads Config from the process environment.
func Load() (Config, error) {
	domain := strings.TrimSpace(os.Getenv("QITS_DOMAIN"))
	env := envOr("QITS_ENVIRONMENT", "dev")

	peer := func(envKey, label, suffix string) string {
		if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
			return strings.TrimRight(v, "/")
		}
		if domain == "" {
			return ""
		}
		return fmt.Sprintf("https://%s.qits.%s%s", label, domain, suffix)
	}

	// landing is the landing host of another project of the platform.
	landing := func(project string) string {
		if domain == "" {
			return ""
		}
		return "https://" + project + "." + domain
	}

	var goPrefixes []string
	if raw := strings.TrimSpace(os.Getenv("QITS_MAINTENANCE_INTERNAL_GO_PREFIXES")); raw != "" {
		goPrefixes = splitCSV(raw)
	} else if domain != "" {
		goPrefixes = []string{"qits." + domain}
	}

	cfg := Config{
		Addr:            envOr("QITS_ADDR", ":8080"),
		TLSAddr:         envOr("QITS_TLS_ADDR", ":443"),
		Domain:          domain,
		Environment:     env,
		DBRetryDeadline: envDuration("QITS_DB_RETRY_DEADLINE", 15*time.Second),
		CallTimeout:     envDuration("QITS_MAINTENANCE_CALL_TIMEOUT", 60*time.Second),
		TimeZone:        envOr("QITS_MAINTENANCE_TIME_ZONE", "UTC"),

		ProjectsURL:    peer("QITS_MAINTENANCE_TARGETS_PROJECTS_URL", "projects", ""),
		ReleaseURL:     peer("QITS_MAINTENANCE_TARGETS_RELEASE_URL", "release", ""),
		GithostURL:     peer("QITS_MAINTENANCE_TARGETS_GITHOST_URL", "githost", ""),
		DeploymentsURL: peer("QITS_MAINTENANCE_TARGETS_DEPLOYMENTS_URL", "deployments", ""),
		SystemURL:      peer("QITS_MAINTENANCE_TARGETS_SYSTEM_URL", "system", ""),
		NodesURL:       strings.TrimRight(envOr("QITS_MAINTENANCE_TARGETS_NODES_URL", landing("nodes")), "/"),
		ArtifactsURL:   peer("QITS_MAINTENANCE_TARGETS_ARTIFACTS_URL", "registry", ""),

		DaemonRepository: envOr("QITS_MAINTENANCE_ARTIFACTS_DAEMON_REPOSITORY", "daemons"),

		ObservabilityURL: peer("QITS_MAINTENANCE_TARGETS_OBSERVABILITY_URL", "observability", ""),

		MavenRegistryURL: peer("QITS_MAINTENANCE_REGISTRIES_MAVEN_URL", "registry", "/artifacts/maven/maven"),
		NPMRegistryURL:   peer("QITS_MAINTENANCE_REGISTRIES_NPM_URL", "registry", "/artifacts/npm/npm"),
		OCIRegistryURL:   peer("QITS_MAINTENANCE_REGISTRIES_OCI_URL", "registry", "/v2"),
		GoRegistryURL:    peer("QITS_MAINTENANCE_REGISTRIES_GO_URL", "registry", "/artifacts/go/go"),
		MavenMirrorURL:   peer("QITS_MAINTENANCE_MIRROR_MAVEN_URL", "registry", "/artifacts/maven/central"),
		NPMMirrorURL:     peer("QITS_MAINTENANCE_MIRROR_NPM_URL", "registry", "/artifacts/npm/npmjs"),
		GoMirrorURL:      peer("QITS_MAINTENANCE_MIRROR_GO_URL", "registry", "/artifacts/go/golang"),

		InternalMavenGroups:   splitCSV(envOr("QITS_MAINTENANCE_INTERNAL_MAVEN_GROUPS", "eu.wohlben.qits")),
		InternalNPMScopes:     splitCSV(envOr("QITS_MAINTENANCE_INTERNAL_NPM_SCOPES", "@qits")),
		InternalImagePrefixes: splitCSV(envOr("QITS_MAINTENANCE_INTERNAL_IMAGE_PREFIXES", "qits/")),
		InternalGoPrefixes:    goPrefixes,

		AdoptionLatestCache:   envBool("QITS_MAINTENANCE_ADOPTION_LATEST_CACHE", true),
		AdoptionRefreshEvery:  envDuration("QITS_MAINTENANCE_ADOPTION_REFRESH_EVERY", 60*time.Second),
		SbomCheckPendingGrace: envDuration("QITS_MAINTENANCE_SBOM_CHECK_PENDING_GRACE", 24*time.Hour),
		SbomCheckFileTickets:  envBool("QITS_MAINTENANCE_SBOM_CHECK_FILE_TICKETS", true),

		BumpEnabled:          envBool("QITS_MAINTENANCE_BUMP_ENABLED", true),
		BumpInternalAuto:     envBool("QITS_MAINTENANCE_BUMP_INTERNAL_AUTO", true),
		BumpReservePerNode:   envInt("QITS_MAINTENANCE_BUMP_DISPATCH_RESERVE_PER_NODE", 1),
		BumpReleaseStateTTL:  envDuration("QITS_MAINTENANCE_BUMP_DISPATCH_RELEASE_STATE_TTL", 60*time.Second),
		BumpRefusalTTL:       envDuration("QITS_MAINTENANCE_BUMP_DISPATCH_REFUSAL_TTL", 6*time.Hour),
		BumpNothingFoundHold: envDuration("QITS_MAINTENANCE_BUMP_DISPATCH_NOTHING_FOUND_HOLD", 6*time.Hour),
		BumpRetryAttempts:    envInt("QITS_MAINTENANCE_BUMP_DISPATCH_RETRY_ATTEMPTS", 5),
		BumpRetryBackoff:     envDuration("QITS_MAINTENANCE_BUMP_DISPATCH_RETRY_BACKOFF", 30*time.Second),
		BumpChangelogWait:    envDuration("QITS_MAINTENANCE_BUMP_CHANGELOG_WAIT", time.Hour),
		BumpPollInterval:     envDuration("QITS_MAINTENANCE_BUMP_POLL_INTERVAL", 15*time.Second),
		BumpQuietHours:       strings.TrimSpace(os.Getenv("QITS_MAINTENANCE_BUMP_DISPATCH_QUIET_HOURS")),

		// The node default is ubuntu-16gb-fsn1-1's MemTotal as qits-system
		// reported it on 2026-12-20. It is not read from qits-system live:
		// qits-system's golden masters record memoryTotalBytes only as null,
		// which the Go contract kit cannot bind in a pact.
		MemoryLimitNodeBytes:     envSize("QITS_MAINTENANCE_MEMORY_LIMIT_NODE_MEMORY", 16379617280),
		MemoryLimitBudgetPercent: envInt("QITS_MAINTENANCE_MEMORY_LIMIT_BUDGET_PERCENT", 60),
		MemoryLimitMaxBytes:      envSize("QITS_MAINTENANCE_MEMORY_LIMIT_MAX", 2048<<20),
		MemoryLimitEnabled:       envBool("QITS_MAINTENANCE_MEMORY_LIMIT_ENABLED", true),
		MemoryLimitEvery:         envDuration("QITS_MAINTENANCE_MEMORY_LIMIT_EVERY", 6*time.Hour),
		MemoryLimitRecheckAfter:  envDuration("QITS_MAINTENANCE_MEMORY_LIMIT_RECHECK_AFTER", 24*time.Hour),
		MemoryLimitFollowEvery:   envDuration("QITS_MAINTENANCE_MEMORY_LIMIT_FOLLOW_EVERY", time.Minute),

		Ingress: IngressConfig{
			TLS:  envBool("QITS_INGRESS_TLS_ENABLED", true),
			Gate: envBool("QITS_INGRESS_AUTH_ENABLED", true),
			CORS: envBool("QITS_INGRESS_CORS_ENABLED", true),
		},
	}
	return cfg, nil
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envSize(key string, def int64) int64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	b, err := memlimit.ParseSize(v)
	if err != nil {
		return def
	}
	return b
}

func envDuration(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}

func splitCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}
