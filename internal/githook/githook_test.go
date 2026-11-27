package githook

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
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
		t.Fatal("pre-receive should pass ordinary pushes")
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

func TestPostReceiveQueuesPipelineTriggers(t *testing.T) {
	ctx := context.Background()
	pool := db.TestPool(t)
	store := &repo.Store{DB: pool, Root: t.TempDir()}
	u, _ := user.Create(ctx, pool, "bob", "", "user", "h")
	r, err := store.Create(ctx, u, "r", repo.CreateOpts{})
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"GITPIT_REPO_ID": strconv.FormatInt(r.ID, 10), "GITPIT_DATABASE_URL": testDSN(t, pool), "GITPIT_USER_ID": strconv.FormatInt(u.ID, 10)}
	z, a, b := strings.Repeat("0", 40), strings.Repeat("a", 40), strings.Repeat("b", 40)
	in := z + " " + a + " refs/heads/main\n" + // new branch
		a + " " + b + " refs/tags/v1\n" + // tag
		a + " " + z + " refs/heads/gone\n" + // branch delete: no pipeline
		a + " " + b + " refs/for/main\n" // merge request ref: not a branch push
	var errb bytes.Buffer
	if code := Run([]string{"post-receive"}, strings.NewReader(in), &bytes.Buffer{}, &errb, func(k string) string { return env[k] }); code != 0 || errb.Len() != 0 {
		t.Fatalf("%d %q", code, errb.String())
	}
	rows, _ := pool.Query(ctx, `SELECT ref, new_sha, user_id FROM pipeline_triggers WHERE repo_id=$1 ORDER BY id`, r.ID)
	var refs []string
	for rows.Next() {
		var ref, sha string
		var uid *int64
		rows.Scan(&ref, &sha, &uid)
		if uid == nil || *uid != u.ID {
			t.Errorf("user not recorded for %s", ref)
		}
		refs = append(refs, ref)
	}
	if strings.Join(refs, ",") != "refs/heads/main,refs/tags/v1" {
		t.Fatalf("triggers: %v", refs)
	}
}

func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

func TestPreReceiveBlocksServerRefs(t *testing.T) {
	z, a := strings.Repeat("0", 40), strings.Repeat("a", 40)
	var errb bytes.Buffer
	if code := preReceive(strings.NewReader(z+" "+a+" refs/merge-requests/1/head\n"), &errb); code != 1 || !strings.Contains(errb.String(), "managed by the server") {
		t.Fatalf("refs/merge-requests: %d %q", code, errb.String())
	}
	// refs/for is fine while receive.procReceiveRefs routes it to proc-receive (the test cwd is not such a repo, so it is rejected)
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "--bare", dir).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	t.Chdir(dir)
	errb.Reset()
	if code := preReceive(strings.NewReader(z+" "+a+" refs/for/main\n"), &errb); code != 1 {
		t.Fatalf("refs/for without procReceiveRefs must be rejected: %d", code)
	}
	exec.Command("git", "config", "receive.procReceiveRefs", "refs/for").Run()
	if code := preReceive(strings.NewReader(z+" "+a+" refs/for/main\n"), &errb); code != 0 {
		t.Fatalf("refs/for with procReceiveRefs: %d", code)
	}
}

// Anonymous pushers (no GITPIT_USER_ID) are rejected per ref over the real pkt-line protocol; M10b relaxes authorizeRefsFor.
func TestProcReceiveAnonymousRejected(t *testing.T) {
	z, a := strings.Repeat("0", 40), strings.Repeat("a", 40)
	in := pkt("version=1\x00push-options") + "0000" + pkt(z+" "+a+" refs/for/main") + "0000" + pkt("topic=x") + "0000"
	var out, errb bytes.Buffer
	if code := Run([]string{"proc-receive"}, strings.NewReader(in), &out, &errb, func(string) string { return "" }); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	want := pkt("version=1\x00push-options") + "0000" + pkt("ng refs/for/main anonymous merge requests are not enabled; authenticate with a personal access token or SSH key") + "0000"
	if out.String() != want {
		t.Fatalf("reply:\n%q\nwant\n%q", out.String(), want)
	}
	if ok, _ := authorizeRefsFor(func(k string) string { return map[string]string{"GITPIT_USER_ID": "7"}[k] }); !ok {
		t.Fatal("logged-in pusher must be allowed")
	}
}
