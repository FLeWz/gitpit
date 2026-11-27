package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"gitpit/internal/auth"
	"gitpit/internal/config"
	"gitpit/internal/db"
	"gitpit/internal/user"
)

func TestHealthz(t *testing.T) {
	pool := db.TestPool(t)
	h := NewServer(pool, Options{BaseURL: "http://x"}).Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != 200 || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("up: code=%d", rec.Code)
	}
	pool.Close()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != 503 {
		t.Fatalf("down: code=%d", rec.Code)
	}
}

// client is a tiny cookie-keeping browser against the handler.
type client struct {
	t      *testing.T
	h      http.Handler
	cookie *http.Cookie
	ip     string
}

func newClient(t *testing.T, h http.Handler) *client { return &client{t: t, h: h, ip: "10.0.0.1:1234"} }

func (c *client) do(method, path string, form url.Values) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	r := httptest.NewRequest(method, path, body)
	r.RemoteAddr = c.ip
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if c.cookie != nil {
		r.AddCookie(c.cookie)
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	for _, ck := range w.Result().Cookies() {
		if ck.Name == auth.CookieName {
			if ck.MaxAge < 0 {
				c.cookie = nil
			} else {
				c.cookie = ck
			}
		}
	}
	return w
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func (c *client) csrf() string {
	m := csrfRe.FindStringSubmatch(c.do("GET", "/settings/password", nil).Body.String())
	if m == nil {
		c.t.Fatal("no csrf field in page")
	}
	return m[1]
}

// post sends a form with the session's CSRF token attached.
func (c *client) post(path string, form url.Values) *httptest.ResponseRecorder {
	if form == nil {
		form = url.Values{}
	}
	form.Set("csrf", c.csrf())
	return c.do("POST", path, form)
}

func (c *client) login(login, pw string) *httptest.ResponseRecorder {
	return c.do("POST", "/login", url.Values{"login": {login}, "password": {pw}})
}

func addUser(t *testing.T, pool *pgxpool.Pool, name, role string) *user.User {
	t.Helper()
	hash, _ := auth.HashPassword("password123")
	u, err := user.Create(context.Background(), pool, name, name+"@x.org", role, hash)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func setup(t *testing.T, base string) (*Server, *pgxpool.Pool) {
	pool := db.TestPool(t)
	return NewServer(pool, Options{BaseURL: base}), pool
}

func TestLoginSessionCSRF(t *testing.T) {
	s, pool := setup(t, "https://git.example.com")
	addUser(t, pool, "alice", "admin")
	c := newClient(t, s.Handler())

	if w := c.login("alice", "wrong"); w.Code != 401 || c.cookie != nil {
		t.Fatalf("bad password: code=%d", w.Code)
	}
	if w := c.do("GET", "/settings/password", nil); w.Code != 303 {
		t.Fatalf("anonymous settings: code=%d", w.Code)
	}
	// login by email works too
	if w := c.login("ALICE@x.org", "password123"); w.Code != 303 || c.cookie == nil {
		t.Fatalf("login: code=%d", w.Code)
	}
	ck := c.cookie
	if !ck.HttpOnly || !ck.Secure || ck.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie flags: %+v", ck)
	}
	if w := c.do("GET", "/settings/password", nil); w.Code != 200 {
		t.Fatalf("settings: code=%d", w.Code)
	}
	// CSRF: missing / wrong rejected, field and header accepted.
	if w := c.do("POST", "/settings/tokens", url.Values{"name": {"x"}, "scope": {"ci"}}); w.Code != 403 {
		t.Fatalf("no csrf: code=%d", w.Code)
	}
	if w := c.do("POST", "/settings/tokens", url.Values{"csrf": {"bogus"}, "name": {"x"}}); w.Code != 403 {
		t.Fatalf("bad csrf: code=%d", w.Code)
	}
	tok := c.csrf()
	r := httptest.NewRequest("POST", "/settings/tokens", strings.NewReader("name=h&scope=ci"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("X-CSRF-Token", tok)
	r.AddCookie(ck)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "gpt_") {
		t.Fatalf("header csrf: code=%d", w.Code)
	}
	// logout revokes the session server-side.
	if w := c.post("/logout", nil); w.Code != 303 {
		t.Fatalf("logout: code=%d", w.Code)
	}
	old := newClient(t, s.Handler())
	old.cookie = ck
	if w := old.do("GET", "/settings/password", nil); w.Code != 303 {
		t.Fatalf("revoked session still valid: code=%d", w.Code)
	}
	// http base URL => no Secure flag
	s2, _ := setup(t, "http://localhost:3000")
	addUser(t, s2.Pool, "bob", "user")
	c2 := newClient(t, s2.Handler())
	c2.login("bob", "password123")
	if c2.cookie == nil || c2.cookie.Secure {
		t.Fatalf("http cookie: %+v", c2.cookie)
	}
}

func TestDisabledUserLockedOut(t *testing.T) {
	s, pool := setup(t, "http://x")
	admin := addUser(t, pool, "alice", "admin")
	bob := addUser(t, pool, "bob", "user")
	b := newClient(t, s.Handler())
	b.login("bob", "password123")
	a := newClient(t, s.Handler())
	a.login("alice", "password123")
	if w := a.post("/admin/users/"+itoa(bob.ID)+"/disable", nil); w.Code != 200 {
		t.Fatalf("disable: %d", w.Code)
	}
	if w := b.do("GET", "/settings/password", nil); w.Code != 303 {
		t.Fatalf("disabled session still valid: %d", w.Code)
	}
	if w := newClient(t, s.Handler()).login("bob", "password123"); w.Code != 401 {
		t.Fatalf("disabled login: %d", w.Code)
	}
	// self-protection + non-admin forbidden
	if w := a.post("/admin/users/"+itoa(admin.ID)+"/delete", nil); w.Code != 403 {
		t.Fatalf("self delete: %d", w.Code)
	}
	a.post("/admin/users/"+itoa(bob.ID)+"/enable", nil)
	b.login("bob", "password123")
	if w := b.do("GET", "/admin/users", nil); w.Code != 403 {
		t.Fatalf("non-admin users page: %d", w.Code)
	}
	// reset link works once and signs sessions out
	w := a.post("/admin/users/"+itoa(bob.ID)+"/reset", nil)
	m := regexp.MustCompile(`/reset/([0-9a-f]+)`).FindStringSubmatch(w.Body.String())
	if m == nil {
		t.Fatal("no reset link")
	}
	anon := newClient(t, s.Handler())
	if w := anon.do("POST", "/reset/"+m[1], url.Values{"password": {"newpassword1"}}); w.Code != 303 {
		t.Fatalf("reset: %d", w.Code)
	}
	if w := anon.do("POST", "/reset/"+m[1], url.Values{"password": {"another-pass1"}}); w.Code != 404 {
		t.Fatalf("reset reuse: %d", w.Code)
	}
	if w := anon.login("bob", "newpassword1"); w.Code != 303 {
		t.Fatalf("login after reset: %d", w.Code)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func latestInvite(t *testing.T, pool *pgxpool.Pool) (id int64) {
	if err := pool.QueryRow(context.Background(), `SELECT max(id) FROM invites`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return
}

func TestBootstrapToken(t *testing.T) {
	pool := db.TestPool(t)
	ctx := context.Background()
	setupTok, err := auth.NewSetup(ctx, pool, "http://x")
	if err != nil || setupTok == nil {
		t.Fatalf("NewSetup: %v %v", setupTok, err)
	}
	s := NewServer(pool, Options{BaseURL: "http://x", Setup: setupTok})
	c := newClient(t, s.Handler())
	if w := c.do("GET", "/setup?token=nope", nil); w.Code != 404 {
		t.Fatalf("bad token: %d", w.Code)
	}
	tok := setupTok.Token()
	if w := c.do("GET", "/setup?token="+tok, nil); w.Code != 200 {
		t.Fatalf("good token: %d", w.Code)
	}
	w := c.do("POST", "/setup", url.Values{"token": {tok}, "username": {"root"}, "email": {"r@x.org"}, "password": {"password123"}})
	if w.Code != 303 || c.cookie == nil {
		t.Fatalf("setup post: %d %s", w.Code, w.Body.String())
	}
	if u, _ := user.ByLogin(ctx, pool, "root"); u == nil || !u.IsAdmin() {
		t.Fatal("first user is not admin")
	}
	// Token is dead once a user exists.
	if w := newClient(t, s.Handler()).do("POST", "/setup", url.Values{"token": {tok}, "username": {"evil"}, "password": {"password123"}}); w.Code != 404 {
		t.Fatalf("second setup: %d", w.Code)
	}
	if again, _ := auth.NewSetup(ctx, pool, "http://x"); again != nil {
		t.Fatal("NewSetup should be nil when users exist")
	}
}

func TestInviteFlow(t *testing.T) {
	s, pool := setup(t, "http://x")
	addUser(t, pool, "alice", "admin")
	addUser(t, pool, "bob", "user")
	a := newClient(t, s.Handler())
	a.login("alice", "password123")
	link := func(c *client) string {
		w := c.post("/admin/invites", url.Values{"email": {"new@x.org"}})
		m := regexp.MustCompile(`/invite/([0-9a-f]+)`).FindStringSubmatch(w.Body.String())
		if w.Code != 200 || m == nil {
			t.Fatalf("create invite: %d", w.Code)
		}
		return "/invite/" + m[1]
	}
	l := link(a)
	anon := newClient(t, s.Handler())
	if w := anon.do("GET", l, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "new@x.org") {
		t.Fatalf("invite form: %d", w.Code)
	}
	// taken username keeps invite usable
	if w := anon.do("POST", l, url.Values{"username": {"bob"}, "password": {"password123"}}); w.Code != 422 {
		t.Fatalf("dup username: %d", w.Code)
	}
	if w := anon.do("POST", l, url.Values{"username": {"carol"}, "email": {"new@x.org"}, "password": {"short"}}); w.Code != 422 {
		t.Fatalf("weak password: %d", w.Code)
	}
	if w := anon.do("POST", l, url.Values{"username": {"carol"}, "email": {"new@x.org"}, "password": {"password123"}}); w.Code != 303 || anon.cookie == nil {
		t.Fatalf("redeem: %d", w.Code)
	}
	// single use
	if w := newClient(t, s.Handler()).do("GET", l, nil); w.Code != 404 {
		t.Fatalf("reuse: %d", w.Code)
	}
	// revoke
	l2 := link(a)
	if w := a.post("/admin/invites/"+itoa(latestInvite(t, pool))+"/revoke", nil); w.Code != 303 {
		t.Fatalf("revoke: %d", w.Code)
	}
	if w := newClient(t, s.Handler()).do("GET", l2, nil); w.Code != 404 {
		t.Fatalf("revoked invite: %d", w.Code)
	}
	// expiry
	l3 := link(a)
	pool.Exec(context.Background(), `UPDATE invites SET expires_at=now()-interval '1 minute' WHERE id=$1`, latestInvite(t, pool))
	if w := newClient(t, s.Handler()).do("GET", l3, nil); w.Code != 404 {
		t.Fatalf("expired invite: %d", w.Code)
	}
	// allow_user_invites gate
	b := newClient(t, s.Handler())
	b.login("bob", "password123")
	if w := b.do("GET", "/admin/invites", nil); w.Code != 403 {
		t.Fatalf("user invites off: %d", w.Code)
	}
	a.post("/admin/invites/allow", url.Values{"allow": {"on"}})
	link(b)
	if w := b.post("/admin/invites/allow", url.Values{}); w.Code != 403 {
		t.Fatalf("user toggling setting: %d", w.Code)
	}
}

func TestLoginRateLimit(t *testing.T) {
	s, pool := setup(t, "http://x")
	addUser(t, pool, "alice", "admin")
	c := newClient(t, s.Handler())
	var last int
	for i := 0; i < 12; i++ {
		last = c.login("alice", "wrong").Code
	}
	if last != 429 {
		t.Fatalf("12th attempt: %d", last)
	}
	// other IPs unaffected
	o := newClient(t, s.Handler())
	o.ip = "10.9.9.9:1"
	if w := o.login("alice", "password123"); w.Code != 303 {
		t.Fatalf("other ip: %d", w.Code)
	}
}

// A leftover session cookie (valid, other user's, stale) must not 403 the pre-session POSTs.
func TestPreSessionPostsIgnoreCookie(t *testing.T) {
	s, pool := setup(t, "http://x")
	addUser(t, pool, "alice", "admin")
	addUser(t, pool, "bob", "user")
	c := newClient(t, s.Handler())
	c.login("alice", "password123")
	old := c.cookie
	// valid session, login as another user: rotates the session
	if w := c.login("bob", "password123"); w.Code != 303 || c.cookie == nil || c.cookie.Value == old.Value {
		t.Fatalf("login over session: code=%d", w.Code)
	}
	if w := newClient(t, s.Handler()); true {
		w.cookie = old
		if r := w.do("GET", "/settings/password", nil); r.Code != 303 {
			t.Fatalf("old session must be revoked, code=%d", r.Code)
		}
	}
	// stale cookie
	c.cookie = &http.Cookie{Name: auth.CookieName, Value: "stale"}
	if w := c.login("alice", "password123"); w.Code != 303 || c.cookie == nil || c.cookie.Value == "stale" {
		t.Fatalf("login with stale cookie: code=%d", w.Code)
	}
	// wrong password with a valid session: 401, not 403
	if w := c.login("bob", "nope"); w.Code != 401 {
		t.Fatalf("bad password over session: code=%d", w.Code)
	}
	// invite/setup/reset POSTs with a session reach their handlers (404 for bad token), not CSRF 403
	for _, p := range []string{"/invite/bad", "/setup", "/reset/bad"} {
		if w := c.do("POST", p, url.Values{"token": {"bad"}, "password": {"password123"}}); w.Code != 404 {
			t.Errorf("POST %s with session: code=%d", p, w.Code)
		}
	}
	// other unsafe routes still need CSRF
	if w := c.do("POST", "/logout", url.Values{}); w.Code != 403 {
		t.Fatalf("logout without csrf: code=%d", w.Code)
	}
}

// The limiter keys on the forwarded client only for trusted peers.
func TestLoginLimiterPerForwardedClient(t *testing.T) {
	pool := db.TestPool(t)
	trusted, _ := config.ParsePrefixes("10.0.0.0/8")
	s := NewServer(pool, Options{BaseURL: "http://x", TrustedProxies: trusted})
	h := s.Handler()
	post := func(peer, xff string) int {
		r := httptest.NewRequest("POST", "/login", strings.NewReader("login=a&password=b"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("X-Forwarded-For", xff)
		r.RemoteAddr = peer
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for i := 0; i < 10; i++ {
		post("10.0.0.1:1", "198.51.100.1")
	}
	if c := post("10.0.0.1:1", "198.51.100.1"); c != 429 {
		t.Fatalf("same forwarded client: %d", c)
	}
	if c := post("10.0.0.1:1", "198.51.100.2"); c != 401 {
		t.Fatalf("other forwarded client must have its own bucket: %d", c)
	}
	// untrusted peer rotating X-Forwarded-For cannot dodge its bucket
	for i := 0; i < 10; i++ {
		post("203.0.113.9:1", "1.1.1."+strconv.Itoa(i))
	}
	if c := post("203.0.113.9:1", "9.9.9.9"); c != 429 {
		t.Fatalf("untrusted spoofing: %d", c)
	}
}
