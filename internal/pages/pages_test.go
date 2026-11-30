package pages

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"gitpit/internal/db"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

func TestCleanPath(t *testing.T) {
	for _, c := range []struct {
		in, rel string
		dir, ok bool
	}{
		{"", "", false, true}, {"/", "", true, true}, {"/a/b.html", "a/b.html", false, true}, {"/x/", "x", true, true},
		{"//etc//passwd", "etc/passwd", false, true}, // empty segments collapse: still inside the folder
		{"/../x", "", false, false}, {"/a/../x", "", false, false}, {"/./x", "", false, false},
		{"/a\\b", "", false, false}, {"/a\x00b", "", false, false}, {"/a\nb", "", false, false}, {"/a\x7f", "", false, false},
		{"/.git/config", "", false, false}, {"/a/.git/config", "", false, false}, {"/.GIT/x", "", false, false},
		{"/.env", "", false, false}, {"/a/.hidden", "", false, false},
		{"/.well-known/acme/x", ".well-known/acme/x", false, true}, {"/a/.well-known/x", "", false, false},
		{"/%2e%2e/x", "%2e%2e/x", false, true}, // already decoded once by net/http: a literal name, never decoded again
	} {
		rel, dir, ok := CleanPath(c.in)
		if rel != c.rel || dir != c.dir || ok != c.ok {
			t.Errorf("CleanPath(%q) = %q,%v,%v want %q,%v,%v", c.in, rel, dir, ok, c.rel, c.dir, c.ok)
		}
	}
	if _, _, ok := CleanPath("/" + strings.Repeat("a/", 65)); ok {
		t.Error("too deep accepted")
	}
}

func TestContentType(t *testing.T) {
	for n, want := range map[string]string{"a.html": "text/html; charset=utf-8", "A.CSS": "text/css; charset=utf-8", "x.js": "text/javascript; charset=utf-8",
		"x.json": "application/json; charset=utf-8", "x.svg": "image/svg+xml", "x.png": "image/png", "x.jpg": "image/jpeg", "x.gif": "image/gif",
		"x.webp": "image/webp", "x.ico": "image/x-icon", "x.woff2": "font/woff2", "x.txt": "text/plain; charset=utf-8", "x.xml": "application/xml; charset=utf-8",
		"x.wasm": "application/wasm", "x.mp4": "video/mp4", "x.unknown": "application/octet-stream", "noext": "application/octet-stream"} {
		if got := ContentType(n); got != want {
			t.Errorf("%s: %q want %q", n, got, want)
		}
	}
}

func TestHostOwner(t *testing.T) {
	for _, c := range []struct {
		host, domain, owner string
		match               bool
	}{
		{"alice.pages.test", "pages.test", "alice", true}, {"ALICE.Pages.Test:3000", "pages.test", "alice", true},
		{"alice.pages.test.", "pages.test", "alice", true}, {"pages.test", "pages.test", "", true},
		{"a.b.pages.test", "pages.test", "", true}, {"bad!.pages.test", "pages.test", "", true},
		{"git.test", "pages.test", "", false}, {"evilpages.test", "pages.test", "", false}, {"alice.pages.test.evil.com", "pages.test", "", false},
		{"alice.pages.test", "", "", false}, {"[::1]:3000", "pages.test", "", false},
	} {
		if o, m := HostOwner(c.host, c.domain); o != c.owner || m != c.match {
			t.Errorf("HostOwner(%q,%q) = %q,%v want %q,%v", c.host, c.domain, o, m, c.owner, c.match)
		}
	}
}

func TestValidate(t *testing.T) {
	ok := Config{Branch: "gh-pages", Folder: "docs/", IndexFile: "index.html", NotFoundFile: "404.html"}
	if err := ok.Validate(); err != nil || ok.Folder != "/docs" {
		t.Fatalf("%v %q", err, ok.Folder)
	}
	for _, c := range []Config{
		{Branch: "", Folder: "/", IndexFile: "i"}, {Branch: "-x", Folder: "/", IndexFile: "i"}, {Branch: "a..b", Folder: "/", IndexFile: "i"},
		{Branch: "b", Folder: "/../x", IndexFile: "i"}, {Branch: "b", Folder: "/.git", IndexFile: "i"}, {Branch: "b", Folder: "a\\b", IndexFile: "i"},
		{Branch: "b", Folder: "/", IndexFile: ""}, {Branch: "b", Folder: "/", IndexFile: "a/b.html"}, {Branch: "b", Folder: "/", IndexFile: ".htaccess"},
		{Branch: "b", Folder: "/", IndexFile: "i", NotFoundFile: "../x"},
	} {
		if c.Validate() == nil {
			t.Errorf("accepted %+v", c)
		}
	}
	if (&Config{Branch: "b", Folder: "", IndexFile: "i"}).Validate() != nil {
		t.Error("empty folder and 404 file must be fine")
	}
}

