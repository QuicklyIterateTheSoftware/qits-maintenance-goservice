package server_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/server"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// projectQits is the project the tests' repositories belong to.
const projectQits = `{"entries":[{"project":{"slug":"qits","name":"Qits"}}]}`

func TestReadableIds(t *testing.T) {
	const (
		one      = "00000000-0000-4000-8000-0000000000b1" // heard of before qits-4959, "two" since
		catalog  = "00000000-0000-4000-8000-0000000000a1"
		latest   = "/maintenance/api/adoption/latest?project="
		released = "/maintenance/api/artifacts?repository="
	)
	env := testkit.Start(t)
	for name, project := range map[string]string{"qits-n-javalib": one, "qits-n-service": one, "qits-o-javalib": "two"} {
		id := uuid.NewString()
		if name == "qits-n-javalib" {
			id = catalog
		}
		exec(t, env, `INSERT INTO mt_repository (name, project, catalog_id, archetype, status, last_scan_at, dependency_bumps)
			VALUES ($1, $2, $3, 'LIBRARY', 'SCANNED', now(), true)`, name, project, id)
		exec(t, env, `INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
			VALUES ($1, 'maven', $2, '1.0', $3, now(), 'PENDING')`, uuid.NewString(), "eu.x:"+name, name)
	}
	exec(t, env, `INSERT INTO mt_project (id, slug) VALUES ($1, 'one'), ('two', 'two')`, one)
	exec(t, env, `INSERT INTO mt_dependency_edge (upstream_repository, downstream_repository, source) VALUES ('qits-n-javalib', 'qits-n-service', 'PIN'), ('qits-o-javalib', 'qits-n-service', 'PIN')`)
	env.Peers.Answer("/projects/api/projects", `{"entries":[{"project":{"slug":"one","name":"The first"}},
		{"project":{"slug":"two","name":"twin"}},{"project":{"slug":"three","name":"twin"}},{"project":{"slug":"new","name":"new"}}]}`)
	reader := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:agent")}
	outsider := client{t: t, url: env.URL, tok: env.Idp.Mint(t, "qits:viewer")}

	for _, c := range []struct {
		path   string
		status int
		has    string
		not    string
	}{
		{latest + "one", 200, "qits-n-javalib", "qits-o-javalib"},
		{latest + "The+first", 200, "qits-n-javalib", "qits-o-javalib"},
		{latest + one, 200, "qits-n-javalib", "qits-o-javalib"},
		{latest + "two", 200, "qits-o-javalib", "qits-n-javalib"},
		{latest + "new", 200, `"repositories":[]`, "qits-n"},
		{latest + uuid.NewString(), 404, "give its slug", ""},
		{latest + "nobody", 404, "no project nobody", ""},
		{latest + "a%2Fb", 404, "no such project", ""},
		{latest + "twin", 409, "two, three", ""},
		{released + "qits-n-javalib", 200, "eu.x:qits-n-javalib", "eu.x:qits-o"},
		{released + catalog, 200, "eu.x:qits-n-javalib", "eu.x:qits-o"},
		{released + "nobody", 200, "[]", "eu.x"},
		{released, 200, "eu.x:qits-o-javalib", ""},
	} {
		status, body := reader.get(c.path)
		if status != c.status || !strings.Contains(string(body), c.has) || c.not != "" && strings.Contains(string(body), c.not) {
			t.Errorf("%s: %d %s", c.path, status, body)
		}
		if status, _ := outsider.get(c.path); status != http.StatusForbidden {
			t.Errorf("%s without the right: %d", c.path, status)
		}
	}

	env.Peers.Answer("/projects/api/projects", `{}`)
	if status, body := reader.get(latest + "one"); status != 503 || !strings.Contains(string(body), "try again shortly") {
		t.Errorf("qits-projects broken: %d %s", status, body)
	}
	if status, _ := reader.get(latest + one); status != 200 {
		t.Errorf("an id needs no qits-projects: %d", status)
	}
	srv := httptest.NewServer(server.New(brokenDeps(t)))
	defer srv.Close()
	if status, body := (client{t: t, url: srv.URL}).get(latest + "one"); status != 503 || !strings.Contains(string(body), "not configured") {
		t.Errorf("without qits-projects: %d %s", status, body)
	}
}
