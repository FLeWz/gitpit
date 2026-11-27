package mr_test

import (
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"gitpit/internal/auth"
	"gitpit/internal/githttp"
	"gitpit/internal/mr"
	"gitpit/internal/repo"
)

func TestBranchProtection(t *testing.T) {
	f := newFixture(t)
	h, err := githttp.New(f.repos)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	dsn, _ := url.Parse(os.Getenv("GITPIT_TEST_DATABASE_URL"))
	q := dsn.Query()
	q.Set("search_path", f.st.DB.Config().ConnConfig.RuntimeParams["search_path"])
	dsn.RawQuery = q.Encode()
	t.Setenv("GITPIT_DATABASE_URL", dsn.String())
	t.Setenv("GITPIT_BIN", hookBinary(t))
	tok, err := auth.CreatePAT(f.ctx, f.st.DB, f.alice.ID, "t", []string{"repo:write"})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(srv.URL + "/alice/r.git")
	u.User = url.UserPassword("alice", tok)
	remote := u.String()
	push := func(args ...string) (string, bool) {
		out, err := runGit(t, f.work, append([]string{"push", remote}, args...)...)
		return out, err == nil
	}
	rule := func(p repo.Protection) {
		t.Helper()
		if err := f.repos.SaveProtection(f.ctx, f.rp, p); err != nil {
			t.Fatal(err)
		}
	}
	mustFail := func(what, wantMsg string, args ...string) {
		t.Helper()
		if out, ok := push(args...); ok || !strings.Contains(out, wantMsg) {
			t.Fatalf("%s: ok=%v\n%s", what, ok, out)
		}
	}
	mustPass := func(what string, args ...string) {
		t.Helper()
		if out, ok := push(args...); !ok {
			t.Fatalf("%s failed:\n%s", what, out)
		}
	}

	// block_force_push: fast-forward ok, rewrite and delete refused, other branches unaffected
	rule(repo.Protection{Pattern: "main", BlockForcePush: true})
	f.commit("b.txt", "b\n", "second")
	mustPass("fast-forward", "HEAD:refs/heads/main")
	mg(t, f.work, "reset", "-q", "--hard", "HEAD~1")
	f.commit("c.txt", "c\n", "diverge")
	mustFail("force-push", "force-pushes", "-f", "HEAD:refs/heads/main")
	mustFail("delete", "deleting it is not allowed", ":main")
	mustPass("unprotected force", "-f", "HEAD:refs/heads/scratch")
	mustPass("unprotected delete", ":scratch")
	if got := f.tip("main"); got == strings.TrimSpace(mg(t, f.work, "rev-parse", "HEAD")) {
		t.Fatal("main was rewritten")
	}

	// glob rule
	rule(repo.Protection{Pattern: "rel/*", BlockForcePush: true})
	mustPass("create rel/1", "HEAD:refs/heads/rel/1")
	mg(t, f.work, "commit", "-q", "--amend", "-m", "amended")
	mustFail("force-push glob", "force-pushes", "-f", "HEAD:refs/heads/rel/1")

	// require_mr: direct push refused (even a fast-forward), refs/for allowed, server-side merge allowed
	rule(repo.Protection{Pattern: "main", RequireMR: true})
	mg(t, f.work, "fetch", "-q", remote, "+refs/heads/main:refs/remotes/o/main")
	mg(t, f.work, "reset", "-q", "--hard", "o/main")
	f.commit("d.txt", "d\n", "direct")
	mustFail("direct push", "open a merge request", "HEAD:refs/heads/main")
	mustPass("refs/for", "HEAD:refs/for/main", "-o", "topic=t")
	f.branch("feat", [2]string{"e.txt", "e\n"})
	m := f.open("feat", "Feat")
	if err := f.st.Merge(f.ctx, f.bob, f.as(f.bob), m.IID, mr.MergeOpts{Strategy: "merge"}); err != nil {
		t.Fatalf("MR merge under require_mr: %v", err)
	}
}

func TestRequirePipelineAtMerge(t *testing.T) {
	f := newFixture(t)
	f.branch("feat", [2]string{"e.txt", "e\n"})
	m := f.open("feat", "Feat")
	if err := f.repos.SaveProtection(f.ctx, f.rp, repo.Protection{Pattern: "main", RequirePipeline: true}); err != nil {
		t.Fatal(err)
	}
	merge := func() error { return f.st.Merge(f.ctx, f.bob, f.as(f.bob), m.IID, mr.MergeOpts{}) }
	if err := merge(); err == nil || !strings.Contains(err.Error(), "requires a successful pipeline") {
		t.Fatalf("no pipeline: %v", err)
	}
	ins := func(status string) {
		if _, err := f.st.DB.Exec(f.ctx, `INSERT INTO pipelines (repo_id, ref, sha, source, status) VALUES ($1,$2,$3,'merge_request_event',$4)`,
			f.rp.ID, mr.HeadRef(m.IID), m.HeadSHA, status); err != nil {
			t.Fatal(err)
		}
	}
	ins("failed")
	if err := merge(); err == nil || !strings.Contains(err.Error(), "latest one is failed") {
		t.Fatalf("failed pipeline: %v", err)
	}
	ins("success")
	if err := merge(); err != nil {
		t.Fatalf("success pipeline: %v", err)
	}
}
