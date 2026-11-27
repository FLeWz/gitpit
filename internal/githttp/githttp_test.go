package githttp

import (
	"bufio"
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gitpit/internal/auth"
	"gitpit/internal/db"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

// runGit runs real git (no prompts, no user config) and returns combined output.
func runGit(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "credential.helper=", "-c", "user.name=t", "-c", "user.email=t@x.test", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestSmartHTTPEndToEnd(t *testing.T) {
	ctx := context.Background()
	pool := db.TestPool(t)
	store := &repo.Store{DB: pool, Root: t.TempDir()}
	h, err := New(store)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	mk := func(name string) *user.User {
		u, err := user.Create(ctx, pool, name, "", "user", "h")
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	pat := func(u *user.User, scopes ...string) string {
		tok, err := auth.CreatePAT(ctx, pool, u.ID, "t", scopes)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	alice, bob := mk("alice"), mk("bob")
	rw, ro, bobTok := pat(alice, "repo:write"), pat(alice, "repo:read"), pat(bob, "repo:write")
	for _, c := range []struct{ name, vis string }{{"priv", "private"}, {"pub", "public"}} {
		if _, err := store.Create(ctx, alice, c.name, repo.CreateOpts{Visibility: c.vis, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	remote := func(user, tok, repoName string) string {
		u, _ := url.Parse(srv.URL + "/alice/" + repoName + ".git")
		if user != "" {
			u.User = url.UserPassword(user, tok)
		}
		return u.String()
	}
	work := t.TempDir()
	ok := func(out string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatalf("git failed: %v\n%s", err, out)
		}
		return out
	}
	fails := func(what string, out string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected failure, got success:\n%s", what, out)
		}
	}

	// clone empty repo, commit (incl. a 3 MB incompressible blob => chunked POST), push
	a := filepath.Join(work, "a")
	ok(runGit(t, work, "clone", remote("alice", rw, "priv"), a))
	big := make([]byte, 3<<20)
	rand.Read(big)
	os.WriteFile(filepath.Join(a, "hello.txt"), []byte("hi\n"), 0o644)
	os.WriteFile(filepath.Join(a, "big.bin"), big, 0o644)
	ok(runGit(t, a, "add", "."))
	ok(runGit(t, a, "commit", "-m", "first"))
	ok(runGit(t, a, "push", "origin", "HEAD:refs/heads/main"))

	// clone again with the read-only token
	b := filepath.Join(work, "b")
	ok(runGit(t, work, "clone", remote("alice", ro, "priv"), b))
	if got, _ := os.ReadFile(filepath.Join(b, "hello.txt")); string(got) != "hi\n" {
		t.Fatalf("cloned content %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(b, "big.bin")); string(got) != string(big) {
		t.Fatal("big blob differs after round trip")
	}

	// rejects: bad token, wrong username, account-style password, read-scope push, no creds
	out, err := runGit(t, work, "clone", remote("alice", "gpt_wrong", "priv"), filepath.Join(work, "x1"))
	fails("bad PAT", out, err)
	out, err = runGit(t, work, "clone", remote("mallory", rw, "priv"), filepath.Join(work, "x2"))
	fails("token of another username", out, err)
	os.WriteFile(filepath.Join(b, "new.txt"), []byte("n"), 0o644)
	ok(runGit(t, b, "add", "."))
	ok(runGit(t, b, "commit", "-m", "second"))
	out, err = runGit(t, b, "push", "origin", "HEAD:refs/heads/main")
	fails("read-scope push", out, err)
	out, err = runGit(t, work, "clone", remote("", "", "priv"), filepath.Join(work, "x3"))
	fails("anonymous private clone", out, err)

	// private repo is hidden from other users; public is readable by any logged-in user but not writable
	out, err = runGit(t, work, "clone", remote("bob", bobTok, "priv"), filepath.Join(work, "x4"))
	fails("stranger clones private", out, err)
	c := filepath.Join(work, "c")
	ok(runGit(t, work, "clone", remote("bob", bobTok, "pub"), c))
	os.WriteFile(filepath.Join(c, "f"), []byte("n"), 0o644)
	ok(runGit(t, c, "add", "."))
	ok(runGit(t, c, "commit", "-m", "x"))
	out, err = runGit(t, c, "push", "origin", "HEAD:refs/heads/main")
	fails("stranger pushes to public", out, err)

	// anonymous fetch only when public AND allow_anonymous_read; anonymous push never
	out, err = runGit(t, work, "clone", remote("", "", "pub"), filepath.Join(work, "x5"))
	fails("anonymous public clone, setting off", out, err)
	if err := auth.SetSetting(ctx, pool, "allow_anonymous_read", "true"); err != nil {
		t.Fatal(err)
	}
	ok(runGit(t, work, "clone", remote("", "", "pub"), filepath.Join(work, "x6")))
	out, err = runGit(t, work, "clone", remote("", "", "priv"), filepath.Join(work, "x7"))
	fails("anonymous private clone, setting on", out, err)
	out, err = runGit(t, c, "push", remote("", "", "pub"), "HEAD:refs/heads/main")
	fails("anonymous push", out, err)

	// archived repos are read-only over git too
	r, _ := store.Get(ctx, alice, "alice", "priv")
	store.SetArchived(ctx, r, true)
	out, err = runGit(t, a, "push", "origin", "HEAD:refs/heads/other")
	fails("push to archived", out, err)
	ok(runGit(t, work, "clone", remote("alice", rw, "priv"), filepath.Join(work, "x8")))
}

func TestHTTPRejections(t *testing.T) {
	pool := db.TestPool(t)
	store := &repo.Store{DB: pool, Root: t.TempDir()}
	h, _ := New(store)
	for _, c := range []struct {
		path string
		want int
	}{
		{"/alice/r.git/HEAD", 404}, {"/alice/r.git/objects/info/packs", 404}, {"/alice/r.git/../../etc/passwd", 404},
		{"/alice/r.git/info/refs", 401}, // unknown repo looks like a private one
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", c.path+"?service=git-upload-pack", nil))
		if rec.Code != c.want {
			t.Errorf("%s: got %d want %d", c.path, rec.Code, c.want)
		}
		if c.want == 401 && !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Basic") {
			t.Errorf("%s: no challenge", c.path)
		}
	}
}

func TestAnonNeedsAuth(t *testing.T) {
	pkt := func(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }
	z := strings.Repeat("0", 40)
	for _, c := range []struct {
		ref  string
		want bool
	}{{"refs/for/main", false}, {"refs/heads/main", true}} {
		body := pkt(z+" "+z+" "+c.ref+"\x00report-status\n") + "0000PACK"
		if got := anonNeedsAuth(bufio.NewReader(strings.NewReader(body))); got != c.want {
			t.Errorf("%s: got %v", c.ref, got)
		}
	}
}

// Account password (username or email) works for git over HTTP; wrong ones fail and are rate limited.
func TestGitPasswordAuth(t *testing.T) {
	ctx := context.Background()
	pool := db.TestPool(t)
	store := &repo.Store{DB: pool, Root: t.TempDir()}
	h, _ := New(store)
	srv := httptest.NewServer(h)
	defer srv.Close()
	hash, err := auth.HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	alice, err := user.Create(ctx, pool, "alice", "alice@x.test", "user", hash)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(ctx, alice, "priv", repo.CreateOpts{Visibility: "private", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	remote := func(login, pw string) string {
		u, _ := url.Parse(srv.URL + "/alice/priv.git")
		u.User = url.UserPassword(login, pw)
		return u.String()
	}
	work := t.TempDir()
	for i, login := range []string{"alice", "alice@x.test"} {
		d := filepath.Join(work, "ok"+strconv.Itoa(i))
		if out, err := runGit(t, work, "clone", remote(login, "correct horse"), d); err != nil {
			t.Fatalf("clone with password as %q: %v\n%s", login, err, out)
		}
	}
	d := filepath.Join(work, "ok0")
	os.WriteFile(filepath.Join(d, "f"), []byte("x"), 0o644)
	runGit(t, d, "add", ".")
	runGit(t, d, "commit", "-m", "x")
	if out, err := runGit(t, d, "push", "origin", "HEAD:refs/heads/main"); err != nil {
		t.Fatalf("push with password: %v\n%s", err, out)
	}
	if out, err := runGit(t, work, "clone", remote("alice", "wrong"), filepath.Join(work, "bad")); err == nil {
		t.Fatalf("wrong password accepted:\n%s", out)
	}
	// hammering wrong passwords ends in 429
	var last int
	for i := 0; i < 60; i++ {
		req, _ := http.NewRequest("GET", srv.URL+"/alice/priv.git/info/refs?service=git-upload-pack", nil)
		req.SetBasicAuth("alice", "wrong"+strconv.Itoa(i))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		last = resp.StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after many failures, got %d", last)
	}
}