func TestLRUBounded(t *testing.T) {
	c := newLRU(3)
	for i := 0; i < 10; i++ {
		c.put(key{1, "s", string(rune('a' + i))}, cached{ok: true})
	}
	if c.l.Len() != 3 || len(c.m) != 3 {
		t.Fatalf("len %d/%d", c.l.Len(), len(c.m))
	}
	if _, ok := c.get(key{1, "s", "a"}); ok {
		t.Error("oldest not evicted")
	}
}

// ---- handler tests against a real repo

type env struct {
	srv *Server
	h   http.Handler
	st  *repo.Store
	rp  *repo.Repo
	u   *user.User
	wd  string
	db  *pgxpool.Pool
}

func sh(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@x")
	if b, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, b)
	}
}

func put(t *testing.T, wd, name, body string) {
	t.Helper()
	p := filepath.Join(wd, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newEnv(t *testing.T, domain string) *env {
	ctx := context.Background()
	pool := db.TestPool(t)
	st := &repo.Store{DB: pool, Root: t.TempDir()}
	u, err := user.Create(ctx, pool, "alice", "a@x.org", "user", "x")
	if err != nil {
		t.Fatal(err)
	}
	rp, err := st.Create(ctx, u, "site", repo.CreateOpts{Visibility: "private", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	wd := t.TempDir()
	sh(t, wd, "init", "-q", "-b", "main")
	put(t, wd, "index.html", "<h1>home</h1>")
	put(t, wd, "about.html", "about page")
	put(t, wd, "style.css", "body{color:red}")
	put(t, wd, "404.html", "custom 404")
	put(t, wd, "blog/index.html", "blog index")
	put(t, wd, "secret.txt", "TOP SECRET")
	put(t, wd, ".well-known/x.txt", "wk")
	put(t, wd, ".hidden", "hidden")
	put(t, wd, "docs/index.html", "docs home")
	put(t, wd, "docs/a.js", "var a=1")
	put(t, wd, "docs/.env", "KEY=1")
	if err := os.Symlink("../secret.txt", filepath.Join(wd, "docs", "link")); err != nil {
		t.Fatal(err)
	}
	sh(t, wd, "add", ".")
	sh(t, wd, "commit", "-qm", "one")
	sh(t, wd, "push", "-q", st.Dir(rp), "main")
	e := &env{srv: New(st, domain, "http://git.test", nil), st: st, rp: rp, u: u, wd: wd}
	e.h = e.srv.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(418) }))
	e.db = pool
	e.set(t, true)
	e.save(t, Config{Enabled: true, Branch: "main", Folder: "/", IndexFile: "index.html", NotFoundFile: "404.html"})
	return e
}

func (e *env) set(t *testing.T, on bool) {
	v := map[bool]string{true: "true", false: "false"}[on]
	if _, err := e.db.Exec(context.Background(), `INSERT INTO settings (key,value) VALUES ('pages_enabled',$1) ON CONFLICT (key) DO UPDATE SET value=$1`, v); err != nil {
		t.Fatal(err)
	}
}

func (e *env) save(t *testing.T, c Config) {
	if err := Save(context.Background(), e.db, e.rp.ID, e.u.ID, true, c, true); err != nil {
		t.Fatal(err)
	}
}

func (e *env) get(method, host, path string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://"+host+path, nil)
	r.RemoteAddr = "10.1.1.1:1"
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

const sandbox = "sandbox allow-scripts allow-forms allow-popups allow-modals allow-downloads"

func TestServePathMode(t *testing.T) {
	e := newEnv(t, "")
	for _, c := range []struct {
		path     string
		code     int
		body, at string // body substring, Location
	}{
		{"/pages/alice/site/", 200, "<h1>home</h1>", ""},
		{"/pages/ALICE/Site/", 200, "<h1>home</h1>", ""},
		{"/pages/alice/site", 301, "", "/pages/alice/site/"},
		{"/pages/alice/site/about", 200, "about page", ""},
		{"/pages/alice/site/about.html", 200, "about page", ""},
		{"/pages/alice/site/blog", 301, "", "/pages/alice/site/blog/"},
		{"/pages/alice/site/blog/", 200, "blog index", ""},
		{"/pages/alice/site/style.css", 200, "color:red", ""},
		{"/pages/alice/site/nope", 404, "custom 404", ""},
		{"/pages/alice/site/about/", 404, "custom 404", ""},
		{"/pages/alice/site/style.css/", 404, "custom 404", ""},
		{"/pages/alice/site/.well-known/x.txt", 200, "wk", ""},
		{"/pages/alice/site/.hidden", 404, "404 not found", ""},
		{"/pages/alice/site/.git/config", 404, "404 not found", ""},
		{"/pages/alice/site/../secret", 404, "404 not found", ""},
		{"/pages/alice/site/a/../../secret.txt", 404, "404 not found", ""},
		{"/pages/alice/site/%2e%2e/secret.txt", 404, "404 not found", ""},
		{"/pages/alice/site/%252e%252e/secret.txt", 404, "custom 404", ""}, // double-encoded: literal name, nothing there
		{"/pages/alice/site/..%5csecret.txt", 404, "404 not found", ""},
		{"/pages/alice/site/%00", 404, "404 not found", ""},
		{"/pages/alice/site//etc/passwd", 404, "custom 404", ""},
		{"/pages/alice/site/docs/link", 404, "custom 404", ""}, // symlink: never followed
		{"/pages/bob/site/", 404, "404 not found", ""},
		{"/pages/alice/nosuch/", 404, "404 not found", ""},
		{"/pages/alice", 404, "404 not found", ""},
		{"/pages/alice/", 404, "404 not found", ""},
	} {
		w := e.get("GET", "git.test", c.path)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.body) || w.Header().Get("Location") != c.at {
			t.Errorf("%s: %d %q loc=%q; want %d %q %q", c.path, w.Code, w.Body.String(), w.Header().Get("Location"), c.code, c.body, c.at)
		}
		if w.Code != 301 {
			h := w.Header()
			if h.Get("Content-Security-Policy") != sandbox || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" ||
				h.Get("Cross-Origin-Resource-Policy") != "cross-origin" || len(h.Values("Set-Cookie")) != 0 {
				t.Errorf("%s: bad headers %v", c.path, h)
			}
		}
	}
	w := e.get("GET", "git.test", "/pages/alice/site/style.css", "Cookie", "gitpit_session=abc")
	if w.Header().Get("Content-Type") != "text/css; charset=utf-8" || w.Header().Get("Cache-Control") != "public, max-age=60" ||
		w.Header().Get("Last-Modified") == "" || w.Header().Get("Set-Cookie") != "" {
		t.Errorf("css headers: %v", w.Header())
	}
}

func TestETagHeadMethods(t *testing.T) {
	e := newEnv(t, "")
	w := e.get("GET", "git.test", "/pages/alice/site/about")
	et := w.Header().Get("ETag")
	if len(et) < 10 || w.Code != 200 {
		t.Fatalf("etag %q code %d", et, w.Code)
	}
	if w2 := e.get("GET", "git.test", "/pages/alice/site/about", "If-None-Match", `W/"x", `+et); w2.Code != 304 || w2.Body.Len() != 0 {
		t.Errorf("304: %d %q", w2.Code, w2.Body.String())
	}
	if w2 := e.get("GET", "git.test", "/pages/alice/site/about", "If-None-Match", `"other"`); w2.Code != 200 {
		t.Errorf("mismatch: %d", w2.Code)
	}
	h := e.get("HEAD", "git.test", "/pages/alice/site/about")
	if h.Code != 200 || h.Body.Len() != 0 || h.Header().Get("Content-Length") != "10" || h.Header().Get("ETag") != et {
		t.Errorf("HEAD: %d %v", h.Code, h.Header())
	}
	if p := e.get("POST", "git.test", "/pages/alice/site/"); p.Code != 405 {
		t.Errorf("POST: %d", p.Code)
	}
}

func TestFolderConfinementAndSwitches(t *testing.T) {
	e := newEnv(t, "")
	e.save(t, Config{Enabled: true, Branch: "main", Folder: "/docs", IndexFile: "index.html"})
	for path, want := range map[string]int{"/": 200, "/a.js": 200, "/secret.txt": 404, "/blog/": 404, "/../secret.txt": 404, "/.env": 404, "/link": 404, "/about": 404, "/index.html": 200} {
		if w := e.get("GET", "git.test", "/pages/alice/site"+path); w.Code != want || strings.Contains(w.Body.String(), "TOP SECRET") {
			t.Errorf("%s: %d %q want %d", path, w.Code, w.Body.String(), want)
		}
	}
	if w := e.get("GET", "git.test", "/pages/alice/site/"); !strings.Contains(w.Body.String(), "docs home") {
		t.Error("folder index not served")
	}
	if w := e.get("GET", "git.test", "/pages/alice/site/nope"); w.Body.String() != "404 not found\n" { // no docs/404.html: plain 404
		t.Errorf("plain 404: %q", w.Body.String())
	}
	// a missing folder is a 404, not a fallback to the repo root
	e.save(t, Config{Enabled: true, Branch: "main", Folder: "/nodir", IndexFile: "index.html"})
	if w := e.get("GET", "git.test", "/pages/alice/site/"); w.Code != 404 {
		t.Errorf("missing folder: %d", w.Code)
	}
	e.save(t, Config{Enabled: false, Branch: "main", Folder: "/", IndexFile: "index.html"})
	if w := e.get("GET", "git.test", "/pages/alice/site/"); w.Code != 404 {
		t.Errorf("disabled repo: %d", w.Code)
	}
	e.save(t, Config{Enabled: true, Branch: "main", Folder: "/", IndexFile: "index.html"})
	if w := e.get("GET", "git.test", "/pages/alice/site/"); w.Code != 200 {
		t.Fatalf("re-enabled: %d", w.Code)
	}
	e.set(t, false)
	if w := e.get("GET", "git.test", "/pages/alice/site/"); w.Code != 404 {
		t.Errorf("instance switch off: %d", w.Code)
	}
}

func TestBranchMoveIsImmediate(t *testing.T) {
	e := newEnv(t, "")
	if w := e.get("GET", "git.test", "/pages/alice/site/"); !strings.Contains(w.Body.String(), "home") {
		t.Fatal("setup")
	}
	put(t, e.wd, "index.html", "<h1>second</h1>")
	sh(t, e.wd, "commit", "-qam", "two")
	sh(t, e.wd, "push", "-q", e.st.Dir(e.rp), "main")
	if w := e.get("GET", "git.test", "/pages/alice/site/"); !strings.Contains(w.Body.String(), "second") {
		t.Errorf("stale after push: %q", w.Body.String())
	}
	e.save(t, Config{Enabled: true, Branch: "gh-pages", Folder: "/", IndexFile: "index.html"})
	if w := e.get("GET", "git.test", "/pages/alice/site/"); w.Code != 404 {
		t.Errorf("missing branch: %d", w.Code)
	}
}

func TestHostMode(t *testing.T) {
	e := newEnv(t, "pages.test")
	w := e.get("GET", "alice.pages.test:3000", "/site/")
	h := w.Header()
	if w.Code != 200 || !strings.Contains(w.Body.String(), "home") || h.Get("Content-Security-Policy") != "" ||
		h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" || len(h.Values("Set-Cookie")) != 0 {
		t.Errorf("host mode: %d %v", w.Code, h)
	}
	if w := e.get("GET", "ALICE.pages.test", "/site"); w.Code != 301 || w.Header().Get("Location") != "/site/" {
		t.Errorf("redirect: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := e.get("GET", "alice.pages.test", "/site/about"); w.Code != 200 {
		t.Errorf("about: %d", w.Code)
	}
	// pages hosts never reach the app: everything that is not a published file is a pages 404, never next (418)
	for _, c := range [][2]string{{"alice.pages.test", "/login"}, {"alice.pages.test", "/"}, {"alice.pages.test", "/admin/settings"}, {"alice.pages.test", "/alice/site"},
		{"alice.pages.test", "/pages/alice/site/"}, {"bob.pages.test", "/site/"}, {"alice.pages.test", "/nosuch/"}, {"pages.test", "/site/"},
		{"x.alice.pages.test", "/site/"}, {"bad!.pages.test", "/site/"}} {
		if w := e.get("GET", c[0], c[1]); w.Code == 418 || (w.Code == 200 && c[1] != "/site/") || (c[0] != "alice.pages.test" && w.Code != 404) {
			t.Errorf("%s%s: %d", c[0], c[1], w.Code)
		}
	}
	if w := e.get("GET", "git.test", "/login"); w.Code != 418 {
		t.Errorf("app host must reach the app: %d", w.Code)
	}
	if w := e.get("GET", "git.test", "/pages/alice/site/"); w.Code != 200 || w.Header().Get("Content-Security-Policy") != sandbox {
		t.Errorf("path mode must stay available: %d", w.Code)
	}
	if u := e.srv.URL("Alice", "site"); u != "http://alice.pages.test/site/" {
		t.Errorf("url %q", u)
	}
	if u := New(e.st, "", "http://git.test:3000", nil).URL("Alice", "site"); u != "http://git.test:3000/pages/alice/site/" {
		t.Errorf("url %q", u)
	}
}

func TestRateLimit(t *testing.T) {
	e := newEnv(t, "")
	n429 := 0
	for i := 0; i < 400; i++ {
		if e.get("GET", "git.test", "/pages/alice/site/nope").Code == 429 {
			n429++
		}
	}
	if n429 == 0 {
		t.Error("never limited")
	}
}
