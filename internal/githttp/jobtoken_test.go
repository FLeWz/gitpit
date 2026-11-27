package githttp

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"gitpit/internal/ci"
	"gitpit/internal/db"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

// A CI job token may fetch its own repo while the job runs, nothing else.
func TestJobTokenFetchOnly(t *testing.T) {
	ctx := context.Background()
	pool := db.TestPool(t)
	store := &repo.Store{DB: pool, Root: t.TempDir()}
	h, err := New(store)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	u, _ := user.Create(ctx, pool, "alice", "", "user", "h")
	mine, err := store.Create(ctx, u, "mine", repo.CreateOpts{})
	if err != nil {
		t.Fatal(err)
	}
	other, _ := store.Create(ctx, u, "other", repo.CreateOpts{})

	work := t.TempDir()
	os.WriteFile(work+"/"+ci.ConfigFile, []byte("j: {script: [x]}\n"), 0o644)
	runGit(t, work, "init", "-q", "-b", "main")
	runGit(t, work, "add", "-A")
	if out, err := runGit(t, work, "commit", "-q", "-m", "c"); err != nil {
		t.Fatal(out)
	}
	for _, r := range []*repo.Repo{mine, other} {
		if out, err := runGit(t, work, "push", "-q", store.Dir(r), "HEAD:refs/heads/main"); err != nil {
			t.Fatal(out)
		}
	}
	sha, _ := runGit(t, work, "rev-parse", "HEAD")

	st := ci.NewStore(pool, store, "s", srv.URL)
	reg, _, _ := st.NewRegistrationToken(ctx, nil)
	rt, err := st.Register(ctx, reg, "r", nil, []string{"docker"}, "")
	if err != nil {
		t.Fatal(err)
	}
	rn, _ := st.AuthRunner(ctx, rt)
	if _, err := st.CreatePipeline(ctx, mine, "refs/heads/main", strings.TrimSpace(sha), "push", nil, u); err != nil {
		t.Fatal(err)
	}
	c, err := st.Claim(ctx, rn)
	if err != nil || c == nil {
		t.Fatalf("claim: %v %v", c, err)
	}
	url := func(name string) string {
		return strings.Replace(srv.URL, "http://", "http://gitpit-ci-token:"+c.Token+"@", 1) + "/alice/" + name + ".git"
	}
	if out, err := runGit(t, work, "ls-remote", url("mine")); err != nil || !strings.Contains(out, "refs/heads/main") {
		t.Fatalf("fetch own repo: %v %s", err, out)
	}
	clone := t.TempDir()
	if out, err := runGit(t, clone, "clone", "-q", url("mine"), clone+"/c"); err != nil {
		t.Fatalf("clone own repo: %s", out)
	}
	if out, err := runGit(t, work, "push", url("mine"), "HEAD:refs/heads/evil"); err == nil {
		t.Fatalf("job token pushed: %s", out)
	}
	if out, err := runGit(t, work, "ls-remote", url("other")); err == nil {
		t.Fatalf("job token read another private repo: %s", out)
	}
	bad := strings.Replace(url("mine"), c.Token, "gpj_wrong", 1)
	if out, err := runGit(t, work, "ls-remote", bad); err == nil {
		t.Fatalf("wrong token accepted: %s", out)
	}
	if _, err := st.ReportStatus(ctx, rn.ID, c.Job.ID, ci.Success, nil); err != nil {
		t.Fatal(err)
	}
	if out, err := runGit(t, work, "ls-remote", url("mine")); err == nil {
		t.Fatalf("token still valid after the job finished: %s", out)
	}
}
