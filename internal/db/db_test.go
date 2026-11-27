package db

import (
	"context"
	"testing"
)

func TestMigrateIdempotent(t *testing.T) {
	pool := RawTestPool(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := Migrate(ctx, pool); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	var n int
	files, _ := migrationFS.ReadDir("migrations")
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil || n != len(files) {
		t.Fatalf("count=%d err=%v", n, err)
	}
	var ext bool
	pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname='pg_trgm')`).Scan(&ext)
	if !ext {
		t.Fatal("pg_trgm missing")
	}
}

func TestMigrateConcurrent(t *testing.T) {
	pool := RawTestPool(t)
	ctx := context.Background()
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() { errs <- Migrate(ctx, pool) }()
	}
	for i := 0; i < 4; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}
