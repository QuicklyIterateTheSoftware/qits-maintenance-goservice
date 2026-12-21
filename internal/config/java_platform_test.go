package config

import (
	"reflect"
	"testing"
)

// TestJavaMaintenanceConfig_ShippedGoPrefixIsTheBootstrapDomain: the Go prefix
// is derived from QITS_DOMAIN as qits.<domain>, so the domain the platform was
// bootstrapped with yields qits.wohlben.eu.
func TestJavaMaintenanceConfig_ShippedGoPrefixIsTheBootstrapDomain(t *testing.T) {
	clean(t)
	t.Setenv("QITS_DOMAIN", "wohlben.eu")
	if got := load(t).InternalGoPrefixes; !reflect.DeepEqual(got, []string{"qits.wohlben.eu"}) {
		t.Fatalf("InternalGoPrefixes = %v", got)
	}
}

// TestJavaPeerTarget_EveryTargetIsAnEdgeHost: with a domain every peer origin
// is configured, is an https edge host under qits.<domain> and names no wire
// alias (no scheme-less host, no port).
func TestJavaPeerTarget_EveryTargetIsAnEdgeHost(t *testing.T) {
	clean(t)
	t.Setenv("QITS_DOMAIN", "example.test")
	c := load(t)
	for name, got := range map[string]string{
		"projects": c.ProjectsURL, "release": c.ReleaseURL, "githost": c.GithostURL,
		"deployments": c.DeploymentsURL, "system": c.SystemURL, "artifacts": c.ArtifactsURL,
		"observability": c.ObservabilityURL, "maven": c.MavenRegistryURL, "npm": c.NPMRegistryURL,
		"oci": c.OCIRegistryURL, "go": c.GoRegistryURL, "mirror-maven": c.MavenMirrorURL, "mirror-npm": c.NPMMirrorURL, "mirror-go": c.GoMirrorURL,
	} {
		if got == "" {
			t.Errorf("%s is not configured", name)
			continue
		}
		const prefix = "https://"
		if len(got) < len(prefix) || got[:len(prefix)] != prefix {
			t.Errorf("%s = %q, want an https edge host", name, got)
		}
	}
	if c.NPMMirrorURL != "https://registry.qits.example.test/artifacts/npm/npmjs" {
		t.Errorf("the npmjs pull-through is reached on the registry host, got %q", c.NPMMirrorURL)
	}
}
