package web

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitpit/internal/db"
	"gitpit/internal/repo"
)

func TestCodenavAndSearch(t *testing.T) {
	ctx := context.Background()
	pool := db.TestPool(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir()})
	alice := addUser(t, pool, "alice", "user")
	addUser(t, pool, "bob", "user")
	rp, err := s.Repos.Create(ctx, alice, "proj", repo.CreateOpts{Visibility: "private", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	a, b, anon := newClient(t, h), newClient(t, h), newClient(t, h)
	a.login("alice", "password123")
	b.login("bob", "password123")
	get := func(c *client, p string, code int) string {
		t.Helper()
		w := c.do("GET", p, nil)
		if w.Code != code {
			t.Fatalf("GET %s: %d\n%s", p, w.Code, w.Body)
		}
		return w.Body.String()
	}

	wd := t.TempDir()
	for p, c := range map[string]string{
		"main.go":    "package main\n\nfunc Helper() {}\n\nfunc main() { Helper() }\n",
		"util/u.go":  "package util\n\nfunc Use() { Helper() }\n",
		"notes.txt":  "Helper notes <b>x</b>\n",
		"script.lua": "print('Helper')\n",
	} {
		os.MkdirAll(filepath.Dir(filepath.Join(wd, p)), 0o755)
		os.WriteFile(filepath.Join(wd, p), []byte(c), 0o644)
	}
	sh(t, wd, "init", "-q", "-b", "main")
	sh(t, wd, "add", ".")
	sh(t, wd, "commit", "-qm", "one")
	sh(t, wd, "push", "-q", s.Repos.Dir(rp), "main")

	// first view queues indexing and says so; no clickable symbols yet
	if p := get(a, "/alice/proj/blob/main/main.go", 200); !strings.Contains(p, "indexing") || strings.Contains(p, `class="sym"`) {
		t.Fatal("expected indexing notice without symbols")
	}
	if p := get(a, "/alice/proj/codenav?name=Helper&path=main.go", 200); !strings.Contains(p, "Indexing") {
		t.Fatalf("panel while indexing:\n%s", p)
	}
	s.Codenav.Drain(ctx)

	p := get(a, "/alice/proj/blob/main/main.go", 200)
	if !strings.Contains(p, `data-sym="Helper"`) {
		t.Fatalf("blob has no clickable Helper:\n%s", p)
	}
	if !strings.Contains(p, `data-nav="/alice/proj/codenav"`) {
		t.Fatal("blob misses the panel hook")
	}
	q := url.Values{"ref": {"main"}, "name": {"Helper"}, "path": {"util/u.go"}, "line": {"3"}}.Encode()
	panel := get(a, "/alice/proj/codenav?"+q, 200)
	for _, want := range []string{"Definitions", "/alice/proj/blob/main/main.go?sym=Helper#L3", "References", "/alice/proj/blob/main/util/u.go?sym=Helper#L3", "<mark>Helper</mark>"} {
		if !strings.Contains(panel, want) {
			t.Errorf("panel misses %q:\n%s", want, panel)
		}
	}
	if strings.Contains(panel, "<html") {
		t.Error("panel must be a fragment")
	}
	// unsupported language: search-based fallback with the caveat
	fb := get(a, "/alice/proj/codenav?name=Helper&path=script.lua", 200)
	if !strings.Contains(fb, "may be imprecise") || !strings.Contains(fb, "script.lua") {
		t.Fatalf("fallback:\n%s", fb)
	}

	sp := get(a, "/alice/proj/search?q=helper", 200)
	for _, want := range []string{"<mark>Helper</mark>", "main.go", "notes.txt", "Symbols", "/alice/proj/blob/main/main.go#L3"} {
		if !strings.Contains(sp, want) {
			t.Errorf("search misses %q:\n%s", want, sp)
		}
	}
	if strings.Contains(sp, "<b>x</b>") {
		t.Error("snippet not escaped")
	}
	// symbols tab: sym: prefix, exact match first, kind/language filters, facets
	ss := get(a, "/alice/proj/search?q=sym:helper", 200)
	for _, want := range []string{"<mark>Helper</mark>", "main.go:3", "Go", "Kind", "Language", `aria-current="page">`} {
		if !strings.Contains(ss, want) {
			t.Errorf("symbols tab misses %q:\n%s", want, ss)
		}
	}
	if p := get(a, "/alice/proj/search?q=helper&type=symbols&lang=python", 200); !strings.Contains(p, "No symbols found") {
		t.Errorf("lang filter should empty the list:\n%s", p)
	}
	if p := get(a, "/alice/proj/search?q=helper&type=symbols&kind=function&lang=go", 200); !strings.Contains(p, "main.go:3") {
		t.Errorf("kind+lang filter:\n%s", p)
	}
	if p := get(a, "/alice/proj/search?q=zzzzqq", 200); !strings.Contains(p, "No code matches") {
		t.Errorf("empty state:\n%s", p)
	}
	if p := get(a, "/alice/proj/search?q=ab", 200); !strings.Contains(p, "at least 3") {
		t.Error("short query hint")
	}
	if p := get(a, "/alice/proj", 200); !strings.Contains(p, `action="/alice/proj/search"`) {
		t.Error("search box missing in repo header")
	}

	// private repo: strangers get 404 on every code nav / search route
	for _, path := range []string{"/alice/proj/codenav?" + q, "/alice/proj/search?q=helper"} {
		get(b, path, 404)
		get(anon, path, 404)
	}
}
