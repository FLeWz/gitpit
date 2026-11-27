package web

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gitpit/internal/db"
	"gitpit/internal/repo"
)

// pushBranch commits files on top of main of the bare repo at dir (work is a scratch clone) and pushes name.
func pushBranch(t *testing.T, work, dir, name string, files map[string]string) {
	t.Helper()
	git := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@x.test"}, args...)...)
		c.Dir = work
		c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if _, err := os.Stat(filepath.Join(work, ".git")); err != nil {
		git("init", "-q", "-b", "scratch", ".")
	}
	if out, _ := exec.Command("git", "-C", dir, "rev-parse", "-q", "--verify", "refs/heads/main").Output(); len(out) > 0 {
		git("fetch", "-q", dir, "+refs/heads/main:refs/heads/basemain")
		git("checkout", "-q", "-B", name, "basemain")
	} else {
		git("checkout", "-q", "--orphan", name)
	}
	for f, c := range files {
		os.WriteFile(filepath.Join(work, f), []byte(c), 0o644)
	}
	git("add", ".")
	git("commit", "-q", "-m", "work on "+name)
	git("push", "-q", "-f", dir, "HEAD:refs/heads/"+name)
}

func TestMergeRequestsUI(t *testing.T) {
	pool := db.TestPool(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir(), SSHHost: "git.test", SSHPort: "2222"})
	addUser(t, pool, "alice", "user")
	addUser(t, pool, "bob", "user")
	addUser(t, pool, "carol", "user")
	h := s.Handler()
	a, b, c, anon := newClient(t, h), newClient(t, h), newClient(t, h), newClient(t, h)
	a.login("alice", "password123")
	b.login("bob", "password123")
	c.login("carol", "password123")
	a.post("/new", url.Values{"name": {"pub"}, "visibility": {"public"}})
	a.post("/new", url.Values{"name": {"priv"}, "visibility": {"private"}})
	rp, err := s.Repos.Get(t.Context(), nil, "alice", "pub")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Repos.SetCollaborator(t.Context(), rp, "carol", "write"); err != nil {
		t.Fatal(err)
	}
	dir, work := s.Repos.Dir(rp), t.TempDir()
	pushBranch(t, work, dir, "main", map[string]string{"a.txt": "one\ntwo\n"})
	pushBranch(t, work, dir, "feat", map[string]string{"b.txt": "bee\n"})

	code := func(cl *client, method, path string, form url.Values, want int) string {
		t.Helper()
		var w = cl.do(method, path, form)
		if method == "POST" && cl != anon {
			w = cl.post(path, form)
		}
		if w.Code != want {
			t.Fatalf("%s %s: %d want %d\n%s", method, path, w.Code, want, w.Body)
		}
		return w.Body.String()
	}
	// private repo: invisible; anonymous cannot see the public one either (allow_anonymous_read off)
	code(b, "GET", "/alice/priv/merge_requests", nil, 404)
	code(anon, "GET", "/alice/pub/merge_requests", nil, 404)
	// the tab is shown to everyone who can read, list is public to readers
	if p := code(b, "GET", "/alice/pub/merge_requests", nil, 200); !strings.Contains(p, "No merge requests found") {
		t.Fatal("empty list")
	}
	if p := code(a, "GET", "/alice/pub/settings", nil, 200); !strings.Contains(p, "Merge requests <span class=\"Counter\"") {
		t.Fatal("tab missing while MRs are on")
	}

	// new-MR form with a compare summary; CSRF-less POST is refused and creates nothing
	if p := code(b, "GET", "/alice/pub/merge_requests/new?source=feat&target=main", nil, 200); !strings.Contains(p, "1 commit(s), 1 file(s) changed") {
		t.Fatalf("compare summary missing:\n%s", p)
	}
	if w := b.do("POST", "/alice/pub/merge_requests", url.Values{"source": {"feat"}, "target": {"main"}, "title": {"no token"}}); w.Code != 403 {
		t.Fatalf("csrf: %d", w.Code)
	}
	code(b, "POST", "/alice/pub/merge_requests", url.Values{"source": {"feat"}, "target": {"main"}, "title": {""}}, 422)
	code(b, "POST", "/alice/pub/merge_requests", url.Values{"source": {"main"}, "target": {"main"}, "title": {"x"}}, 422)
	code(anon, "POST", "/alice/pub/merge_requests", nil, 404)

	// hostile content is escaped / sanitized
	w := b.post("/alice/pub/merge_requests", url.Values{"source": {"feat"}, "target": {"main"},
		"title": {`<script>alert(1)</script> t`}, "body": {"**bold** <img src=x onerror=alert(2)> [l](javascript:alert(3))"}})
	if w.Code != 303 || w.Header().Get("Location") != "/alice/pub/merge_requests/1" {
		t.Fatalf("create: %d %s", w.Code, w.Header().Get("Location"))
	}
	p := code(b, "GET", "/alice/pub/merge_requests/1", nil, 200)
	for _, bad := range []string{"<script>alert(1)", "onerror", "javascript:"} {
		if strings.Contains(p, bad) {
			t.Fatalf("unescaped %q in page", bad)
		}
	}
	if !strings.Contains(p, "&lt;script&gt;alert(1)") || !strings.Contains(p, "<strong>bold</strong>") || !strings.Contains(p, "No conflicts") {
		t.Fatalf("conversation page:\n%s", p)
	}
	if strings.Contains(p, `action="/alice/pub/merge_requests/1/merge"`) {
		t.Fatal("reader sees the merge form")
	}
	if p := code(b, "GET", "/alice/pub/merge_requests?state=open&q=bold", nil, 200); !strings.Contains(p, "1 Open") || !strings.Contains(p, "!1") {
		t.Fatalf("list/search:\n%s", p)
	}
	// commits and files tabs
	if p := code(b, "GET", "/alice/pub/merge_requests/1?tab=commits", nil, 200); !strings.Contains(p, "work on feat") {
		t.Fatal("commits tab")
	}
	files := code(b, "GET", "/alice/pub/merge_requests/1?tab=files", nil, 200)
	if !strings.Contains(files, "b.txt") || !strings.Contains(files, `class="cmt"`) || !strings.Contains(files, `id="inline-form"`) {
		t.Fatalf("files tab:\n%s", files)
	}

	// comments: conversation + inline (line anchored), markdown escaped, CSRF enforced, validation
	code(b, "POST", "/alice/pub/merge_requests/1/comments", url.Values{"body": {"looks <b>fine</b>"}}, 303)
	code(b, "POST", "/alice/pub/merge_requests/1/comments", url.Values{"body": {"inline note"}, "path": {"b.txt"}, "line": {"1"}, "side": {"new"}, "tab": {"files"}}, 303)
	code(b, "POST", "/alice/pub/merge_requests/1/comments", url.Values{"body": {"x"}, "path": {"b.txt"}, "line": {"0"}, "side": {"new"}}, 422)
	if w := b.do("POST", "/alice/pub/merge_requests/1/comments", url.Values{"body": {"no token"}}); w.Code != 403 {
		t.Fatalf("csrf comment: %d", w.Code)
	}
	if files = code(b, "GET", "/alice/pub/merge_requests/1?tab=files", nil, 200); !strings.Contains(files, `class="cm"`) || !strings.Contains(files, "inline note") || strings.Contains(files, "no token") {
		t.Fatalf("inline comment not shown on its line:\n%s", files)
	}
	if p = code(b, "GET", "/alice/pub/merge_requests/1", nil, 200); !strings.Contains(p, "<code>b.txt:1</code>") || strings.Contains(p, "<b>fine</b>") {
		t.Fatalf("conversation comments:\n%s", p)
	}

	// permissions: a reader cannot merge/approve, nor close someone else's MR; 404 for unknown MR
	code(c, "GET", "/alice/pub/merge_requests/99", nil, 404)
	code(b, "POST", "/alice/pub/merge_requests/1/merge", url.Values{"strategy": {"merge"}}, 403)
	code(b, "POST", "/alice/pub/merge_requests/1/approve", nil, 403)
	code(anon, "POST", "/alice/pub/merge_requests/1/merge", nil, 404)
	// the writer approves and sees the merge form; the author cannot approve own MR
	p = code(c, "GET", "/alice/pub/merge_requests/1", nil, 200)
	if !strings.Contains(p, `action="/alice/pub/merge_requests/1/merge"`) || !strings.Contains(p, "Approve</button>") {
		t.Fatalf("writer view:\n%s", p)
	}
	code(c, "POST", "/alice/pub/merge_requests/1/approve", nil, 303)
	if p = code(c, "GET", "/alice/pub/merge_requests/1", nil, 200); !strings.Contains(p, "<strong>1</strong>") {
		t.Fatal("approval count")
	}
	// close / reopen by the author, then merge with an overridden strategy + delete source branch
	code(b, "POST", "/alice/pub/merge_requests/1/state", url.Values{"state": {"closed"}}, 303)
	if p = code(b, "GET", "/alice/pub/merge_requests?state=closed", nil, 200); !strings.Contains(p, "1 Closed") {
		t.Fatal("closed tab")
	}
	code(c, "POST", "/alice/pub/merge_requests/1/merge", url.Values{"strategy": {"merge"}}, 422) // closed
	code(b, "POST", "/alice/pub/merge_requests/1/state", url.Values{"state": {"open"}}, 303)
	code(c, "POST", "/alice/pub/merge_requests/1/merge", url.Values{"strategy": {"squash"}, "delete_source": {"1"}}, 303)
	if p = code(b, "GET", "/alice/pub/merge_requests/1", nil, 200); !strings.Contains(p, "Merged by carol") {
		t.Fatalf("merged page:\n%s", p)
	}
	if out, _ := exec.Command("git", "-C", dir, "rev-parse", "-q", "--verify", "refs/heads/feat").Output(); len(out) != 0 {
		t.Fatal("source branch not deleted")
	}
	if out, _ := exec.Command("git", "-C", dir, "show", "main:b.txt").Output(); string(out) != "bee\n" {
		t.Fatalf("merged content: %q", out)
	}

	// conflict is reported on the page and blocks the merge button
	pushBranch(t, work, dir, "x", map[string]string{"a.txt": "one\nX\n"})
	pushBranch(t, work, dir, "y", map[string]string{"a.txt": "one\nY\n"})
	code(b, "POST", "/alice/pub/merge_requests", url.Values{"source": {"x"}, "target": {"main"}, "title": {"X"}}, 303)
	code(b, "POST", "/alice/pub/merge_requests", url.Values{"source": {"y"}, "target": {"main"}, "title": {"Y"}}, 303)
	code(c, "POST", "/alice/pub/merge_requests/2/merge", url.Values{"strategy": {"merge"}}, 303)
	if p = code(c, "GET", "/alice/pub/merge_requests/3", nil, 200); !strings.Contains(p, "has conflicts") || !strings.Contains(p, "<code>a.txt</code>") || !strings.Contains(p, "disabled>Merge") {
		t.Fatalf("conflict page:\n%s", p)
	}
	if p = code(c, "POST", "/alice/pub/merge_requests/3/merge", url.Values{"strategy": {"merge"}}, 422); !strings.Contains(p, "conflicts in a.txt") {
		t.Fatalf("conflict error page:\n%s", p)
	}

	// MRs off: everything is 404 for ordinary users; repo admins can still read existing MRs, read-only
	if err := s.Repos.UpdateSettings(t.Context(), rp, repo.Settings{Visibility: "public", DefaultBranch: "main", IssuesEnabled: true, MRMergeStrategy: "merge"}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/alice/pub/merge_requests", "/alice/pub/merge_requests/1", "/alice/pub/merge_requests/new"} {
		code(b, "GET", path, nil, 404)
		code(c, "GET", path, nil, 404)
	}
	code(b, "POST", "/alice/pub/merge_requests", url.Values{"source": {"y"}, "target": {"main"}, "title": {"x"}}, 404)
	code(a, "GET", "/alice/pub/merge_requests/new", nil, 404)
	code(a, "POST", "/alice/pub/merge_requests/3/merge", nil, 404)
	if p = code(a, "GET", "/alice/pub/merge_requests/3", nil, 200); strings.Contains(p, "/merge_requests/3/merge") || strings.Contains(p, "/merge_requests/3/comments") || !strings.Contains(p, "read-only") {
		t.Fatalf("admin read-only view:\n%s", p)
	}
	if p = code(a, "GET", "/alice/pub/settings", nil, 200); strings.Contains(p, "Merge requests <span class=\"Counter\"") {
		t.Fatal("tab still shown with MRs off")
	}
}
