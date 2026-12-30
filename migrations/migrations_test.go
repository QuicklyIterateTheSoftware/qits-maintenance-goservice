package migrations

import (
	"context"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

func TestMain(m *testing.M) {
	os.Exit(pgtest.Run(m))
}

// openDB returns a pool on a fresh, unmigrated database of the test's own.
func openDB(t *testing.T) *db.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(pgtest.Database(t, nil))
	if err != nil {
		t.Fatalf("parse pgtest dsn: %v", err)
	}
	pool, err := db.Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open pgtest pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestV0002ClassifyPresectionContracts(t *testing.T) {
	ctx := context.Background()
	pool := openDB(t)

	// Apply V0001 first, seed pre-cutover and post-cutover rows, then apply V0002.
	v1, err := fs.ReadFile(FS, "V0001__init.sql")
	if err != nil {
		t.Fatalf("read V0001: %v", err)
	}
	if _, err := pool.Exec(ctx, string(v1)); err != nil {
		t.Fatalf("exec V0001: %v", err)
	}

	type seedRow struct {
		id      string
		eco     string
		name    string
		ver     string
		section *string
		want    string // empty means expect NULL
	}
	artSec := "artifacts"
	rows := []seedRow{
		{uuid.NewString(), "maven", "eu.wohlben.qits:qits-landing-pacts-qits-projects", "2026.1002.72422", nil, "contracts"},
		{uuid.NewString(), "maven", "eu.wohlben.qits:qits-idp-goservice-golden-masters", "2026.1211.112015", nil, "contracts"},
		{uuid.NewString(), "npm", "@qits/idp-goservice-golden-masters", "2026.1211.112015", nil, "contracts"},
		{uuid.NewString(), "go", "qits.wohlben.eu/qits-idp-goservice-golden-masters", "2026.1211.183404", nil, "contracts"},
		{uuid.NewString(), "maven", "eu.wohlben.qits:qits-eventstream", "2026.1210.100000", nil, ""},
		{uuid.NewString(), "maven", "eu.wohlben.qits:qits-idp-golden-masters", "2026.1218.100000", &artSec, "artifacts"},
	}
	now := time.Now().UTC()
	for _, r := range rows {
		if _, err := pool.Exec(ctx, `
			INSERT INTO mt_artifact (id, ecosystem, name, version, section, occurred_at, sbom_status)
			VALUES ($1, $2, $3, $4, $5, $6, 'MISSING')
		`, r.id, r.eco, r.name, r.ver, r.section, now); err != nil {
			t.Fatalf("seed %s %s: %v", r.eco, r.name, err)
		}
	}

	v2, err := fs.ReadFile(FS, "V0002__classify_presection_contracts.sql")
	if err != nil {
		t.Fatalf("read V0002: %v", err)
	}
	if _, err := pool.Exec(ctx, string(v2)); err != nil {
		t.Fatalf("exec V0002: %v", err)
	}

	for _, r := range rows {
		var got *string
		if err := pool.QueryRow(ctx, `SELECT section FROM mt_artifact WHERE id = $1`, r.id).Scan(&got); err != nil {
			t.Fatalf("query %s: %v", r.name, err)
		}
		gotStr := ""
		if got != nil {
			gotStr = *got
		}
		if gotStr != r.want {
			t.Errorf("%s %s: section = %q, want %q", r.eco, r.name, gotStr, r.want)
		}
	}
}

func TestApplyAllMigrations(t *testing.T) {
	ctx := context.Background()
	pool := openDB(t)

	applied, err := Apply(ctx, pool)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if applied != 16 {
		t.Fatalf("Apply applied %d migrations, want 16", applied)
	}
	// V0016 (qits-5886) adds nullable mt_repository.bump_stuck_since.
	var stuckNullable string
	if err := pool.QueryRow(ctx, "SELECT is_nullable FROM information_schema.columns WHERE table_name = 'mt_repository' AND column_name = 'bump_stuck_since'").Scan(&stuckNullable); err != nil || stuckNullable != "YES" {
		t.Fatalf("mt_repository.bump_stuck_since is_nullable = %q, %v", stuckNullable, err)
	}
	// V0013 (qits-4888) adds mt_project, empty until the first scan.
	var projects int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM mt_project").Scan(&projects); err != nil || projects != 0 {
		t.Fatalf("mt_project holds %d rows, %v", projects, err)
	}
	// V0012 (qits-4336) drops mt_bump, which nothing wrote.
	var bumps *string
	if err := pool.QueryRow(ctx, "SELECT to_regclass('mt_bump')::text").Scan(&bumps); err != nil {
		t.Fatalf("to_regclass: %v", err)
	}
	if bumps != nil {
		t.Fatalf("mt_bump still exists after V0012")
	}
	// V0010 (qits-4320) drops mt_bump_dependency, which nothing wrote.
	var bumpDeps *string
	if err := pool.QueryRow(ctx, "SELECT to_regclass('mt_bump_dependency')::text").Scan(&bumpDeps); err != nil {
		t.Fatalf("to_regclass: %v", err)
	}
	if bumpDeps != nil {
		t.Fatalf("mt_bump_dependency still exists after V0010")
	}
	// V0009 (qits-4318) adds mt_repository.holds, '[]' by default.
	var holdsDefault string
	if err := pool.QueryRow(ctx, "SELECT column_default FROM information_schema.columns WHERE table_name = 'mt_repository' AND column_name = 'holds'").Scan(&holdsDefault); err != nil || !strings.Contains(holdsDefault, "[]") {
		t.Fatalf("mt_repository.holds default = %q, %v", holdsDefault, err)
	}
	// V0008 (qits-4326) drops the one-off backfill's table V0007 made.
	var owed *string
	if err := pool.QueryRow(ctx, "SELECT to_regclass('mt_release_ledger_owed')::text").Scan(&owed); err != nil {
		t.Fatalf("to_regclass: %v", err)
	}
	if owed != nil {
		t.Fatalf("mt_release_ledger_owed still exists after V0008")
	}
}

