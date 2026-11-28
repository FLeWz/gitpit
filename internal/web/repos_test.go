package web

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gitpit/internal/auth"
	"gitpit/internal/db"
	"gitpit/internal/repo"
)

func TestReposUI(t *testing.T) {
	ctx := context.Background()
	pool := db.TestPool(t)
	dir := t.TempDir()
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: dir, SSHHost: "git.test", SSHPort: "2222"})
	alice, bob := addUser(t, pool, "alice", "user"), addUser(t, pool, "bob", "user")
	h := s.Handler()
	a, b, anon := newClient(t, h), newClient(t, h), newClient(t, h)
	a.login("alice", "password123")
	b.login("bob", "password123")

	if w := anon.do("GET", "/", nil); w.Code != 303 {
		t.Fatalf("logged-out /: %d", w.Code)
	}
	if w := anon.do("GET", "/new", nil); w.Code != 303 {
		t.Fatalf("anonymous /new: %d", w.Code)
	}
	if w := a.post("/new", url.Values{"name": {"x.git"}}); w.Code != 422 {
		t.Fatalf("bad name: %d", w.Code)
	}
	if w := a.post("/new", url.Values{"name": {"secret"}, "visibility": {"private"}, "readme": {"on"}, "description": {"top secret"}}); w.Code != 303 || w.Header().Get("Location") != "/alice/secret" {
		t.Fatalf("create: %d %s", w.Code, w.Header().Get("Location"))
	}
	a.post("/new", url.Values{"name": {"open"}, "visibility": {"public"}})
	if _, err := os.Stat(filepath.Join(dir, "repos/alice/secret.git/HEAD")); err != nil {
		t.Fatal(err)
	}

	// profile: owner sees both, bob only the public one, anonymous none; "/" is your own profile
	body := func(c *client, path string, code int) string {
		t.Helper()
		w := c.do("GET", path, nil)
		if w.Code != code {
			t.Fatalf("GET %s: %d", path, w.Code)
		}
		p := w.Body.String()
		if i := strings.Index(p, `class="rail-main"`); i >= 0 {
			p = p[i:] // the repositories rail lists other repos; these checks are about the page itself
		}
		return p
	}
	if p := body(a, "/", 200); !strings.Contains(p, "/alice/secret") || !strings.Contains(p, "/alice/open") {
		t.Fatal("owner profile misses repos")
	}
	if p := body(b, "/alice", 200); strings.Contains(p, "secret") || !strings.Contains(p, "/alice/open") {
		t.Fatalf("bob sees wrong repos:\n%s", p)
	}
	if p := body(anon, "/alice", 200); strings.Contains(p, "/alice/open") {
		t.Fatal("anonymous sees repos without allow_anonymous_read")
	}
	if p := body(a, "/alice?q=sec&visibility=private&sort=name", 200); !strings.Contains(p, "/alice/secret") || strings.Contains(p, "/alice/open") {
		t.Fatal("filters")
	}
	body(a, "/nobody", 404)
	body(a, "/login/x", 404) // reserved word, not a user
	body(a, "/alice@x.org", 404)

	// repo page: private is a 404 for others and anonymous, clone URLs + empty instructions for allowed
	body(b, "/alice/secret", 404)
	body(anon, "/alice/secret", 404)
	body(a, "/alice/nope", 404)
	if p := body(a, "/alice/open", 200); !strings.Contains(p, "http://git.test/alice/open.git") || !strings.Contains(p, "ssh://git@git.test:2222/alice/open.git") || !strings.Contains(p, "This repository is empty") {
		t.Fatalf("repo page:\n%s", p)
	}
	if p := body(a, "/alice/secret", 200); strings.Contains(p, "This repository is empty") {
		t.Fatal("repo with README shown as empty")
	}
	body(b, "/alice/open", 200)
	body(b, "/alice/open/settings", 403)
	body(anon, "/alice/open/settings", 404) // anonymous read is off
	body(a, "/alice/open/settings", 200)
	if w := b.post("/alice/open/settings", url.Values{"visibility": {"private"}}); w.Code != 403 {
		t.Fatalf("non-admin settings save: %d", w.Code)
	}

	// collaborators: bob (write) can't open settings; admin level can
	a.post("/alice/secret/settings/collaborators", url.Values{"username": {"bob"}, "level": {"write"}})
	body(b, "/alice/secret", 200)
	body(b, "/alice/secret/settings", 403)
	a.post("/alice/secret/settings/collaborators", url.Values{"username": {"bob"}, "level": {"admin"}})
	body(b, "/alice/secret/settings/collaborators", 200)
	if w := b.post("/alice/secret/settings/delete", url.Values{"confirm": {"alice/secret"}}); w.Code != 403 {
		t.Fatalf("collaborator-admin delete: %d (owner only)", w.Code)
	}
	if w := a.post("/alice/secret/settings/collaborators/"+strconv.FormatInt(bob.ID, 10)+"/remove", nil); w.Code != 200 {
		t.Fatalf("remove collaborator: %d", w.Code)
	}
	body(b, "/alice/secret", 404)

	// settings save, archive, rename, delete confirmation
	if w := a.post("/alice/open/settings", url.Values{"description": {"d"}, "default_branch": {"trunk"}, "visibility": {"public"}, "merge_strategy": {"squash"}}); w.Code != 200 || !strings.Contains(w.Body.String(), "Settings saved") {
		t.Fatalf("save: %d", w.Code)
	}
	if r, _ := s.Repos.Get(ctx, alice, "alice", "open"); r.MergeRequestsEnabled || r.DefaultBranch != "trunk" || r.MRMergeStrategy != "squash" {
		t.Fatalf("not persisted: %+v", r)
	}
	a.post("/alice/open/settings/archive", nil)
	if r, _ := s.Repos.Get(ctx, alice, "alice", "open"); !r.Archived || repo.Can(alice, r, repo.Write) {
		t.Fatal("archive")
	}
	if w := a.post("/alice/open/settings/rename", url.Values{"name": {"opened"}}); w.Code != 303 || w.Header().Get("Location") != "/alice/opened/settings" {
		t.Fatalf("rename: %d %s", w.Code, w.Header().Get("Location"))
	}
	if w := a.post("/alice/opened/settings/delete", url.Values{"confirm": {"wrong"}}); w.Code != 422 {
		t.Fatalf("delete without confirmation: %d", w.Code)
	}
	if w := a.post("/alice/opened/settings/delete", url.Values{"confirm": {"alice/opened"}}); w.Code != 303 {
		t.Fatalf("delete: %d", w.Code)
	}
	body(a, "/alice/opened", 404)
	if _, err := os.Stat(filepath.Join(dir, "repos/alice/opened.git")); !os.IsNotExist(err) {
		t.Fatal("dir remains after delete")
	}

	// anonymous profile once the instance allows it
	auth.SetSetting(ctx, pool, "allow_anonymous_read", "true")
	a.post("/new", url.Values{"name": {"pub2"}, "visibility": {"public"}})
	if p := body(anon, "/alice", 200); !strings.Contains(p, "/alice/pub2") || strings.Contains(p, "secret") {
		t.Fatal("anonymous profile with allow_anonymous_read")
	}
	body(anon, "/alice/pub2", 200)
}

