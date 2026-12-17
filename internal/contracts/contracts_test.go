package contracts_test

import (
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/server"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// TestOpenAPI verifies that every operation in docs/openapi.yml is routed by
// server.Register and every routed method is documented.
func TestOpenAPI(t *testing.T) {
	contracts.CheckOpenAPI(t, contracts.OpenAPIOptions{
		Register: func(mux contracts.Mux) {
			server.Register(mux, server.Deps{})
		},
	})
}
