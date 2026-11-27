package db

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestPool returns a migrated pool bound to a fresh schema, dropped on cleanup.
// Skips when GITPIT_TEST_DATABASE_URL is unset.
func TestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := RawTestPool(t)
	if err := Migrate(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

// RawTestPool is like TestPool but without running migrations.
func RawTestPool(t *testing.T) *pgxpool.Pool { return rawTestPool(t, nil) }

// QueryCounter counts queries issued through a pool (pgx tracer); see TestPoolCounted.
type QueryCounter struct{ n atomic.Int64 }

func (c *QueryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}
func (*QueryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// N is the number of queries so far.
func (c *QueryCounter) N() int { return int(c.n.Load()) }

// TestPoolCounted is TestPool plus a counter of every query run through the pool (for §12 N+1 checks).
func TestPoolCounted(t *testing.T) (*pgxpool.Pool, *QueryCounter) {
	t.Helper()
	qc := &QueryCounter{}
	pool := rawTestPool(t, qc)
	if err := Migrate(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	return pool, qc
}

func rawTestPool(t *testing.T, tr pgx.QueryTracer) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("GITPIT_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("GITPIT_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	admin, err := Open(ctx, url, 1)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("t_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	cfg, _ := pgxpool.ParseConfig(url)
	cfg.ConnConfig.Tracer = tr
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	return pool
}
