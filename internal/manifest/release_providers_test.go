package manifest

import (
	"reflect"
	"testing"
)

func TestParseReleaseProviders(t *testing.T) {
	cases := []struct {
		name         string
		raw          string
		wantProvider string
		wantFormer   []string
		wantNames    []string
		wantProblem  bool
	}{
		{
			name:         "no file defaults to the repository itself",
			raw:          "",
			wantProvider: "qits-x-goservice",
			wantNames:    []string{"qits-x-goservice"},
		},
		{
			name:         "contracts without provider defaults to the repository itself",
			raw:          "contracts:\n  pacts:\n    qits-y-service: { packages: [maven] }\n",
			wantProvider: "qits-x-goservice",
			wantNames:    []string{"qits-x-goservice"},
		},
		{
			name: "provider keeps a retired repository's name (qits-idp-goservice)",
			raw: "contracts:\n  application: qits-idp\n  provider: qits-idp-service\n" +
				"  pacts:\n    qits-events-service: { packages: [maven] }\n",
			wantProvider: "qits-idp-service",
			wantNames:    []string{"qits-idp-service"},
		},
		{
			name: "former providers (qits-projects-goservice)",
			raw: "contracts:\n  provider: qits-x-goservice\n" +
				"  former-providers: [qits-x-service, qits-x-service, ' qits-old ']\n",
			wantProvider: "qits-x-goservice",
			wantFormer:   []string{"qits-old", "qits-x-service"},
			wantNames:    []string{"qits-old", "qits-x-goservice", "qits-x-service"},
		},
		{
			name:         "a single former provider written as a scalar",
			raw:          "contracts:\n  former-providers: qits-x-service\n",
			wantProvider: "qits-x-goservice",
			wantFormer:   []string{"qits-x-service"},
			wantNames:    []string{"qits-x-goservice", "qits-x-service"},
		},
		{
			name:         "invalid yaml still claims itself",
			raw:          "contracts: [\n",
			wantProvider: "qits-x-goservice",
			wantNames:    []string{"qits-x-goservice"},
			wantProblem:  true,
		},
		{
			name:         "provider that is not a string",
			raw:          "contracts:\n  provider: [a, b]\n",
			wantProvider: "qits-x-goservice",
			wantNames:    []string{"qits-x-goservice"},
			wantProblem:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseReleaseProviders(tc.raw, "qits-x-goservice")
			if got.Provider != tc.wantProvider {
				t.Errorf("provider = %q, want %q", got.Provider, tc.wantProvider)
			}
			if !reflect.DeepEqual(got.FormerProviders, tc.wantFormer) {
				t.Errorf("former = %v, want %v", got.FormerProviders, tc.wantFormer)
			}
			if !reflect.DeepEqual(got.Names(), tc.wantNames) {
				t.Errorf("names = %v, want %v", got.Names(), tc.wantNames)
			}
			if (got.Problem != "") != tc.wantProblem {
				t.Errorf("problem = %q, want problem %v", got.Problem, tc.wantProblem)
			}
		})
	}
}
