package server_test

// HTTP halves of the retired Java DeployedPactsApiTest,
// DeployedPactInteractionsApiTest and UserflowTracesApiTest (qits-4301):
// who may read the three doors, and the refusal when qits-deployments cannot answer.

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

const (
	eJPDeployedPacts = "/maintenance/api/deployed-pacts?provider=qits-p-service"
	eJPInteractions  = "/maintenance/api/deployed-pacts/interactions?provider=qits-p-service"
	eJPTraces        = "/maintenance/api/userflows/traces?consumer=qits-c-service"
)

// eJPSeedPact records a published pact of qits-c-service on qits-p-service, so
// every door has to ask qits-deployments what is served.
func eJPSeedPact(t *testing.T, env *testkit.Env) {
	t.Helper()
	exec(t, env, `
		INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
		VALUES ($1, 'maven', 'eu.wohlben.qits:qits-c-service-pacts-qits-p-service', '2026.1101.1', 'qits-c-service', $2, 'INGESTED')`,
		uuid.NewString(), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	exec(t, env, `INSERT INTO mt_pact_edge (id, consumer_repository, provider_repository) VALUES ($1, 'qits-c-service', 'qits-p-service')`,
		uuid.NewString())
}

// DeployedPactsApiTest.aCiRunReadsItAndAReaderDoesNot,
// DeployedPactInteractionsApiTest.aServiceReadsItAndAReaderDoesNot,
// UserflowTracesApiTest.anAgentReadsItAndAReaderDoesNot.
func TestJavaDeployedPactsApi_Roles(t *testing.T) {
	env := testkit.Start(t)
	eJPSeedPact(t, env)
	as := func(role string) client { return client{t: t, url: env.URL, tok: env.Idp.Mint(t, role)} }

	cases := []struct {
		name   string
		role   string
		path   string
		status int
	}{
		{"a ci run reads deployed pacts", "qits:ci-run", eJPDeployedPacts, http.StatusOK},
		{"a reader does not read deployed pacts", "qits:reader", eJPDeployedPacts, http.StatusForbidden},
		{"a service reads interactions", "qits:system", eJPInteractions, http.StatusOK},
		{"a ci run reads interactions", "qits:ci-run", eJPInteractions, http.StatusOK},
		{"a reader does not read interactions", "qits:reader", eJPInteractions, http.StatusForbidden},
		{"an agent reads traces", "qits:agent", eJPTraces, http.StatusOK},
		{"a reader does not read traces", "qits:reader", eJPTraces, http.StatusForbidden},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status, body := as(c.role).get(c.path)
			if status != c.status {
				t.Fatalf("status %d, want %d: %s", status, c.status, body)
			}
		})
	}
}

// DeployedPactsApiTest.aDeployerThatCannotAnswerIsARefusal,
// DeployedPactInteractionsApiTest.aDeployerThatCannotAnswerIsARefusal,
// UserflowTracesApiTest.aDeployerThatCannotAnswerIsARefusal.
func TestJavaDeployedPactsApi_ADeployerThatCannotAnswerIsARefusal(t *testing.T) {
	env := testkit.Start(t)
	eJPSeedPact(t, env)
	env.Peers.Answer("/deployments/api/pins", "not json")
	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	for _, path := range []string{eJPDeployedPacts, eJPInteractions, eJPTraces} {
		t.Run(path, func(t *testing.T) {
			status, body := reader.get(path)
			if status != http.StatusServiceUnavailable || !strings.Contains(message(t, body), "qits-deployments") {
				t.Fatalf("%d %s", status, body)
			}
		})
	}
}

// Without the runner versions the answer would lack their pacts, so an
// unreadable qits-system is a refusal like an unreadable deployer (qits-4737).
func TestDeployedPactsRefuseWhenQitsSystemCannotAnswer(t *testing.T) {
	env := testkit.Start(t)
	eJPSeedPact(t, env)
	env.Peers.Answer("/system/api/pins", "not json")
	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	for _, path := range []string{eJPDeployedPacts, eJPInteractions, eJPTraces} {
		t.Run(path, func(t *testing.T) {
			status, body := reader.get(path)
			if status != http.StatusServiceUnavailable || !strings.Contains(message(t, body), "qits-system") {
				t.Fatalf("%d %s", status, body)
			}
		})
	}
}