func TestBranchProtectionUI(t *testing.T) {
	pool := db.TestPool(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir()})
	addUser(t, pool, "alice", "user")
	addUser(t, pool, "bob", "user")
	h := s.Handler()
	a, b := newClient(t, h), newClient(t, h)
	a.login("alice", "password123")
	b.login("bob", "password123")
	a.post("/new", url.Values{"name": {"open"}, "visibility": {"public"}})
	if w := b.do("GET", "/alice/open/settings/branches", nil); w.Code != 403 && w.Code != 404 {
		t.Fatalf("non-admin GET: %d", w.Code)
	}
	if w := b.post("/alice/open/settings/branches", url.Values{"pattern": {"main"}}); w.Code != 403 && w.Code != 404 {
		t.Fatalf("non-admin POST: %d", w.Code)
	}
	if w := a.post("/alice/open/settings/branches", url.Values{"pattern": {"rel/*"}, "require_mr": {"on"}}); w.Code != 200 || !strings.Contains(w.Body.String(), "rel/*") {
		t.Fatalf("add: %d", w.Code)
	}
	if w := a.post("/alice/open/settings/branches", url.Values{"pattern": {"a b"}}); w.Code != 422 {
		t.Fatalf("bad pattern: %d", w.Code)
	}
	rules, _ := repo.ListProtections(context.Background(), pool, 1)
	if len(rules) != 1 || !rules[0].RequireMR || rules[0].BlockForcePush {
		t.Fatalf("rules: %+v", rules)
	}
	if w := a.post("/alice/open/settings/branches/"+strconv.FormatInt(rules[0].ID, 10)+"/delete", url.Values{}); w.Code != 200 || strings.Contains(w.Body.String(), "<code>rel/*") {
		t.Fatalf("delete: %d", w.Code)
	}
}
