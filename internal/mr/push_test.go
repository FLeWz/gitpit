package mr_test

import (
	"context"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gitpit/internal/auth"
	"gitpit/internal/db"
	"gitpit/internal/githttp"
	"gitpit/internal/mr"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

func runGit(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "credential.helper=", "-c", "user.name=t", "-c", "user.email=t@x.test", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func mg(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGit(t, dir, args...)
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return out
}

// hookBinary builds the real gitpit binary once per test run; the repo hooks exec it.
func hookBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "gitpit")
	cmd := exec.Command("go", "build", "-o", bin, "gitpit/cmd/gitpit")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

func TestRefsForPushEndToEnd(t *testing.T) {
	ctx := context.Background()
	pool := db.TestPool(t)
	store := &repo.Store{DB: pool, Root: t.TempDir()}
	h, err := githttp.New(store)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	dsn, _ := url.Parse(os.Getenv("GITPIT_TEST_DATABASE_URL"))
	q := dsn.Query()
	q.Set("search_path", pool.Config().ConnConfig.RuntimeParams["search_path"])
	dsn.RawQuery = q.Encode()
	t.Setenv("GITPIT_DATABASE_URL", dsn.String())
	t.Setenv("GITPIT_BIN", hookBinary(t))
	t.Setenv("GITPIT_BASE_URL", "http://git.test")

	alice, err := user.Create(ctx, pool, "alice", "", "user", "h")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := auth.CreatePAT(ctx, pool, alice.ID, "t", []string{"repo:write"})
	if err != nil {
		t.Fatal(err)
	}
	rp, err := store.Create(ctx, alice, "r", repo.CreateOpts{Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	remote := func(user, tok string) string {
		u, _ := url.Parse(srv.URL + "/alice/r.git")
		if user != "" {
			u.User = url.UserPassword(user, tok)
		}
		return u.String()
	}
	work := t.TempDir()
	mg(t, work, "init", "-q", ".")
	commit := func(file, content string) {
		os.WriteFile(filepath.Join(work, file), []byte(content), 0o644)
		mg(t, work, "add", ".")
		mg(t, work, "commit", "-q", "-m", "change "+file)
	}
	commit("a.txt", "a\n")
	mg(t, work, "push", remote("alice", tok), "HEAD:refs/heads/main")
	commit("b.txt", "b\n")

	st := &mr.Store{DB: pool, Git: store.Git}
	refs := func() string {
		out, _ := runGit(t, store.Dir(rp), "for-each-ref", "--format=%(refname) %(objectname)")
		return out
	}
	head := func() string { return strings.TrimSpace(mg(t, work, "rev-parse", "HEAD")) }

	// create
	out := mg(t, work, "push", remote("alice", tok), "HEAD:refs/for/main", "-o", "topic=feat", "-o", "title=My title", "-o", "description=Some *words*")
	if !strings.Contains(out, "merge request !1 created: http://git.test/alice/r/merge_requests/1") {
		t.Fatalf("no MR url in push output:\n%s", out)
	}
	m, err := st.Get(ctx, rp.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if m.Title != "My title" || m.Description != "Some *words*" || m.Source != "push" || m.State != "open" || m.TargetBranch != "main" || m.Topic != "feat" || m.HeadSHA != head() || m.Author != "alice" {
		t.Fatalf("unexpected MR %+v", m)
	}
	if r := refs(); strings.Contains(r, "refs/for") || strings.Count(r, "refs/heads/") != 1 || !strings.Contains(r, "refs/merge-requests/1/head "+head()) {
		t.Fatalf("refs after create:\n%s", r)
	}
	var trig int
	pool.QueryRow(ctx, `SELECT count(*) FROM pipeline_triggers WHERE mr_id=$1 AND ref='refs/merge-requests/1/head' AND new_sha=$2`, m.ID, head()).Scan(&trig)
	if trig != 1 {
		t.Fatalf("pipeline trigger rows: %d", trig)
	}

	// update by topic: same MR, head moves, no new MR
	commit("c.txt", "c\n")
	out = mg(t, work, "push", remote("alice", tok), "HEAD:refs/for/main", "-o", "topic=feat")
	if !strings.Contains(out, "merge request !1 updated") {
		t.Fatalf("update output:\n%s", out)
	}
	if m, _ = st.Get(ctx, rp.ID, 1); m.HeadSHA != head() {
		t.Fatalf("head did not move: %s vs %s", m.HeadSHA, head())
	}
	if res, _ := st.List(ctx, rp.ID, mr.Filter{}); res.Open != 1 {
		t.Fatalf("open MRs = %d, want 1", res.Open)
	}
	if r := refs(); !strings.Contains(r, "refs/merge-requests/1/head "+head()) || strings.Count(r, "refs/heads/") != 1 {
		t.Fatalf("refs after update:\n%s", r)
	}

	// a different topic is a new MR; no topic with no title uses the commit subject
	mg(t, work, "push", remote("alice", tok), "HEAD:refs/for/main", "-o", "topic=other")
	mg(t, work, "push", remote("alice", tok), "HEAD:refs/for/main")
	if m2, err := st.Get(ctx, rp.ID, 3); err != nil || m2.Title != "change c.txt" {
		t.Fatalf("MR 3: %+v %v", m2, err)
	}

	// rejections
	out, err = runGit(t, work, "push", remote("alice", tok), "HEAD:refs/for/nope", "-o", "topic=z")
	if err == nil || !strings.Contains(out, "unknown target branch nope") {
		t.Fatalf("unknown branch: %v\n%s", err, out)
	}
	commit("d.txt", "d\n")
	out, err = runGit(t, work, "push", remote("alice", tok), "HEAD:refs/merge-requests/1/head", "-f")
	if err == nil || !strings.Contains(out, "managed by the server") {
		t.Fatalf("direct write to refs/merge-requests: %v\n%s", err, out)
	}
	out, err = runGit(t, work, "push", remote("", ""), "HEAD:refs/for/main")
	if err == nil {
		t.Fatalf("anonymous push must fail:\n%s", out)
	}
	if res, _ := st.List(ctx, rp.ID, mr.Filter{}); res.Open != 3 {
		t.Fatalf("rejected pushes created MRs: open=%d", res.Open)
	}
	if r := refs(); strings.Contains(r, "refs/for") || strings.Count(r, "refs/heads/") != 1 {
		t.Fatalf("refs after rejections:\n%s", r)
	}

	// MRs off: refs/for pushes are refused with a clear message
	if err := store.UpdateSettings(ctx, rp, repo.Settings{Description: rp.Description, Visibility: rp.Visibility, DefaultBranch: rp.DefaultBranch,
		MergeRequestsEnabled: false, IssuesEnabled: true, MRMergeStrategy: "merge"}); err != nil {
		t.Fatal(err)
	}
	out, err = runGit(t, work, "push", remote("alice", tok), "HEAD:refs/for/main", "-o", "topic=feat")
	if err == nil || !strings.Contains(out, "merge requests are disabled") {
		t.Fatalf("MRs off: %v\n%s", err, out)
	}

	// a repo created before this change gets its hooks back from EnsureHooks
	os.Remove(filepath.Join(store.Dir(rp), "hooks", "proc-receive"))
	mg(t, store.Dir(rp), "config", "--unset", "receive.procReceiveRefs")
	if err := store.EnsureHooks(ctx); err != nil {
		t.Fatal(err)
	}
	if out := mg(t, store.Dir(rp), "config", "receive.procReceiveRefs"); strings.TrimSpace(out) != "refs/for" {
		t.Fatalf("procReceiveRefs = %q", out)
	}
	if _, err := os.Stat(filepath.Join(store.Dir(rp), "hooks", "proc-receive")); err != nil {
		t.Fatal(err)
	}
}
