package web

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gitpit/internal/db"
	"gitpit/internal/repo"
)

func TestAboutSidebar(t *testing.T) {
	ctx := context.Background()
	pool := db.TestPool(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir(), SSHHost: "git.test", SSHPort: "2222"})
	alice := addUser(t, pool, "alice", "user")
	addUser(t, pool, "bob", "user")
	rp, err := s.Repos.Create(ctx, alice, "proj", repo.CreateOpts{Visibility: "public", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	priv, err := s.Repos.Create(ctx, alice, "hidden", repo.CreateOpts{Visibility: "private", DefaultBranch: "main"})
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
	has := func(page string, want ...string) {
		t.Helper()
		for _, x := range want {
			if !strings.Contains(page, x) {
				t.Errorf("page misses %q", x)
			}
		}
	}
	lacks := func(page string, bad ...string) {
		t.Helper()
		for _, x := range bad {
			if strings.Contains(page, x) {
				t.Errorf("page contains %q", x)
			}
		}
	}

	// empty repo: trimmed sidebar with empty states; admin sees the gear, others do not
	empty := get(a, "/alice/proj", 200)
	has(empty, "repo-side", "No description, website, or topics provided.", "No releases published", "Create a new release", "No packages published", "Publish your first package", `href="/alice/proj/settings" aria-label="Edit repository details"`)
	lacks(empty, "Languages", "Contributors", "Readme")
	if e := get(b, "/alice/proj", 200); strings.Contains(e, "Create a new release") || strings.Contains(e, "Edit repository details") {
		t.Error("write/admin links shown to a reader")
	}

	// XSS in description; website/topics through the real settings form
	form := func(site, topics string) url.Values {
		return url.Values{"description": {`<img src=x onerror=alert(1)> "q"`}, "default_branch": {"main"}, "visibility": {"public"}, "merge_requests": {"on"}, "issues": {"on"},
			"merge_strategy": {"merge"}, "website": {site}, "topics": {topics}}
	}
	for _, bad := range []url.Values{form("javascript:alert(1)", "go"), form("https://ok.example", "<script>"), form("https://ok.example", "Bad_Topic")} {
		if w := a.post("/alice/proj/settings", bad); w.Code != 422 {
			t.Fatalf("bad settings %v: %d", bad, w.Code)
		}
	}
	if w := a.post("/alice/proj/settings", form(`https://example.com/a?x=1&y="2"`, "Go web-app go")); w.Code != 200 {
		t.Fatalf("settings: %d %s", w.Code, w.Body)
	}
	about := get(b, "/alice/proj", 200)
	has(about, `href="https://example.com/a?x=1&amp;y=%222%22" rel="noopener noreferrer nofollow"`, `&lt;img src=x onerror=alert(1)&gt;`, `href="/search?q=topic:go&amp;type=repos"`, `>web-app</a>`)
	lacks(about, "<img src=x", "No description")
	if strings.Count(about, `class="topic-tag"`) != 2 {
		t.Error("topics not de-duplicated")
	}
	has(get(a, "/alice/proj/settings", 200), `value="go web-app"`, `value="https://example.com/a?x=1&amp;y=&#34;2&#34;"`)

	// non-empty repo: README, MIT licence, languages, contributors (alice by email, Zed unlinked), no emails in HTML
	wd := t.TempDir()
	w := func(name, content string) {
		os.MkdirAll(filepath.Dir(filepath.Join(wd, name)), 0o755)
		os.WriteFile(filepath.Join(wd, name), []byte(content), 0o644)
	}
	sh(t, wd, "init", "-q", "-b", "main")
	w("README.md", "# Title\n")
	w("LICENSE", mitText)
	w("main.go", strings.Repeat("package main\n", 30))
	w("tool.py", strings.Repeat("x = 1\n", 20))
	w("vendor/skip.go", strings.Repeat("package v\n", 1000))
	w("data.json", strings.Repeat("{}\n", 1000))
	sh(t, wd, "add", ".")
	sh(t, wd, "-c", "user.name=alice", "-c", "user.email=alice@x.org", "commit", "-qm", "first", "--author", "Al Ice <alice@x.org>")
	w("tool.py", strings.Repeat("x = 2\n", 20))
	sh(t, wd, "commit", "-qam", "second", "--author", "Zed Zed <zed-secret@nowhere.example>")
	sh(t, wd, "push", "-q", s.Repos.Dir(rp), "main")
	sh(t, wd, "push", "-q", s.Repos.Dir(priv), "main")
	if _, err := pool.Exec(ctx, `INSERT INTO releases (repo_id, tag_name, title, author_id, published_at) VALUES ($1,'v1','',$2,now()), ($1,'v2','Second',$2,now()), ($1,'draft','D',$2,NULL)`, rp.ID, alice.ID); err != nil {
		t.Fatal(err)
	}
	pool.Exec(ctx, `UPDATE releases SET draft=true WHERE tag_name='draft'`)

	home := get(b, "/alice/proj", 200)
	has(home, "Readme", `/alice/proj/blob/main/README.md`, "MIT license", `/alice/proj/blob/main/LICENSE`, "2 commits", "Activity",
		"Contributors", `title="Al Ice · 1 commit"`, `href="/alice" class="avatar-initial"`, `title="Zed Zed · 1 commit"`,
		"Languages", `title="Go `, `title="Python `, "Latest", "Second", "+ 1 release", "/alice/proj/releases/tag/v2")
	lacks(home, "JSON", "alice@x.org", "zed-secret", "Create a new release", "draft")
	if !strings.Contains(home, "Go</span>") || strings.Contains(home, `title="Other`) {
		t.Error("language legend")
	}
	// Go 30*13=390 B vs Python 20*6=120: 76.5 / 23.5 (vendor + data excluded)
	has(home, "76.5%", "23.5%")
	// /tree/<ref> root has it, a sub directory does not
	has(get(b, "/alice/proj/tree/main", 200), "repo-side")
	lacks(get(b, "/alice/proj/tree/main/vendor", 200), "repo-side")
	// second render is served from the caches and is identical
	if get(b, "/alice/proj", 200) != home {
		t.Error("cached render differs")
	}
	// private repo: unchanged 404 for strangers, sidebar for the owner
	get(b, "/alice/hidden", 404)
	get(anon, "/alice/hidden", 404)
	has(get(a, "/alice/hidden", 200), "repo-side", "Languages")
}

func TestAboutPackages(t *testing.T) {
	ctx := context.Background()
	pool := db.TestPool(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir()})
	alice := addUser(t, pool, "alice", "user")
	rp, err := s.Repos.Create(ctx, alice, "proj", repo.CreateOpts{Visibility: "public", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	for i, img := range []string{"", "a", "b", "c"} {
		var mid int64
		if err := pool.QueryRow(ctx, `INSERT INTO registry_manifests (repo_id, image_path, digest, media_type, size, body) VALUES ($1,$2,'sha256:'||$3::text,'x',1,'{}') RETURNING id`, rp.ID, img, strconv.Itoa(i)).Scan(&mid); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO registry_tags (repo_id, image_path, tag, manifest_id) VALUES ($1,$2,'latest',$3), ($1,$2,'v1',$3)`, rp.ID, img, mid); err != nil {
			t.Fatal(err)
		}
	}
	c := newClient(t, s.Handler())
	c.login("alice", "password123")
	body := c.do("GET", "/alice/proj", nil).Body.String()
	for _, want := range []string{"Packages", `<span class="Counter">4</span>`, "2 tags", "docker pull git.test/alice/proj", "+ 1 more package"} {
		if !strings.Contains(body, want) {
			t.Errorf("misses %q", want)
		}
	}
	if strings.Contains(body, "No packages published") {
		t.Error("empty state shown")
	}
}
