package web

import (
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"gitpit/internal/db"
)

func TestIssuesUI(t *testing.T) {
	pool := db.TestPool(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir(), SSHHost: "git.test", SSHPort: "2222"})
	addUser(t, pool, "alice", "user")
	addUser(t, pool, "bob", "user")
	h := s.Handler()
	a, b, anon := newClient(t, h), newClient(t, h), newClient(t, h)
	a.login("alice", "password123")
	b.login("bob", "password123")
	a.post("/new", url.Values{"name": {"pub"}, "visibility": {"public"}})
	a.post("/new", url.Values{"name": {"priv"}, "visibility": {"private"}})

	code := func(c *client, method, path string, form url.Values, want int) string {
		t.Helper()
		var w *httptest.ResponseRecorder
		if method == "POST" {
			w = c.post(path, form)
		} else {
			w = c.do(method, path, form)
		}
		if w.Code != want {
			t.Fatalf("%s %s: %d want %d\n%s", method, path, w.Code, want, w.Body)
		}
		return w.Body.String()
	}
	// private: invisible to outsiders and anonymous, for every issue route
	code(anon, "GET", "/alice/priv/issues", nil, 404)
	code(b, "GET", "/alice/priv/issues", nil, 404)
	code(b, "GET", "/alice/priv/labels", nil, 404)
	code(b, "POST", "/alice/priv/issues", url.Values{"title": {"x"}}, 404)
	code(anon, "GET", "/alice/pub/issues/new", nil, 404) // anonymous read is off, so the repo itself is hidden

	// CSRF: a session POST without the token is refused and creates nothing
	if w := b.do("POST", "/alice/pub/issues", url.Values{"title": {"no token"}}); w.Code != 403 {
		t.Fatalf("csrf: %d", w.Code)
	}
	if p := code(b, "GET", "/alice/pub/issues", nil, 200); strings.Contains(p, "no token") || !strings.Contains(p, "0 Open") {
		t.Fatal("issue created without csrf")
	}

	// create with hostile content: stored raw, escaped / sanitized on output
	code(b, "GET", "/alice/pub/issues/new", nil, 200)
	code(b, "POST", "/alice/pub/issues", url.Values{"title": {""}}, 422)
	w := b.post("/alice/pub/issues", url.Values{"title": {`<script>alert(1)</script> t`}, "body": {"**bold** <img src=x onerror=alert(2)> [l](javascript:alert(3)) see #1"}})
	if w.Code != 303 || w.Header().Get("Location") != "/alice/pub/issues/1" {
		t.Fatalf("create: %d %s", w.Code, w.Header().Get("Location"))
	}
	p := code(b, "GET", "/alice/pub/issues/1", nil, 200)
	for _, bad := range []string{"<script>alert", "<img", `href="javascript`} {
		if strings.Contains(p, bad) {
			t.Fatalf("unsanitized %q:\n%s", bad, p)
		}
	}
	if !strings.Contains(p, "<strong>bold</strong>") || !strings.Contains(p, `href="/alice/pub/issues/1"`) || !strings.Contains(p, "&lt;script&gt;") {
		t.Fatalf("render:\n%s", p)
	}
	code(anon, "GET", "/alice/pub/issues/1", nil, 404)

	// comments (XSS too), edit/delete rules
	code(b, "POST", "/alice/pub/issues/1/comments", url.Values{"body": {"hi <script>x</script>*em*"}}, 303)
	code(b, "POST", "/alice/pub/issues/1/comments", url.Values{"body": {" "}}, 422)
	p = code(a, "GET", "/alice/pub/issues/1", nil, 200)
	if strings.Contains(p, "<script>x") || !strings.Contains(p, "<em>em</em>") || !strings.Contains(p, "1 comments") {
		t.Fatalf("comment:\n%s", p)
	}
	cid := regexp.MustCompile(`id="c(\d+)"`).FindStringSubmatch(p)[1]
	// carol-like outsider can't exist here; bob (author) edits, alice (admin) deletes
	code(b, "POST", "/alice/pub/issues/1/comments/"+cid, url.Values{"body": {"edited"}}, 303)
	code(a, "POST", "/alice/pub/issues/1/comments/"+cid+"/delete", nil, 303)
	if p := code(a, "GET", "/alice/pub/issues/1", nil, 200); !strings.Contains(p, "0 comments") {
		t.Fatal("comment not deleted")
	}

	// close/reopen: author (bob) and owner may; counts tabs follow
	code(b, "POST", "/alice/pub/issues/1/state", url.Values{"state": {"closed"}}, 303)
	if p := code(b, "GET", "/alice/pub/issues", nil, 200); !strings.Contains(p, "0 Open") || !strings.Contains(p, "1 Closed") {
		t.Fatalf("tabs:\n%s", p)
	}
	if p := code(b, "GET", "/alice/pub/issues?state=closed&q=alert", nil, 200); !strings.Contains(p, "&lt;script&gt;") {
		t.Fatal("closed search")
	}
	code(a, "POST", "/alice/pub/issues/1/state", url.Values{"state": {"open"}}, 303)

	// labels + assignee need write: bob (reader) 403, alice ok
	code(b, "POST", "/alice/pub/labels", url.Values{"name": {"bug"}, "color": {"#ff0000"}}, 403)
	code(b, "POST", "/alice/pub/issues/1/assignee", url.Values{"assignee": {"1"}}, 403)
	code(a, "POST", "/alice/pub/labels", url.Values{"name": {"<b>bug"}, "color": {"#ff0000"}}, 303)
	code(a, "POST", "/alice/pub/labels", url.Values{"name": {"x"}, "color": {"url(x)"}}, 422)
	lp := code(b, "GET", "/alice/pub/labels", nil, 200)
	if strings.Contains(lp, "<b>bug") || !strings.Contains(lp, "&lt;b&gt;bug") {
		t.Fatalf("label escape:\n%s", lp)
	}
	lid := regexp.MustCompile(`/labels/(\d+)"`).FindStringSubmatch(code(a, "GET", "/alice/pub/labels", nil, 200))[1]
	code(a, "POST", "/alice/pub/issues/1/labels", url.Values{"label": {lid}}, 303)
	code(a, "POST", "/alice/pub/issues/1/assignee", url.Values{"assignee": {"1"}}, 303)
	if p := code(b, "GET", "/alice/pub/issues", nil, 200); !strings.Contains(p, "Assigned to alice") || !strings.Contains(p, "&lt;b&gt;bug") {
		t.Fatalf("list:\n%s", p)
	}

	// issues disabled -> 404 on every route; archived -> read-only
	code(a, "POST", "/alice/pub/settings/archive", nil, 200)
	code(b, "POST", "/alice/pub/issues", url.Values{"title": {"x"}}, 403)
	code(b, "GET", "/alice/pub/issues/1", nil, 200)
	code(a, "POST", "/alice/pub/settings/archive", nil, 200)
	code(a, "POST", "/alice/pub/settings", url.Values{"visibility": {"public"}, "default_branch": {"main"}, "merge_strategy": {"merge"}}, 200) // issues box unchecked
	for _, path := range []string{"/issues", "/issues/1", "/issues/new", "/labels"} {
		code(b, "GET", "/alice/pub"+path, nil, 404)
	}
	code(b, "POST", "/alice/pub/issues", url.Values{"title": {"x"}}, 404)
}
