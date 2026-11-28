package web

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gitpit/internal/db"
	"gitpit/internal/repo"
)

func sh(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@x")
	if b, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, b)
	}
}

func TestBrowse(t *testing.T) {
	ctx := context.Background()
	pool := db.TestPool(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir(), SSHHost: "git.test", SSHPort: "2222"})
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
	if p := get(a, "/alice/proj", 200); !strings.Contains(p, "This repository is empty") {
		t.Fatal("empty repo page")
	}

	// push a work tree: main (2 commits), branch feature/x, tag v1
	wd := t.TempDir()
	w := func(name, content string) {
		os.MkdirAll(filepath.Dir(filepath.Join(wd, name)), 0o755)
		os.WriteFile(filepath.Join(wd, name), []byte(content), 0o644)
	}
	sh(t, wd, "init", "-q", "-b", "main")
	w("README.md", "# Title\n\n<script>alert(1)</script>\n[x](javascript:alert(1))\n")
	w("src/main.go", "package main\n\nfunc main() {}\n")
	w("page.html", "<h1>x</h1>")
	w("bin.dat", "a\x00b")
	sh(t, wd, "add", ".")
	sh(t, wd, "commit", "-qm", "first")
	sh(t, wd, "tag", "v1")
	w("src/main.go", "package main\n\nfunc main() { println(1) }\n")
	sh(t, wd, "commit", "-qam", "second\n\nlong body")
	sh(t, wd, "checkout", "-qb", "feature/x")
	w("x.txt", "feature file\n")
	sh(t, wd, "add", ".")
	sh(t, wd, "commit", "-qm", "on feature")
	sh(t, wd, "push", "-q", s.Repos.Dir(rp), "main", "feature/x", "v1")

	home := get(a, "/alice/proj", 200)
	for _, want := range []string{"src", "README.md", "second", "Title", "http://git.test/alice/proj.git", "ssh://git@git.test:2222/alice/proj.git"} {
		if !strings.Contains(home, want) {
			t.Errorf("home misses %q", want)
		}
	}
	if strings.Contains(home, "<script>alert") || strings.Contains(home, "javascript:") {
		t.Error("README not sanitized")
	}
	if p := get(a, "/alice/proj/tree/main/src", 200); !strings.Contains(p, "main.go") || !strings.Contains(p, "/alice/proj/blob/main/src/main.go") {
		t.Errorf("tree:\n%s", p)
	}
	// ref with a slash
	if p := get(a, "/alice/proj/tree/feature/x", 200); !strings.Contains(p, "x.txt") {
		t.Error("slash ref tree")
	}
	if p := get(a, "/alice/proj/blob/feature/x/x.txt", 200); !strings.Contains(p, "feature file") {
		t.Error("slash ref blob")
	}

	// markdown files render by default (sanitized); ?display=source shows the code view
	md := get(a, "/alice/proj/blob/main/README.md", 200)
	if !strings.Contains(md, "<h1") || !strings.Contains(md, "markdown-body") || strings.Contains(md, `class="blob chroma"`) ||
		strings.Contains(md, "<script>alert") || strings.Contains(md, "javascript:") || strings.Contains(md, "data-nav=") {
		t.Fatalf("markdown blob not rendered/sanitized:\n%s", md)
	}
	if src := get(a, "/alice/proj/blob/main/README.md?display=source", 200); !strings.Contains(src, `class="blob chroma"`) || strings.Contains(src, `<h1 id=`) {
		t.Fatal("?display=source does not show the code view")
	}
	if code := get(a, "/alice/proj/blob/main/src/main.go", 200); !strings.Contains(code, `class="blob chroma"`) || strings.Contains(code, "Preview</a>") {
		t.Fatal("non-markdown file changed")
	}
	// blob: highlighted, anchors, raw/blame links
	p := get(a, "/alice/proj/blob/main/src/main.go", 200)
	if !strings.Contains(p, `data-pane="repos"`) || !strings.Contains(p, `id="ft-repos"`) || strings.Contains(p, `id="reporail"`) {
		t.Fatal("blob page: Files|Repositories tabs in the tree pane, no second left column")
	}
	for _, want := range []string{`id="L3"`, `href="#L3"`, `class="kd"`, "/alice/proj/raw/main/src/main.go", "/alice/proj/blame/main/src/main.go"} {
		if !strings.Contains(p, want) {
			t.Errorf("blob misses %q", want)
		}
	}
	if p := get(a, "/alice/proj/blob/main/bin.dat", 200); !strings.Contains(p, "View raw") || strings.Contains(p, `id="L1"`) {
		t.Error("binary blob")
	}
	// raw headers
	r := a.do("GET", "/alice/proj/raw/main/src/main.go", nil)
	if ct := r.Header().Get("Content-Type"); r.Code != 200 || !strings.HasPrefix(ct, "text/plain") || r.Header().Get("X-Content-Type-Options") != "nosniff" || r.Header().Get("Content-Disposition") != "" {
		t.Errorf("raw go: %d %v", r.Code, r.Header())
	}
	if r := a.do("GET", "/alice/proj/raw/main/page.html", nil); !strings.HasPrefix(r.Header().Get("Content-Disposition"), "attachment") || !strings.HasPrefix(r.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("raw html: %v", r.Header())
	}
	if p := get(a, "/alice/proj/blame/main/src/main.go", 200); !strings.Contains(p, "first") || !strings.Contains(p, "second") {
		t.Error("blame")
	}
	if p := get(a, "/alice/proj/commits/main", 200); !strings.Contains(p, "first") || !strings.Contains(p, "second") || strings.Contains(p, "on feature") {
		t.Error("commits")
	}
	get(a, "/alice/proj/commits/feature/x", 200)
	if p := get(a, "/alice/proj/commit/v1", 200); !strings.Contains(p, "src/main.go") {
		t.Error("commit v1")
	}
	cp := get(a, "/alice/proj/commit/main", 200)
	if !strings.Contains(cp, "long body") || !strings.Contains(cp, "println(1)") || !strings.Contains(cp, "+1") {
		t.Errorf("commit diff:\n%s", cp)
	}
	if p := get(a, "/alice/proj/commit/main?view=split", 200); !strings.Contains(p, "println(1)") {
		t.Error("split diff")
	}
	if p := get(a, "/alice/proj/branches", 200); !strings.Contains(p, "feature/x") || !strings.Contains(p, "default") {
		t.Error("branches")
	}
	if p := get(a, "/alice/proj/tags", 200); !strings.Contains(p, "v1") {
		t.Error("tags")
	}
	if p := get(a, "/alice/proj/compare/main...feature/x", 200); !strings.Contains(p, "x.txt") {
		t.Error("compare")
	}
	if w := a.do("GET", "/alice/proj/compare/?a=v1&b=main", nil); w.Code != 303 || w.Header().Get("Location") != "/alice/proj/compare/v1...main" {
		t.Errorf("compare form: %d %s", w.Code, w.Header().Get("Location"))
	}
	if r := get(a, "/static/chroma.css", 200); !strings.Contains(r, "prefers-color-scheme:dark") || !strings.Contains(r, ".chroma") {
		t.Error("chroma css")
	}

	// 404s and traversal
	for _, u := range []string{"/alice/proj/tree/nope", "/alice/proj/tree/main/nope", "/alice/proj/blob/main/src", "/alice/proj/blob/main/nope.go",
		"/alice/proj/commit/deadbeef", "/alice/proj/commit/-x", "/alice/proj/compare/main...nope", "/alice/proj/commits/nope"} {
		get(a, u, 404)
	}
	for _, u := range []string{"/alice/proj/blob/main/../../../etc/passwd", "/alice/proj/raw/main/%2e%2e/x"} {
		if w := a.do("GET", u, nil); w.Code == 200 {
			t.Errorf("traversal: %d", w.Code)
		}
	}
	// private repo: strangers get 404 on every browse page
	for _, u := range []string{"/alice/proj", "/alice/proj/tree/main", "/alice/proj/blob/main/README.md", "/alice/proj/raw/main/README.md",
		"/alice/proj/commit/main", "/alice/proj/commits/main", "/alice/proj/branches", "/alice/proj/compare/main...v1"} {
		get(b, u, 404)
		get(anon, u, 404)
	}
}

func TestRenderBlobSymbols(t *testing.T) {
	out := renderBlob([]string{"func Foo() {}", "x < y"}, "Go", map[string]bool{"Foo": true})
	if !strings.Contains(string(out[0]), `data-sym="Foo"`) || !strings.Contains(string(out[1]), "&lt;") {
		t.Errorf("%q", out)
	}
	if o := renderBlob([]string{"<b>"}, "", nil); o[0] != "&lt;b&gt;" {
		t.Errorf("plain: %q", o)
	}
}
