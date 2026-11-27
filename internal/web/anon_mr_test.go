package web

import (
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gitpit/internal/auth"
	"gitpit/internal/ci"
	"gitpit/internal/db"
	"gitpit/internal/settings"
)

func TestAnonymousMergeRequestsWeb(t *testing.T) {
	pool := db.TestPool(t)
	bin := filepath.Join(t.TempDir(), "gitpit")
	if out, err := exec.Command("go", "build", "-o", bin, "gitpit/cmd/gitpit").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	dsn, _ := url.Parse(os.Getenv("GITPIT_TEST_DATABASE_URL"))
	q := dsn.Query()
	q.Set("search_path", pool.Config().ConnConfig.RuntimeParams["search_path"])
	dsn.RawQuery = q.Encode()
	t.Setenv("GITPIT_DATABASE_URL", dsn.String())
	t.Setenv("GITPIT_BIN", bin)
	t.Setenv("GITPIT_BASE_URL", "http://git.test")

	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir(), SSHHost: "git.test", SSHPort: "2222"})
	s.CI = ci.NewStore(pool, s.Repos, "test-secret", "http://git.test")
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	for _, n := range []string{"alice", "bob", "carol"} {
		addUser(t, pool, n, "user")
	}
	h := s.Handler()
	a, b, c, anon := newClient(t, h), newClient(t, h), newClient(t, h), newClient(t, h)
	a.login("alice", "password123")
	b.login("bob", "password123")
	c.login("carol", "password123")
	a.post("/new", url.Values{"name": {"pub"}, "visibility": {"public"}})
	rp, err := s.Repos.Get(t.Context(), nil, "alice", "pub")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Repos.SetCollaborator(t.Context(), rp, "carol", "write"); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	pushBranch(t, work, s.Repos.Dir(rp), "main", map[string]string{"a.txt": "one\n", ci.ConfigFile: "test:\n  script: [echo hi]\n"})
	pushBranch(t, work, s.Repos.Dir(rp), "feat", map[string]string{"b.txt": "bee\n"})

	// repo admin page: instance switch off hides the switch and refuses enabling
	if p := a.do("GET", "/alice/pub/settings/anonymous", nil).Body.String(); !strings.Contains(p, "allow_anonymous_merge_requests</code> is off") || strings.Contains(p, `name="enabled"`) {
		t.Fatalf("instance-off page:\n%s", p)
	}
	if w := a.post("/alice/pub/settings/anonymous", url.Values{"enabled": {"1"}}); w.Code != 422 {
		t.Fatalf("enable with instance off: %d", w.Code)
	}
	set, _ := settings.Get(t.Context(), pool)
	set.AllowAnonymousMRs = true
	if err := settings.Save(t.Context(), pool, set); err != nil {
		t.Fatal(err)
	}
	if p := a.do("GET", "/alice/pub/settings/anonymous", nil).Body.String(); !strings.Contains(p, `name="enabled"`) {
		t.Fatal("switch missing while the instance switch is on")
	}
	if w := b.do("GET", "/alice/pub/settings/anonymous", nil); w.Code != 403 {
		t.Fatalf("non-admin settings: %d", w.Code)
	}
	if w := a.post("/alice/pub/settings/anonymous", url.Values{"enabled": {"1"}, "moderation": {"1"}}); w.Code != 200 {
		t.Fatalf("enable: %d %s", w.Code, w.Body)
	}

	// anonymous push with hostile name and title
	push := func(opts ...string) string {
		t.Helper()
		args := []string{"push", srv.URL + "/alice/pub.git", "HEAD:refs/for/main"}
		for _, o := range opts {
			args = append(args, "-o", o)
		}
		c := exec.Command("git", append([]string{"-c", "credential.helper=", "-c", "user.name=t", "-c", "user.email=t@x.test"}, args...)...)
		c.Dir = work
		c.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("push: %v\n%s", err, out)
		}
		return string(out)
	}
	out := push("email=eve@example.com", "name=<script>alert(1)</script>", "title=<img src=x onerror=alert(1)>", "description=<script>alert(2)</script> hi")
	tok := regexp.MustCompile(`EDIT TOKEN[^:]*: (\S+)`).FindStringSubmatch(out)
	if tok == nil {
		t.Fatalf("no token:\n%s", out)
	}
	token := tok[1]
	const mrPath = "/alice/pub/merge_requests/1"

	// by design a read-only user can ls-remote and fetch the pending MR head with plain git over HTTP
	var bobID int64
	pool.QueryRow(t.Context(), `SELECT id FROM users WHERE username='bob'`).Scan(&bobID)
	bobTok, err := auth.CreatePAT(t.Context(), pool, bobID, "t", []string{"repo:read"})
	if err != nil {
		t.Fatal(err)
	}
	gitAs := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", append([]string{"-c", "credential.helper="}, args...)...)
		c.Dir = t.TempDir()
		c.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	bobURL := strings.Replace(srv.URL, "http://", "http://bob:"+bobTok+"@", 1) + "/alice/pub.git"
	if out := gitAs("ls-remote", bobURL); !strings.Contains(out, "refs/merge-requests/1/head") {
		t.Fatalf("ls-remote hides the MR head:\n%s", out)
	}
	dst := t.TempDir()
	gitAs("-C", dst, "init", "-q")
	gitAs("-C", dst, "fetch", "-q", bobURL, "refs/merge-requests/1/head")
	if out := gitAs("-C", dst, "show", "-s", "--format=%H", "FETCH_HEAD"); len(strings.TrimSpace(out)) != 40 {
		t.Fatalf("FETCH_HEAD: %q", out)
	}
	if p := c.do("GET", mrPath, nil).Body.String(); !strings.Contains(p, "git fetch origin refs/merge-requests/1/head &amp;&amp; git checkout FETCH_HEAD") || !strings.Contains(p, "http://git.test/alice/pub.git") {
		t.Fatalf("MR page lacks the check-out box:\n%s", p)
	}
	if p := c.do("GET", "/alice/pub/merge_requests/pending", nil).Body.String(); !strings.Contains(p, "refs/merge-requests/1/head") {
		t.Fatalf("queue page lacks the fetch ref:\n%s", p)
	}

	// pending: hidden from anonymous, read users and the list; visible to write users
	for _, cl := range []*client{anon, b} {
		if w := cl.do("GET", mrPath, nil); w.Code != 404 {
			t.Fatalf("pending MR visible to non-writer: %d", w.Code)
		}
	}
	if p := b.do("GET", "/alice/pub/merge_requests", nil).Body.String(); !strings.Contains(p, "No merge requests found") || strings.Contains(p, "waiting for review") {
		t.Fatalf("list for reader:\n%s", p)
	}
	if w := b.do("GET", "/alice/pub/merge_requests/pending", nil); w.Code != 403 {
		t.Fatalf("queue for reader: %d", w.Code)
	}
	if w := b.post(mrPath+"/moderate", url.Values{"op": {"approve"}}); w.Code != 403 {
		t.Fatalf("reader approve: %d", w.Code)
	}
	if p := c.do("GET", "/alice/pub/merge_requests", nil).Body.String(); !strings.Contains(p, "1 anonymous merge request(s) waiting for review") {
		t.Fatalf("list for writer:\n%s", p)
	}
	q1 := c.do("GET", "/alice/pub/merge_requests/pending", nil).Body.String()
	if !strings.Contains(q1, "&lt;img src=x onerror=alert(1)&gt;") || strings.Contains(q1, "<img src=x") || strings.Contains(q1, "eve@example.com") {
		t.Fatalf("queue page (escaping / email only for admins):\n%s", q1)
	}
	if p := a.do("GET", "/alice/pub/merge_requests/pending", nil).Body.String(); !strings.Contains(p, "eve@example.com") {
		t.Fatal("admin must see the email")
	}
	// no pipeline starts automatically, and a pending MR cannot be run
	var pipes, trigs int
	count := func() {
		pool.QueryRow(t.Context(), `SELECT count(*) FROM pipelines WHERE repo_id=$1 AND source='merge_request_event'`, rp.ID).Scan(&pipes)
		pool.QueryRow(t.Context(), `SELECT count(*) FROM pipeline_triggers WHERE mr_id IS NOT NULL`).Scan(&trigs)
	}
	if count(); pipes != 0 || trigs != 0 {
		t.Fatalf("auto pipeline: %d pipelines %d triggers", pipes, trigs)
	}
	if w := c.post(mrPath+"/pipeline", nil); w.Code != 422 {
		t.Fatalf("run pipeline on pending: %d", w.Code)
	}

	// the token holder sees only the token page; comments need the token
	anonURL := mrPath + "/anon"
	w := anon.do("GET", anonURL+"?token="+token, nil)
	if w.Code != 200 || w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("token page: %d %v", w.Code, w.Header())
	}
	if body := w.Body.String(); strings.Contains(body, "<img src=x") || strings.Contains(body, "<script>alert") || !strings.Contains(body, "waiting for a maintainer") {
		t.Fatalf("token page not escaped / no pending note:\n%s", body)
	}
	for _, bad := range []string{"", "?token=wrong", "?token=" + token + "x"} {
		if w := anon.do("GET", anonURL+bad, nil); w.Code != 403 {
			t.Fatalf("GET %q: %d", bad, w.Code)
		}
	}
	if w := anon.do("POST", anonURL, url.Values{"token": {"wrong"}, "body": {"hi"}}); w.Code != 403 {
		t.Fatalf("POST wrong token: %d", w.Code)
	}
	w = anon.do("POST", anonURL, url.Values{"token": {token}, "body": {"hello <script>alert(3)</script> **bold**"}})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Comment added.") || strings.Contains(w.Body.String(), "<script>alert(3)") || !strings.Contains(w.Body.String(), "<strong>bold</strong>") {
		t.Fatalf("anon comment: %d\n%s", w.Code, w.Body)
	}
	// the token grants nothing else
	for _, p := range []string{mrPath, "/alice/pub", "/alice/pub/merge_requests"} {
		if w := anon.do("GET", p+"?token="+token, nil); w.Code != 404 {
			t.Fatalf("anonymous GET %s: %d", p, w.Code)
		}
	}
	if w := anon.do("POST", mrPath+"/comments", url.Values{"token": {token}, "body": {"x"}}); w.Code != 404 {
		t.Fatalf("anonymous POST to the normal comment route: %d", w.Code)
	}

	// approve: visible, badge, name escaped, email admin-only
	if w := c.post(mrPath+"/moderate", url.Values{"op": {"approve"}}); w.Code != 303 {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	page := b.do("GET", mrPath, nil)
	body := page.Body.String()
	if page.Code != 200 || !strings.Contains(body, `<span class="Label Label--secondary">anonymous</span>`) || !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") ||
		strings.Contains(body, "<script>alert") || strings.Contains(body, "<img src=x") || strings.Contains(body, "eve@example.com") ||
		!strings.Contains(body, "<strong>bold</strong>") {
		t.Fatalf("approved MR page (reader): %d\n%s", page.Code, body)
	}
	if body := c.do("GET", mrPath, nil).Body.String(); strings.Contains(body, "eve@example.com") || !strings.Contains(body, "Run pipeline") {
		t.Fatal("writer: no email, but a Run pipeline button expected")
	}
	if body := a.do("GET", mrPath, nil).Body.String(); !strings.Contains(body, "eve@example.com") {
		t.Fatal("admin must see the email")
	}
	if p := b.do("GET", "/alice/pub/merge_requests", nil).Body.String(); !strings.Contains(p, `<span class="Label Label--secondary">anonymous</span>`) || !strings.Contains(p, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("list badge/name:\n%s", p)
	}
	if b.do("GET", mrPath, nil); strings.Contains(b.do("GET", mrPath, nil).Body.String(), "Run pipeline") {
		t.Fatal("reader sees Run pipeline")
	}

	// approval did not start a pipeline; a writer starts one by hand, untrusted; readers cannot
	if count(); pipes != 0 || trigs != 0 {
		t.Fatalf("pipeline after approval: %d / %d", pipes, trigs)
	}
	if w := b.post(mrPath+"/pipeline", nil); w.Code != 403 {
		t.Fatalf("reader run: %d", w.Code)
	}
	if w := c.post(mrPath+"/pipeline", nil); w.Code != 303 {
		t.Fatalf("run: %d %s", w.Code, w.Body)
	}
	var untrusted bool
	if err := pool.QueryRow(t.Context(), `SELECT untrusted FROM pipelines WHERE repo_id=$1 AND source='merge_request_event'`, rp.ID).Scan(&untrusted); err != nil || !untrusted {
		t.Fatalf("manual pipeline untrusted=%v err=%v", untrusted, err)
	}

	// token comment on an approved MR still works; instance switch off closes the token page
	if w := anon.do("POST", anonURL, url.Values{"token": {token}, "body": {"again"}}); w.Code != 200 {
		t.Fatalf("anon comment on open MR: %d", w.Code)
	}
	set.AllowAnonymousMRs = false
	settings.Save(t.Context(), pool, set)
	if w := anon.do("GET", anonURL+"?token="+token, nil); w.Code != 404 {
		t.Fatalf("token page with instance switch off: %d", w.Code)
	}
	set.AllowAnonymousMRs = true
	settings.Save(t.Context(), pool, set)

	// bans via the settings page, and the repo stays unchanged for others
	if w := a.post("/alice/pub/settings/anonymous/ban", url.Values{"kind": {"email"}, "value": {"EVE@example.com"}}); w.Code != 200 {
		t.Fatalf("ban: %d", w.Code)
	}
	if p := a.do("GET", "/alice/pub/settings/anonymous", nil).Body.String(); !strings.Contains(p, "eve@example.com</code>") {
		t.Fatalf("ban not listed: %s", p)
	}
	if w := a.post("/alice/pub/settings/anonymous/ban", url.Values{"kind": {"ip"}, "value": {"not-an-ip"}}); w.Code != 422 {
		t.Fatalf("bad ip: %d", w.Code)
	}
	if w := a.post("/alice/pub/settings/anonymous/ban", url.Values{"op": {"unban"}, "kind": {"email"}, "value": {"eve@example.com"}}); w.Code != 200 {
		t.Fatalf("unban: %d", w.Code)
	}
	if w := a.post("/alice/pub/settings/anonymous/bulk", url.Values{"op": {"delete"}}); w.Code != 200 || !strings.Contains(w.Body.String(), "1 anonymous merge request(s) deleted") {
		t.Fatalf("bulk delete: %d %s", w.Code, w.Body)
	}
	if w := b.do("GET", mrPath, nil); w.Code != 404 {
		t.Fatalf("deleted MR: %d", w.Code)
	}
}
