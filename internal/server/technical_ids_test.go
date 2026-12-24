package server_test

import (
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// The answers name a project by its slug and a ticket by its qualified id, never
// by the UUID the service keeps (qits-4890). A project no scan has heard of has
// no slug yet, and its id is not answered in its place.
func TestAnswersNameNoProjectOrTicketByItsID(t *testing.T) {
	const (
		known, unheard = "0f9d4a1c-0000-4000-8000-0000000000b1", "0f9d4a1c-0000-4000-8000-0000000000b2"
		ticket         = "0f9d4a1c-0000-4000-8000-0000000000c1"
	)
	env := testkit.Start(t)
	exec(t, env, `INSERT INTO mt_project (id, slug) VALUES ($1, 'one')`, known)
	for name, project := range map[string]string{"qits-n-service": known, "qits-o-service": unheard} {
		exec(t, env, `INSERT INTO mt_repository (name, project, archetype, status, last_scan_at, dependency_bumps)
			VALUES ($1, $2, 'SERVICE', 'OK', now(), true)`, name, project)
	}
	// Stored by an older version: with the ticket's id.
	finding := func(project, repository string) string {
		return `{"project":"` + project + `","projectSlug":null,"repository":"` + repository + `","ecosystem":"maven","name":"g:a","version":"1","reason":"MISSING"}`
	}
	exec(t, env, `INSERT INTO mt_sbom_check_run (id, ran_at, filed, report) VALUES (gen_random_uuid(), now(), true, $1)`,
		`{"ranAt":"2026-01-01T00:00:00Z","filed":true,"entries":[`+finding(known, "qits-n-service")+`,`+finding(unheard, "qits-o-service")+`],"warnings":[],
		"tickets":[{"project":"`+known+`","projectSlug":null,"ecosystem":"maven","name":"g:a","ticketId":"`+ticket+`","ticketSlug":"qits-7",
		"openedAt":"2026-01-01T00:00:00Z","versions":["1"]}]}`)
	exec(t, env, `INSERT INTO mt_sbom_ticket (id, project_id, ecosystem, name, ticket_id, ticket_slug, opened_at)
		VALUES (gen_random_uuid(), $1, 'maven', 'g:a', $2, 'qits-7', now())`, known, ticket)
	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	writer := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:admin")}

	check := func(what string, status, want int, body []byte, has ...string) {
		t.Helper()
		if status != want {
			t.Fatalf("%s: %d %s", what, status, body)
		}
		for _, text := range has {
			if !strings.Contains(string(body), text) {
				t.Errorf("%s lacks %s: %s", what, text, body)
			}
		}
		for _, not := range []string{`"project":`, `"projectId":`, `"ticketId":`, known, unheard, ticket} {
			if strings.Contains(string(body), not) {
				t.Errorf("%s has %s: %s", what, not, body)
			}
		}
	}
	const one, null = `"projectSlug":"one"`, `"projectSlug":null`
	for path, has := range map[string][]string{
		"/maintenance/api/repositories":                {one, null},
		"/maintenance/api/repositories/qits-n-service": {one},
		"/maintenance/api/repositories/qits-o-service": {null},
		"/maintenance/api/sbom-check":                  {one, null, `"ticketSlug":"qits-7"`},
	} {
		status, body := reader.get(path)
		check(path, status, http.StatusOK, body, has...)
	}
	status, body := writer.post("/maintenance/api/sbom-check/runs", "")
	check("a run", status, http.StatusAccepted, body, one, `"ticketSlug":"qits-7"`)
}