// V0006 (qits-4319) forgets every artifact project that is not a UUID, and
// keeps the UUIDs and the rows with none.
func TestV0006ArtifactProjectUUIDOnly(t *testing.T) {
	ctx := context.Background()
	pool := openDB(t)
	for _, name := range []string{"V0001__init.sql", "V0002__classify_presection_contracts.sql", "V0003__provider_claims.sql",
		"V0004__deployment_files.sql", "V0005__memory_limit_asks.sql"} {
		sql, err := fs.ReadFile(FS, name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	const id = "0f9d4a1c-1111-4c3e-9a55-0000000000aa"
	rows := map[string]*string{"slug": strp("qits"), "uuid": strp(id), "upper": strp("0F9D4A1C-1111-4C3E-9A55-0000000000AA"), "none": nil, "almost": strp(id + "x")}
	for name, project := range rows {
		if _, err := pool.Exec(ctx, `INSERT INTO mt_artifact (id, ecosystem, name, version, project_id, occurred_at, sbom_status)
			VALUES ($1, 'maven', $2, '1.0', $3, now(), 'PENDING')`, uuid.NewString(), name, project); err != nil {
			t.Fatal(err)
		}
	}
	sql, err := fs.ReadFile(FS, "V0006__artifact_project_uuid_only.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(sql)); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]*string{"slug": nil, "uuid": strp(id), "upper": rows["upper"], "none": nil, "almost": nil} {
		var got *string
		if err := pool.QueryRow(ctx, `SELECT project_id FROM mt_artifact WHERE name = $1`, name).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if (got == nil) != (want == nil) || got != nil && *got != *want {
			t.Errorf("%s: project_id = %v, want %v", name, got, want)
		}
	}
}

func strp(s string) *string { return &s }

// V0011 (qits-4340) moves a gitlink pin recorded at '.gitmodules' to the
// submodule path its location carries, and touches nothing else.
func TestV0011GitlinkPinManifestPath(t *testing.T) {
	ctx := context.Background()
	pool := openDB(t)
	names, err := fs.Glob(FS, "V*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if name >= "V0011" {
			continue
		}
		sql, err := fs.ReadFile(FS, name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	seed := map[string]struct{ manifest, eco, location, want string }{
		"gitlink":        {".gitmodules", "gitlink", "submodule:webui", "webui"},
		"nested":         {".gitmodules", "gitlink", "submodule:components/x/y", "components/x/y"},
		"already":        {"webui", "gitlink", "submodule:webui", "webui"},
		"other-location": {".gitmodules", "gitlink", "sub", ".gitmodules"},
		"not-gitlink":    {".gitmodules", "npm", "submodule:webui", ".gitmodules"},
		"pom":            {"pom.xml", "maven", "property:x", "pom.xml"},
	}
	for name, r := range seed {
		if _, err := pool.Exec(ctx, `INSERT INTO mt_pin (id, repository, manifest_path, ecosystem, name, version, kind, location)
			VALUES ($1, 'qits-x-service', $2, $3, $4, 'v', 'INTERNAL', $5)`, uuid.NewString(), r.manifest, r.eco, name, r.location); err != nil {
			t.Fatal(err)
		}
	}
	sql, err := fs.ReadFile(FS, "V0011__gitlink_pin_manifest_path.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(sql)); err != nil {
		t.Fatal(err)
	}
	for name, r := range seed {
		var got string
		if err := pool.QueryRow(ctx, `SELECT manifest_path FROM mt_pin WHERE name = $1`, name).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != r.want {
			t.Errorf("%s: manifest_path = %q, want %q", name, got, r.want)
		}
	}
}

// V0014 (qits-4933) makes mt_sbom_ticket.ticket_id text. The release before it
// shares the database during a deployment: its statements, prepared against the
// uuid column, must go on reading and writing afterwards.
func TestV0014SbomTicketQualifiedID(t *testing.T) {
	ctx := context.Background()
	pool := openDB(t)
	names, err := fs.Glob(FS, "V*.sql")
	if err != nil {
		t.Fatal(err)
	}
	apply := func(keep func(string) bool) {
		t.Helper()
		for _, name := range names {
			if !keep(name) {
				continue
			}
			sql, err := fs.ReadFile(FS, name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, string(sql)); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
	}
	apply(func(name string) bool { return name < "V0014" })

	// One connection, so that its statements stay prepared across the migration.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	insert := func(name, ticket string) error {
		_, err := conn.Exec(ctx, `INSERT INTO mt_sbom_ticket (id, project_id, ecosystem, name, ticket_id, ticket_slug, opened_at)
			VALUES ($1, 'p', 'maven', $2, $3, 'qits-1', now())`, uuid.NewString(), name, ticket)
		return err
	}
	read := func(name string) (id string, err error) {
		err = conn.QueryRow(ctx, `SELECT ticket_id FROM mt_sbom_ticket WHERE name = $1`, name).Scan(&id)
		return id, err
	}
	const before, during = "0f9d4a1c-1111-4c3e-9a55-0000000000aa", "0f9d4a1c-1111-4c3e-9a55-0000000000bb"
	if err := insert("before", before); err != nil {
		t.Fatal(err)
	}
	if got, err := read("before"); err != nil || got != before {
		t.Fatalf("before V0014: %q, %v", got, err)
	}

	apply(func(name string) bool { return strings.HasPrefix(name, "V0014") })

	if err := insert("during", during); err != nil {
		t.Fatalf("the old release files a ticket: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO mt_sbom_ticket (id, project_id, ecosystem, name, ticket_id, ticket_slug, opened_at)
		VALUES ($1, 'p', 'maven', 'new', 'qits-2', 'qits-2', now())`, uuid.NewString()); err != nil {
		t.Fatalf("the new release files a ticket: %v", err)
	}
	// A statement cached with the old result type fails once ("cached plan must
	// not change result type"); pgx then prepares it anew.
	if _, err := read("before"); err != nil {
		t.Logf("first read after V0014: %v", err)
	}
	for name, want := range map[string]string{"before": before, "during": during, "new": "qits-2"} {
		if got, err := read(name); err != nil || got != want {
			t.Errorf("%s: ticket_id = %q, %v; want %q", name, got, err, want)
		}
	}
}
