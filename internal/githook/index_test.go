package githook

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"gitpit/internal/db"
)

func TestQueueIndex(t *testing.T) {
	pool := db.TestPool(t)
	ctx := context.Background()
	var uid, rid int64
	pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role) VALUES ('u','u@x','x','user') RETURNING id`).Scan(&uid)
	if err := pool.QueryRow(ctx, `INSERT INTO repos (owner_id, name) VALUES ($1,'r') RETURNING id`, uid).Scan(&rid); err != nil {
		t.Fatal(err)
	}
	cfg := pool.Config().ConnConfig.Copy()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	z, a, b := strings.Repeat("0", 40), strings.Repeat("a", 40), strings.Repeat("b", 40)
	lines := z + " " + a + " refs/heads/main\n" + a + " " + z + " refs/heads/gone\n" + z + " " + b + " refs/tags/v1\n"
	if err := queueIndex(ctx, conn, rid, lines); err != nil {
		t.Fatal(err)
	}
	var n int
	pool.QueryRow(ctx, `SELECT count(*) FROM index_triggers WHERE repo_id=$1 AND ref='refs/heads/main' AND new_sha=$2`, rid, a).Scan(&n)
	var all int
	pool.QueryRow(ctx, `SELECT count(*) FROM index_triggers`).Scan(&all)
	if n != 1 || all != 1 {
		t.Fatalf("triggers: main=%d all=%d, want 1/1 (deletes and tags ignored)", n, all)
	}
}
