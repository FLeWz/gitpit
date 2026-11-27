package githook

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"gitpit/internal/db"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

// testDSN is GITPIT_TEST_DATABASE_URL pinned to the pool's per-test schema.
func testDSN(t *testing.T, pool *pgxpool.Pool) string {
	u, err := url.Parse(os.Getenv("GITPIT_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", pool.Config().ConnConfig.RuntimeParams["search_path"])
	u.RawQuery = q.Encode()
	return u.String()
}

func TestHooks(t *testing.T) {
	ctx := context.Background()
	pool := db.TestPool(t)
	store := &repo.Store{DB: pool, Root: t.TempDir()}
	u, err := user.Create(ctx, pool, "alice", "", "user", "h")
	if err != nil {
		t.Fatal(err)
	}
	r, err := store.Create(ctx, u, "r", repo.CreateOpts{})
	if err != nil {
		t.Fatal(err)
	}
	// Point the hook at the test schema the way production points it at the DB.
	env := map[string]string{"GITPIT_REPO_ID": strconv.FormatInt(r.ID, 10), "GITPIT_DATABASE_URL": testDSN(t, pool)}
	run := func(args ...string) (int, string) {
		var errb bytes.Buffer
		code := Run(args, strings.NewReader("old new refs/heads/main\n"), &bytes.Buffer{}, &errb, func(k string) string { return env[k] })
		return code, errb.String()
	}
	if code, msg := run("post-receive"); code != 0 || msg != "" {
		t.Fatalf("post-receive: %d %q", code, msg)
	}
	got, _ := store.Get(ctx, u, "alice", "r")
	if got.PushedAt == nil {
		t.Fatal("pushed_at not set")
	}
	if code, _ := run("pre-receive"); code != 0 {
		t.Fatal("pre-receive stub should pass")
	}
	if code, msg := run("proc-receive"); code != 1 || !strings.Contains(msg, "not available") {
		t.Fatalf("proc-receive stub: %d %q", code, msg)
	}
	if code, _ := run("bogus"); code != 2 {
		t.Fatal("unknown hook")
	}
	if code, _ := run(); code != 2 {
		t.Fatal("no hook name")
	}
	env["GITPIT_REPO_ID"] = "" // manual push on disk: silent no-op
	if code, msg := run("post-receive"); code != 0 || msg != "" {
		t.Fatalf("no repo id: %d %q", code, msg)
	}
}
