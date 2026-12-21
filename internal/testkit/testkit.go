// Package testkit provides an isolated migrated PostgreSQL pool per test
// backed by qits-integrations-golib/pgtest.
package testkit

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-maintenance-goservice/migrations"
)

var dbSeq atomic.Int64

// Main runs the test package with an embedded Postgres lifecycle.
func Main(m *testing.M) {
	os.Exit(pgtest.Run(m))
}

// OpenDB creates a fresh database on the embedded Postgres, applies V0001__init.sql,
// and returns an open db.Pool that closes automatically on t.Cleanup.
func OpenDB(t *testing.T) *db.Pool {
	t.Helper()
	ctx := context.Background()
	adminDSN := pgtest.DSN(t)

	dbName := fmt.Sprintf("mt_test_%d_%d", os.Getpid(), dbSeq.Add(1))
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect admin postgres: %v", err)
	}
	if err := frugal(ctx, conn, adminDSN); err != nil {
		conn.Close(ctx)
		t.Fatalf("tune test postgres: %v", err)
	}
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+dbName); err != nil {
		conn.Close(ctx)
		t.Fatalf("create test db %s: %v", dbName, err)
	}
	_ = conn.Close(ctx)

	u, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatalf("parse admin dsn: %v", err)
	}
	u.Path = "/" + dbName

	poolCfg, err := pgxpool.ParseConfig(u.String())
	if err != nil {
		t.Fatalf("parse pool config %s: %v", dbName, err)
	}
	pool, err := db.Open(ctx, poolCfg)
	if err != nil {
		t.Fatalf("open test pool %s: %v", dbName, err)
	}
	t.Cleanup(func() {
		pool.Close()
		dropDatabase(adminDSN, dbName)
	})

	if _, err := migrations.Apply(ctx, pool); err != nil {
		t.Fatalf("apply migrations on %s: %v", dbName, err)
	}
	return pool
}

// tuned remembers the servers frugal already set up, by admin DSN.
var tuned sync.Map

// frugal makes a package's Postgres spend as little dynamic shared memory as it
// can, once per server. The test servers of every package run at once and
// share the container's small /dev/shm: parallel workers and the per-table
// statistics of hundreds of throwaway databases each take segments there, and
// a full /dev/shm fails whichever test asks next (qits-4301).
func frugal(ctx context.Context, conn *pgx.Conn, adminDSN string) error {
	if _, done := tuned.Load(adminDSN); done {
		return nil
	}
	for _, stmt := range []string{
		"ALTER SYSTEM SET max_parallel_workers_per_gather = 0",
		"ALTER SYSTEM SET max_parallel_maintenance_workers = 0",
		"ALTER SYSTEM SET track_counts = off",
		"SELECT pg_reload_conf()",
	} {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	tuned.Store(adminDSN, true)
	return nil
}

// dropDatabase drops a test's database once its pool is closed, so a package
// that makes hundreds of them does not keep them, and their statistics, alive
// until the server stops. A failure only leaves the database behind.
func dropDatabase(adminDSN, dbName string) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return
	}
	defer conn.Close(ctx)
	_, _ = conn.Exec(ctx, "DROP DATABASE IF EXISTS "+dbName+" WITH (FORCE)")
}
