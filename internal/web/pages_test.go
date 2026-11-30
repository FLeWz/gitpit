package web

import (
	"context"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitpit/internal/auth"
	"gitpit/internal/repo"
)

// pagesEnv: relSetup + instance switch on + a published branch with files pushed to alice/priv.
func pagesEnv(t *testing.T, domain string) *relEnv {
	e := relSetup(t)
	e.s.Opts.PagesDomain = domain
	e.s.Pages.Domain = domain
	e.s.Pool.Exec(context.Background(), `INSERT INTO settings (key,value) VALUES ('pages_enabled','true') ON CONFLICT (key) DO UPDATE SET value='true'`)
	wd := t.TempDir()
	sh(t, wd, "init", "-q", "-b", "gh-pages")
	os.WriteFile(filepath.Join(wd, "index.html"), []byte("<h1>published</h1>"), 0o644)
	os.WriteFile(filepath.Join(wd, "404.html"), []byte("gone"), 0o644)
	sh(t, wd, "add", ".")
	sh(t, wd, "commit", "-qm", "site")
	sh(t, wd, "push", "-q", e.s.Repos.Dir(e.privRepo(t)), "gh-pages")
	return e
}

func (e *relEnv) privRepo(t *testing.T) *repo.Repo {
	rp, err := e.s.Repos.Get(context.Background(), nil, "alice", "priv")
	if err != nil {
		t.Fatal(err)
	}
	return rp
}

func TestPagesPublishPrivateRepo(t *testing.T) {
	e := pagesEnv(t, "")
	form := func(extra url.Values) url.Values {
		v := url.Values{"enabled": {"on"}, "branch": {"gh-pages"}, "folder": {"/"}, "index_file": {"index.html"}, "not_found_file": {"404.html"}}
		for k, x := range extra {
			v[k] = x
		}
		return v
	}
	// the settings page: defaults to gh-pages (it exists), warning present, ack checkbox shown
	w := e.alice.do("GET", "/alice/priv/settings/pages", nil)
	b := w.Body.String()
	if w.Code != 200 || !strings.Contains(b, "Published files are PUBLIC to everyone on the internet even though this repository is private. Do not publish secrets.") ||
		!strings.Contains(b, `name="ack"`) || !strings.Contains(b, `value="gh-pages"`) || !strings.Contains(b, "Pages") {
		t.Fatalf("settings page: %d", w.Code)
	}
	// nothing published yet; anonymous sees 404 from pages
	if c := e.code(e.an, "GET", "/pages/alice/priv/"); c != 404 {
		t.Fatalf("before enabling: %d", c)
	}
	// private repo: ack required the first time
	if w := e.alice.post("/alice/priv/settings/pages", form(nil)); w.Code != 422 || !strings.Contains(w.Body.String(), "confirm that the published files will be public") {
		t.Fatalf("no ack: %d", w.Code)
	}
	if c := e.code(e.an, "GET", "/pages/alice/priv/"); c != 404 {
		t.Fatalf("enabled without ack: %d", c)
	}
	w = e.alice.post("/alice/priv/settings/pages", form(url.Values{"ack": {"on"}}))
	b = w.Body.String()
	if w.Code != 200 || !strings.Contains(b, "Your site is live") || !strings.Contains(b, "http://git.test/pages/alice/priv/") || !strings.Contains(b, "data-copy-val") ||
		strings.Contains(b, `name="ack"`) || !strings.Contains(b, "Last deployed commit") {
		t.Fatalf("enable: %d\n%s", w.Code, b)
	}
	// anonymous: the page is public, the repo itself and /raw are not
	p := e.an.do("GET", "/pages/alice/priv/", nil)
	h := p.Header()
	if p.Code != 200 || !strings.Contains(p.Body.String(), "<h1>published</h1>") || h.Get("Content-Security-Policy") != "sandbox allow-scripts allow-forms allow-popups allow-modals allow-downloads" ||
		h.Get("X-Content-Type-Options") != "nosniff" || len(h.Values("Set-Cookie")) != 0 {
		t.Fatalf("anonymous page: %d %v", p.Code, h)
	}
	if c := e.code(e.an, "GET", "/pages/alice/priv/missing"); c != 404 {
		t.Errorf("custom 404: %d", c)
	}
	for _, path := range []string{"/alice/priv", "/alice/priv/raw/gh-pages/index.html", "/alice/priv/blob/gh-pages/index.html"} {
		if c := e.code(e.an, "GET", path); c != 404 {
			t.Errorf("anonymous %s: %d want 404", path, c)
		}
	}
	// a logged-in viewer's cookie is ignored and never answered with Set-Cookie
	if w := e.alice.do("GET", "/pages/alice/priv/", nil); w.Code != 200 || len(w.Header().Values("Set-Cookie")) != 0 {
		t.Errorf("with session: %d %v", w.Code, w.Header())
	}
	// the About sidebar shows the URL
	if b := e.alice.do("GET", "/alice/priv", nil).Body.String(); !strings.Contains(b, "http://git.test/pages/alice/priv/") {
		t.Error("About sidebar lacks the Pages URL")
	}
	// the app's own CSP is unchanged
	if csp := e.alice.do("GET", "/alice/priv", nil).Header().Get("Content-Security-Policy"); csp != "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'" {
		t.Errorf("app CSP: %q", csp)
	}
	// disabling is immediate; so is the instance switch
	e.alice.post("/alice/priv/settings/pages", url.Values{"branch": {"gh-pages"}, "folder": {"/"}, "index_file": {"index.html"}})
	if c := e.code(e.an, "GET", "/pages/alice/priv/"); c != 404 {
		t.Errorf("disabled: %d", c)
	}
	e.alice.post("/alice/priv/settings/pages", form(nil)) // the stored ack counts: no checkbox needed again
	if c := e.code(e.an, "GET", "/pages/alice/priv/"); c != 200 {
		t.Fatalf("re-enabled: %d", c)
	}
	e.s.Pool.Exec(context.Background(), `UPDATE settings SET value='false' WHERE key='pages_enabled'`)
	if c := e.code(e.an, "GET", "/pages/alice/priv/"); c != 404 {
		t.Errorf("instance off: %d", c)
	}
	if b := e.alice.do("GET", "/alice/priv/settings/pages", nil).Body.String(); !strings.Contains(b, "Pages is turned off for this instance") || !strings.Contains(b, "<fieldset") {
		t.Error("off-state explanation missing")
	}
	if w := e.alice.post("/alice/priv/settings/pages", form(nil)); w.Code != 422 {
		t.Errorf("save while instance off: %d", w.Code)
	}
	if b := e.alice.do("GET", "/alice/priv", nil).Body.String(); strings.Contains(b, "/pages/alice/priv/") {
		t.Error("sidebar shows Pages while off")
	}
}

