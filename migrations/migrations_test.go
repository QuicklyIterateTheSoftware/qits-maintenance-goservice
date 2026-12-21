package migrations

import (
	"context"
	"io/fs"
	"os"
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

func TestV0002ClassifyPresectionContracts(t *testing.T) {
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(pgtest.DSN(t))
	if err != nil {
		t.Fatalf("parse pgtest dsn: %v", err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open pgtest pool: %v", err)
	}
	defer pool.Close()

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
	cfg, err := pgxpool.ParseConfig(pgtest.DSN(t))
	if err != nil {
		t.Fatalf("parse pgtest dsn: %v", err)
	}
	admin, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer admin.Close()

	if _, err := admin.Exec(ctx, "CREATE DATABASE mt_mig_apply_test"); err != nil {
		t.Fatalf("create db: %v", err)
	}
	cfg.ConnConfig.Database = "mt_mig_apply_test"
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	defer pool.Close()

	applied, err := Apply(ctx, pool)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if applied != 6 {
		t.Fatalf("Apply applied %d migrations, want 6", applied)
	}
}
