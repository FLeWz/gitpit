package web

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"gitpit/internal/ci"
	"gitpit/internal/db"
)

// §12: list pages must run a constant number of queries, whatever the row count.
func TestListPagesQueryCount(t *testing.T) {
	pool, qc := db.TestPoolCounted(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir()})
	s.CI = ci.NewStore(pool, s.Repos, "test-secret", "http://git.test")
	alice := addUser(t, pool, "alice", "user")
	a := newClient(t, s.Handler())
	a.login("alice", "password123")
	a.post("/new", url.Values{"name": {"r"}, "visibility": {"public"}})
	ctx := context.Background()
	var rid int64
	if err := pool.QueryRow(ctx, `SELECT id FROM repos WHERE name='r'`).Scan(&rid); err != nil {
		t.Fatal(err)
	}
	sha := "0123456789012345678901234567890123456789"
	seed := func(from, to int) {
		for i := from; i < to; i++ {
			for _, q := range []string{
				`INSERT INTO repos (owner_id, name, visibility) VALUES ($1, 'x%d', 'public')`,
				`INSERT INTO issues (repo_id, number, author_id, title) VALUES ($2, %d, $1, 'i')`,
				`INSERT INTO merge_requests (repo_id, iid, author_id, title, target_branch, head_sha) VALUES ($2, %d, $1, 'm', 'main', '` + sha + `')`,
				`INSERT INTO releases (repo_id, tag_name, title, author_id, published_at) VALUES ($2, 't%d', 'r', $1, now())`,
				`INSERT INTO release_assets (release_id, name, size, sha256, uploader_id) SELECT id, 'f', 1, 'x', $1 FROM releases WHERE repo_id=$2 AND tag_name='t%d'`,
				`INSERT INTO pipelines (repo_id, ref, sha, source, status, created_by) VALUES ($2, 'refs/heads/main', '` + sha + `', 'push', 'success', $1)`,
				`INSERT INTO jobs (pipeline_id, repo_id, name, stage, stage_idx, status) SELECT max(id), $2, 'j', 's', 0, 'success' FROM pipelines WHERE repo_id=$2 AND $1>0`,
			} {
				args := []any{alice.ID, rid}
				if !strings.Contains(q, "$2") {
					args = args[:1]
				}
				if _, err := pool.Exec(ctx, strings.ReplaceAll(q, "%d", strconv.Itoa(i)), args...); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	count := func(path string) int {
		before := qc.N()
		if w := a.do("GET", path, nil); w.Code != 200 {
			t.Fatalf("%s: %d", path, w.Code)
		}
		return qc.N() - before
	}
	paths := []string{"/alice/r", "/alice", "/alice/r/issues", "/alice/r/merge_requests", "/alice/r/pipelines", "/alice/r/releases", "/alice/r/settings/pages"}
	seed(0, 3)
	small := map[string]int{}
	for _, p := range paths {
		small[p] = count(p)
	}
	seed(3, 30)
	for _, p := range paths {
		if big := count(p); big != small[p] {
			t.Errorf("%s: %d queries with 3 rows, %d with 30 (N+1)", p, small[p], big)
		}
	}
}
