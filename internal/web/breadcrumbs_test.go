package web

import (
	"context"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"gitpit/internal/db"
	"gitpit/internal/repo"
)

// Every breadcrumb and ref-selector link on browse pages must resolve (they used to 404:
// blob/blame crumbs linked parent directories as /blob/... and /blame/...).
func TestBreadcrumbLinksResolve(t *testing.T) {
	pool := db.TestPool(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir()})
	alice := addUser(t, pool, "alice", "user")
	rp, err := s.Repos.Create(context.Background(), alice, "proj", repo.CreateOpts{Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	wd := t.TempDir()
	for _, f := range []string{"a b/ü dir/deep/f x#1.txt", "top.txt"} {
		os.MkdirAll(filepath.Dir(filepath.Join(wd, f)), 0o755)
		os.WriteFile(filepath.Join(wd, f), []byte("hi\n"), 0o644)
	}
	sh(t, wd, "init", "-q", "-b", "main")
	sh(t, wd, "add", ".")
	sh(t, wd, "commit", "-qm", "one")
	sh(t, wd, "checkout", "-qb", "feature/x-y")
	sh(t, wd, "commit", "-qm", "two", "--allow-empty")
	sh(t, wd, "push", "-q", s.Repos.Dir(rp), "main", "feature/x-y")

	c := newClient(t, s.Handler())
	c.login("alice", "password123")
	crumbRe := regexp.MustCompile(`(?s)<nav class="crumbs".*?</nav>`)
	hrefRe := regexp.MustCompile(`href="([^"]+)"`)
	optRe := regexp.MustCompile(`<option value="([^"]+)"`)
	checked := 0
	for _, page := range []string{
		"/alice/proj",
		"/alice/proj/tree/main/a%20b/%C3%BC%20dir/deep",
		"/alice/proj/tree/main/a%20b/%C3%BC%20dir/deep/", // trailing slash
		"/alice/proj/tree/feature/x-y/a%20b",
		"/alice/proj/tree/feature/x-y",
		"/alice/proj/blob/main/a%20b/%C3%BC%20dir/deep/f%20x%231.txt",
		"/alice/proj/blob/feature/x-y/a%20b/%C3%BC%20dir/deep/f%20x%231.txt",
		"/alice/proj/blame/main/a%20b/%C3%BC%20dir/deep/f%20x%231.txt",
	} {
		w := c.do("GET", page, nil)
		if w.Code != 200 {
			t.Fatalf("GET %s: %d", page, w.Code)
		}
		body := w.Body.String()
		var links []string
		for _, m := range hrefRe.FindAllStringSubmatch(crumbRe.FindString(body), -1) {
			links = append(links, m[1])
		}
		for _, m := range optRe.FindAllStringSubmatch(body, -1) {
			links = append(links, m[1])
		}
		if len(links) == 0 {
			t.Errorf("%s: no crumbs found", page)
		}
		for _, l := range links {
			l = html.UnescapeString(l)
			if got := c.do("GET", l, nil).Code; got != 200 {
				t.Errorf("%s: crumb/ref link %s -> %d", page, l, got)
			}
			checked++
		}
	}
	t.Logf("checked %d links", checked)
}
