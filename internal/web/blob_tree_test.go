package web

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitpit/internal/db"
	"gitpit/internal/repo"
)

func TestOutline(t *testing.T) {
	got := outline("a.py", []byte("X = 1\n\nclass A:\n    def f(self):\n        g()\n\ndef g():\n    pass\n"))
	var s []string
	for _, o := range got {
		s = append(s, o.Name+":"+o.Kind)
	}
	if want := "X:constant A:class f:function g:function"; strings.Join(s, " ") != want { // source order, definitions and globals (the g() call is skipped)
		t.Fatalf("outline = %v, want %s", s, want)
	}
	if got[3].Line != 7 {
		t.Fatalf("line of g = %d", got[2].Line)
	}
	if outline("notes.txt", []byte("x")) != nil {
		t.Fatal("unsupported language must yield no outline")
	}
}

func TestTreeFragment(t *testing.T) {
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
	for p, c := range map[string]string{"zdir/inner.go": "package x\n", "a.txt": "a", "z.txt": "z", "<b>&\"odd.txt": "o", "src/deep/f.go": "package f\n\nconst Version = \"1\"\n\nvar counter int\n\nfunc F() { local := 1; _ = local }\n", "src/deep/m.py": "LIMIT = 3\nname = 'x'\n\ndef f():\n    loc = 1\n"} {
		os.MkdirAll(filepath.Dir(filepath.Join(wd, p)), 0o755)
		os.WriteFile(filepath.Join(wd, p), []byte(c), 0o644)
	}
	sh(t, wd, "init", "-q", "-b", "main")
	sh(t, wd, "add", ".")
	sh(t, wd, "commit", "-qm", "one")
	sh(t, wd, "branch", "feature/x-y")
	sh(t, wd, "push", "-q", s.Repos.Dir(rp), "main", "feature/x-y")

	root := get(a, "/alice/proj/tree-fragment/main", 200)
	if !strings.HasPrefix(root, `<ul class="ft-list">`) || strings.Contains(root, "<b>&") {
		t.Fatalf("root fragment:\n%s", root)
	}
	if !strings.Contains(root, `&lt;b&gt;&amp;&#34;odd.txt`) { // odd names are escaped
		t.Fatalf("odd name not escaped:\n%s", root)
	}
	if strings.Index(root, "zdir") > strings.Index(root, "a.txt") || strings.Index(root, "src") > strings.Index(root, "a.txt") { // dirs first
		t.Fatalf("dirs must come first:\n%s", root)
	}
	if !strings.Contains(root, `data-src="/alice/proj/tree-fragment/main/zdir"`) {
		t.Fatal("dir must lazy-load from its own fragment URL")
	}
	if sub := get(a, "/alice/proj/tree-fragment/main/src/deep", 200); !strings.Contains(sub, `href="/alice/proj/blob/main/src/deep/f.go"`) {
		t.Fatalf("sub fragment:\n%s", sub)
	}
	if sub := get(a, "/alice/proj/tree-fragment/feature/x-y/zdir", 200); !strings.Contains(sub, "/blob/feature/x-y/zdir/inner.go") { // ref with a slash
		t.Fatalf("slash ref fragment:\n%s", sub)
	}
	get(a, "/alice/proj/tree-fragment/main/nope", 404)
	get(a, "/alice/proj/tree-fragment/main/a.txt", 404)                                           // a file is not a directory
	if w := a.do("GET", "/alice/proj/tree-fragment/main/src/%2e%2e/%2e%2e", nil); w.Code == 200 { // mux cleans it (redirect) or the handler 404s
		t.Fatalf("traversal served: %s", w.Body)
	}
	get(a, "/alice/proj/tree-fragment/nobranch", 404)
	// permissions: private repo hidden from strangers and anonymous visitors
	get(b, "/alice/proj/tree-fragment/main", 404)
	if w := anon.do("GET", "/alice/proj/tree-fragment/main", nil); w.Code != 404 && w.Code != 303 && w.Code != 302 {
		t.Fatalf("anonymous: %d", w.Code)
	}
	// blob page: full-width page, tree with the current file highlighted and parents expanded, outline for the file
	p := get(a, "/alice/proj/blob/main/src/deep/f.go", 200)
	for _, want := range []string{`class="blobpage`, `aria-current="page"`, `data-name="deep"`, "Symbols in this file", `data-usages="F"`} {
		if !strings.Contains(p, want) {
			t.Fatalf("blob page missing %q", want)
		}
	}
	for _, want := range []string{`data-name="Version" data-kind="constant"`, `data-name="counter" data-kind="variable"`, `data-name="F" data-kind="function"`} {
		if !strings.Contains(p, want) {
			t.Fatalf("go outline missing %q", want)
		}
	}
	if strings.Contains(p, `data-name="local"`) {
		t.Fatal("locals must not be listed")
	}
	py := get(a, "/alice/proj/blob/main/src/deep/m.py", 200)
	for _, want := range []string{`data-name="LIMIT" data-kind="constant"`, `data-name="name" data-kind="variable"`, `data-name="f" data-kind="function"`} {
		if !strings.Contains(py, want) {
			t.Fatalf("python outline missing %q", want)
		}
	}
	if strings.Contains(py, `data-name="loc"`) {
		t.Fatal("python locals must not be listed")
	}
	if strings.Count(p, "<details") < 2 || !strings.Contains(p, `<details data-src="/alice/proj/tree-fragment/main/src" open>`) {
		t.Fatalf("parents of the current file must be expanded")
	}
	get(a, "/alice/proj", 200) // normal pages keep the container
	if strings.Contains(get(a, "/alice/proj", 200), "blobpage") {
		t.Fatal("only blob pages are full width")
	}
}
