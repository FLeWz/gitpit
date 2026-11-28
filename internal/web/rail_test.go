package web

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"gitpit/internal/db"
	"gitpit/internal/repo"
)

func TestRailMatrixAndMarkup(t *testing.T) {
	ctx := context.Background()
	pool := db.TestPool(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir()})
	alice, bob := addUser(t, pool, "alice", "user"), addUser(t, pool, "bob", "user")
	carol := addUser(t, pool, "carol", "user")
	mk := func(o, name, vis string) {
		u := alice
		switch o {
		case "bob":
			u = bob
		case "carol":
			u = carol
		}
		if _, err := s.Repos.Create(ctx, u, name, repo.CreateOpts{Visibility: vis, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	mk("alice", "apub", "public")
	mk("alice", "apriv", "private")
	mk("bob", "bpub", "public")
	mk("bob", "bpriv", "private")
	mk("carol", "cshared", "private")
	cs, _ := s.Repos.Get(ctx, carol, "carol", "cshared")
	if err := s.Repos.SetCollaborator(ctx, cs, "alice", "read"); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	al, bo, st, anon := newClient(t, h), newClient(t, h), newClient(t, h), newClient(t, h)
	al.login("alice", "password123")
	bo.login("bob", "password123")
	addUser(t, pool, "dave", "user")
	st.login("dave", "password123")

	page := func(c *client) string {
		w := c.do("GET", "/alice/apub", nil)
		if w.Code != 200 {
			t.Fatalf("GET: %d", w.Code)
		}
		return w.Body.String()
	}
	rows := func(p string) string { i := strings.Index(p, `id="reporail"`); return p[i:] }
	has := func(p, repo string) bool { return strings.Contains(p, `data-q="`+repo+`"`) }
	check := func(who string, p string, want, deny []string) {
		t.Helper()
		for _, r := range want {
			if !has(p, r) {
				t.Errorf("%s misses %s", who, r)
			}
		}
		for _, r := range deny {
			if has(p, r) {
				t.Errorf("%s sees %s", who, r)
			}
		}
	}
	pa := rows(page(al))
	check("alice(owner/collab)", pa, []string{"alice/apub", "alice/apriv", "bob/bpub", "carol/cshared"}, []string{"bob/bpriv"})
	if strings.Index(pa, "Your repositories") > strings.Index(pa, "<details") || !strings.Contains(pa, `rail-cur" href="/alice/apub"`) {
		t.Error("own group first / current highlight missing")
	}
	check("bob", rows(page(bo)), []string{"alice/apub", "bob/bpub", "bob/bpriv"}, []string{"alice/apriv", "carol/cshared"})
	check("stranger", rows(page(st)), []string{"alice/apub", "bob/bpub"}, []string{"alice/apriv", "bob/bpriv", "carol/cshared"})
	// anonymous: nothing until allow_anonymous_read is on; a public repo page is then served with public repos only
	if w := anon.do("GET", "/alice/apub", nil); w.Code != 404 {
		t.Fatalf("anon without allow_anonymous_read: %d", w.Code)
	}
	pool.Exec(ctx, `INSERT INTO settings (key, value) VALUES ('allow_anonymous_read','true') ON CONFLICT (key) DO UPDATE SET value='true'`)
	check("anonymous", rows(page(anon)), []string{"alice/apub", "bob/bpub"}, []string{"alice/apriv", "bob/bpriv", "carol/cshared", "Your repositories"})
	// no rail on auth/settings/admin/error pages; dashboard has it
	for _, p := range []string{"/settings/password", "/nope/nope"} {
		if strings.Contains(al.do("GET", p, nil).Body.String(), `id="reporail"`) {
			t.Errorf("rail on %s", p)
		}
	}
	if !strings.Contains(al.do("GET", "/", nil).Body.String(), `id="reporail"`) {
		t.Error("dashboard has no rail")
	}
	if strings.Contains(newClient(t, h).do("GET", "/login", nil).Body.String(), `id="reporail"`) {
		t.Error("rail on login")
	}
}

func TestRailBlobTabsAndConstantQueries(t *testing.T) {
	ctx := context.Background()
	pool, qc := db.TestPoolCounted(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir()})
	alice := addUser(t, pool, "alice", "user")
	if _, err := s.Repos.Create(ctx, alice, "proj", repo.CreateOpts{Visibility: "public", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	a := newClient(t, s.Handler())
	a.login("alice", "password123")
	count := func() int {
		a.do("GET", "/alice/proj", nil) // warm up
		before := qc.N()
		if w := a.do("GET", "/alice/proj", nil); w.Code != 200 {
			t.Fatal(w.Code)
		}
		return qc.N() - before
	}
	few := count()
	for i := 0; i < 30; i++ {
		if _, err := s.Repos.Create(ctx, alice, fmt.Sprintf("r%d", i), repo.CreateOpts{Visibility: "public", DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	if many := count(); many != few {
		t.Fatalf("queries grow with repo count: %d vs %d", few, many)
	}
}
