package web

import (
	"net/url"
	"strings"
	"testing"

	"gitpit/internal/db"
)

func TestRepoTabsForReaders(t *testing.T) {
	pool := db.TestPool(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir()})
	addUser(t, pool, "alice", "user")
	addUser(t, pool, "bob", "user")
	h := s.Handler()
	a, b := newClient(t, h), newClient(t, h)
	a.login("alice", "password123")
	b.login("bob", "password123")
	a.post("/new", url.Values{"name": {"r"}, "visibility": {"public"}})
	a.post("/alice/r/issues", url.Values{"title": {"one"}})
	for _, p := range []string{"/alice/r", "/alice/r/issues", "/alice/r/issues/1", "/alice/r/merge_requests", "/alice/r/pipelines"} {
		for who, c := range map[string]*client{"alice": a, "bob": b} {
			w := c.do("GET", p, nil)
			if w.Code != 200 && w.Code != 404 { // pipelines is 404 when CI is not wired
				t.Fatalf("%s %s: %d", who, p, w.Code)
			}
			body := w.Body.String()
			if w.Code != 200 {
				continue
			}
			for _, want := range []string{`/alice/r/issues">Issues <span class="badge">1</span>`, `/alice/r/merge_requests">Merge requests`, `/alice/r/search">Search`} {
				if !strings.Contains(body, want) {
					t.Errorf("%s %s: missing %s", who, p, want)
				}
			}
			if got := strings.Contains(body, `/alice/r/settings"`); got != (who == "alice") {
				t.Errorf("%s %s: settings link = %v", who, p, got)
			}
		}
	}
}