func TestPagesSettingsPermissions(t *testing.T) {
	e := pagesEnv(t, "")
	form := url.Values{"enabled": {"on"}, "branch": {"gh-pages"}, "folder": {"/"}, "index_file": {"index.html"}, "ack": {"on"}}
	for _, c := range []struct {
		who      *client
		get, set int
	}{{e.alice, 200, 200}, {e.bob, 403, 403}, {e.carol, 403, 403}, {e.dave, 404, 404}, {e.an, 404, 404}} {
		if g := e.code(c.who, "GET", "/alice/priv/settings/pages"); g != c.get {
			t.Errorf("GET %d want %d", g, c.get)
		}
		if p := c.who.do("POST", "/alice/priv/settings/pages", form); p.Code == 200 && c.who != e.alice {
			t.Errorf("POST by non-admin: %d", p.Code)
		}
	}
	// repo admin collaborator is allowed; a public repo's stranger/anonymous are denied (403 / 404)
	e.s.Repos.SetCollaborator(context.Background(), e.privRepo(t), "bob", "admin")
	if g := e.code(e.bob, "GET", "/alice/priv/settings/pages"); g != 200 {
		t.Errorf("admin collaborator: %d", g)
	}
	if g := e.code(e.dave, "GET", "/alice/pub/settings/pages"); g != 403 {
		t.Errorf("stranger on public: %d", g)
	}
	if g := e.code(e.an, "GET", "/alice/pub/settings/pages"); g != 404 { // anonymous read is off on this instance
		t.Errorf("anonymous on public: %d", g)
	}
	// CSRF is enforced; nothing was stored by the CSRF-less POST
	r := httptest.NewRequest("POST", "/alice/priv/settings/pages", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if w := e.alice.send(r, nil); w.Code != 403 {
		t.Errorf("no csrf: %d", w.Code)
	}
	if c := e.code(e.an, "GET", "/pages/alice/priv/"); c != 404 {
		t.Errorf("published without csrf: %d", c)
	}
	// archived repos can keep serving and stay configurable
	e.alice.post("/alice/priv/settings/pages", form)
	e.alice.post("/alice/priv/settings/archive", url.Values{"archived": {"on"}})
	if c := e.code(e.an, "GET", "/pages/alice/priv/"); c != 200 {
		t.Errorf("archived: %d", c)
	}
}

func TestPagesSettingsEscapingAndValidation(t *testing.T) {
	e := pagesEnv(t, "")
	evil := `x"><script>alert(1)</script>`
	w := e.alice.post("/alice/pub/settings/pages", url.Values{"enabled": {"on"}, "branch": {evil}, "folder": {"/"}, "index_file": {"index.html"}})
	b := w.Body.String()
	if strings.Contains(b, "<script>alert(1)") || strings.Contains(e.alice.do("GET", "/alice/pub/settings/pages", nil).Body.String(), "<script>alert(1)") {
		t.Error("branch not escaped")
	}
	for _, folder := range []string{"/../x", "/a/../../b", `/<img src=x onerror=alert(1)>/..`, "/.git"} {
		w := e.alice.post("/alice/pub/settings/pages", url.Values{"enabled": {"on"}, "branch": {"main"}, "folder": {folder}, "index_file": {"index.html"}})
		if w.Code != 422 || strings.Contains(w.Body.String(), "<img src=x") {
			t.Errorf("folder %q: %d", folder, w.Code)
		}
	}
	// public repo: no ack needed
	if w := e.alice.post("/alice/pub/settings/pages", url.Values{"enabled": {"on"}, "branch": {"main"}, "folder": {"/"}, "index_file": {"index.html"}}); w.Code != 200 {
		t.Errorf("public enable: %d", w.Code)
	}
}

// Host mode shares the listener: pages hosts never reach app routes and the app refuses them.
func TestPagesHostModeRouting(t *testing.T) {
	e := pagesEnv(t, "pages.git.test")
	e.alice.post("/alice/priv/settings/pages", url.Values{"enabled": {"on"}, "branch": {"gh-pages"}, "folder": {"/"}, "index_file": {"index.html"}, "ack": {"on"}})
	get := func(host, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Host, r.RemoteAddr = host, "10.2.2.2:1"
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		return w
	}
	w := get("alice.pages.git.test:3000", "/priv/")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "published") || w.Header().Get("Content-Security-Policy") != "" || len(w.Header().Values("Set-Cookie")) != 0 {
		t.Fatalf("host mode: %d %v", w.Code, w.Header())
	}
	for _, c := range [][2]string{{"alice.pages.git.test", "/login"}, {"alice.pages.git.test", "/"}, {"alice.pages.git.test", "/alice/priv"}, {"alice.pages.git.test", "/admin/settings"},
		{"alice.pages.git.test", "/healthz"}, {"alice.pages.git.test", "/static/app.css"}, {"alice.pages.git.test", "/v2/"}, {"pages.git.test", "/login"}, {"bob.pages.git.test", "/priv/"},
		{"alice.pages.git.test", "/nosuch/"}} {
		if w := get(c[0], c[1]); w.Code != 404 || strings.Contains(w.Body.String(), "Gitpit") {
			t.Errorf("%s%s reached the app or leaked: %d", c[0], c[1], w.Code)
		}
	}
	if w := get("git.test", "/login"); w.Code != 200 {
		t.Errorf("app host: %d", w.Code)
	}
	if b := e.alice.do("GET", "/alice/priv/settings/pages", nil).Body.String(); !strings.Contains(b, "http://alice.pages.git.test/priv/") {
		t.Error("settings page should show the host-mode URL")
	}
}

// Session cookies must be host-only: a Domain attribute would hand the session to every pages subdomain.
func TestSessionCookieHostOnly(t *testing.T) {
	e := pagesEnv(t, "pages.git.test")
	w := newClient(t, e.h).login("alice", "password123")
	found := false
	for _, ck := range w.Result().Cookies() {
		if ck.Name == auth.CookieName {
			found = true
			if ck.Domain != "" || !ck.HttpOnly {
				t.Errorf("cookie %+v", ck)
			}
		}
	}
	if !found || strings.Contains(strings.ToLower(strings.Join(w.Header().Values("Set-Cookie"), ";")), "domain=") {
		t.Errorf("Set-Cookie: %v", w.Header().Values("Set-Cookie"))
	}
}
