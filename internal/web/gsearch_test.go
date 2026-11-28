package web

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"gitpit/internal/db"
	"gitpit/internal/settings"
)

func TestParseGQuery(t *testing.T) {
	g := parseGQuery(`foo repo:a/b user:bob type:mrs is:open bar:baz repo:bad`)
	if g.Repo != "a/b" || g.User != "bob" || g.Type != "mr" || g.State != "open" || g.Text() != "foo bar:baz repo:bad" {
		t.Fatalf("%+v", g)
	}
}

func TestParseGQueryTopic(t *testing.T) {
	g := parseGQuery(`topic:Go-App topic:Bad_Topic foo`)
	if g.Topic != "go-app" || g.Text() != "topic:Bad_Topic foo" {
		t.Fatalf("%+v", g)
	}
}

// topic: filters repos and never widens visibility: private repos only for those who can read them.
func TestGlobalSearchTopicPermissions(t *testing.T) {
	pool := db.TestPool(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir()})
	owner := addUser(t, pool, "owner", "user")
	addUser(t, pool, "stranger", "user")
	for _, r := range []struct{ name, vis, topics string }{{"pub-go", "public", "{go,cli}"}, {"priv-go", "private", "{go}"}, {"pub-rust", "public", "{rust}"}} {
		if _, err := pool.Exec(context.Background(), `INSERT INTO repos (owner_id, name, visibility, topics) VALUES ($1,$2,$3,$4)`, owner.ID, r.name, r.vis, r.topics); err != nil {
			t.Fatal(err)
		}
	}
	for who, want := range map[string]string{"owner": "pub-go priv-go", "stranger": "pub-go"} {
		c := newClient(t, s.Handler())
		c.login(who, "password123")
		body := c.do("GET", "/search?q=topic:go&type=repos", nil).Body.String()
		for _, n := range []string{"pub-go", "priv-go", "pub-rust"} {
			if got := strings.Contains(body, "owner/"+n); got != strings.Contains(want, n) {
				t.Errorf("%s: %s visible=%v", who, n, got)
			}
		}
	}
	c := newClient(t, s.Handler())
	c.login("owner", "password123")
	if b := c.do("GET", "/search?q=topic:cli+pub&type=repos", nil).Body.String(); !strings.Contains(b, "owner/pub-go") || strings.Contains(b, "owner/priv-go") {
		t.Error("topic combined with words")
	}
}

func TestMarkWords(t *testing.T) {
	if got := string(markWords("a<b> Foo foobar", []string{"foo", "oba"})); got != "a&lt;b&gt; <mark>Foo</mark> <mark>fooba</mark>r" {
		t.Fatal(got)
	}
}

// Permission matrix: every result type honours repo.Can(Read) for owner, collaborator, stranger, anonymous (both
// allow_anonymous_read settings) and admin.
func TestGlobalSearchPermissions(t *testing.T) {
	pool, qc := db.TestPoolCounted(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir()})
	ctx := context.Background()
	owner := addUser(t, pool, "owner", "user")
	collab := addUser(t, pool, "collab", "user")
	addUser(t, pool, "stranger", "user")
	addUser(t, pool, "root", "admin")
	sha := "0123456789012345678901234567890123456789"
	exec := func(q string, a ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, a...); err != nil {
			t.Fatal(err)
		}
	}
	// zebra-pub is public, zebra-priv private (collab has read), both fully populated.
	for _, rp := range []struct{ name, vis string }{{"zebra-pub", "public"}, {"zebra-priv", "private"}} {
		var id int64
		if err := pool.QueryRow(ctx, `INSERT INTO repos (owner_id, name, description, visibility) VALUES ($1,$2,'zebra repo',$3) RETURNING id`, owner.ID, rp.name, rp.vis).Scan(&id); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO issues (repo_id, number, author_id, title) VALUES ($1,1,$2,'zebra issue')`, id, owner.ID)
		exec(`INSERT INTO merge_requests (repo_id, iid, author_id, title, target_branch, head_sha) VALUES ($1,1,$2,'zebra mr','main',$3)`, id, owner.ID, sha)
		exec(`INSERT INTO merge_requests (repo_id, iid, author_id, title, target_branch, head_sha, state, source) VALUES ($1,2,NULL,'zebra pending','main',$2,'pending_review','anonymous')`, id, sha)
		exec(`INSERT INTO index_state (repo_id, commit_sha, status, finished_at) VALUES ($1,$2,'done',now())`, id, sha)
		exec(`INSERT INTO indexed_blobs VALUES ($1,'b1',true)`, id)
		exec(`INSERT INTO commit_files VALUES ($1,$2,'main.go','b1')`, id, sha)
		exec(`INSERT INTO file_content_search (repo_id, blob_sha, content) VALUES ($1,'b1',E'package main\nfunc zebraRun() {}\n')`, id)
		exec(`INSERT INTO blob_symbols VALUES ($1,'b1','zebraRun','function',2,5,true)`, id)
		if rp.vis == "private" {
			exec(`INSERT INTO repo_collaborators VALUES ($1,$2,'read')`, id, collab.ID)
		}
	}
	// hidden: owner's repo with the same words but pending MR on a public repo must never show for anyone.
	type viewer struct {
		name, login string
		anonRead    bool
		wantPriv    bool
	}
	cases := []viewer{
		{"owner", "owner", false, true}, {"collab", "collab", false, true}, {"stranger", "stranger", false, false},
		{"admin", "root", false, true}, {"anon-off", "", false, false}, {"anon-on", "", true, false},
	}
	for _, v := range cases {
		set, _ := settings.Get(ctx, pool)
		set.AllowAnonymousRead = v.anonRead
		if err := settings.Save(ctx, pool, set); err != nil {
			t.Fatal(err)
		}
		c := newClient(t, s.Handler())
		c.ip = "10.9." + string(rune('0'+len(v.name)%10)) + ".1:1" // own rate-limit bucket per viewer
		if v.login != "" {
			c.login(v.login, "password123")
		}
		wantPub := v.login != "" || v.anonRead
		for _, typ := range []string{"repos", "code", "symbols", "issues", "mr", "users"} {
			q := "zebra"
			if typ == "users" {
				q = "stra"
			}
			w := c.do("GET", "/search?"+url.Values{"q": {q}, "type": {typ}}.Encode(), nil)
			body := w.Body.String()
			if w.Code != 200 {
				t.Fatalf("%s/%s: %d", v.name, typ, w.Code)
			}
			if typ == "users" {
				if got := strings.Contains(body, `href="/stranger"`); got != wantPub {
					t.Errorf("%s users: stranger visible=%v want %v", v.name, got, wantPub)
				}
				continue
			}
			if got := strings.Contains(body, "zebra-pub"); got != wantPub {
				t.Errorf("%s/%s: public visible=%v want %v", v.name, typ, got, wantPub)
			}
			if got := strings.Contains(body, "zebra-priv"); got != v.wantPriv {
				t.Errorf("%s/%s: private visible=%v want %v", v.name, typ, got, v.wantPriv)
			}
			if strings.Contains(body, "zebra pending") {
				t.Errorf("%s/%s: pending_review MR listed", v.name, typ)
			}
		}
		if v.login == "" && !v.anonRead {
			continue
		}
		// counts of the sidebar must not leak private repos either
		body := c.do("GET", "/search?q=zebra&type=repos", nil).Body.String()
		wantN := 0
		switch {
		case v.wantPriv:
			wantN = 2
		case wantPub:
			wantN = 1
		}
		if !strings.Contains(body, `Repositories <span class="Counter ml-auto">`+string(rune('0'+wantN))+`</span>`) {
			t.Errorf("%s: repos count != %d", v.name, wantN)
		}
	}

	// repo: qualifier, and query count is constant
	c := newClient(t, s.Handler())
	c.login("owner", "password123")
	if b := c.do("GET", "/search?q=zebra+repo:owner/zebra-priv&type=repos", nil).Body.String(); strings.Contains(b, "owner/zebra-pub") || !strings.Contains(b, "owner/zebra-priv") {
		t.Error("repo: qualifier")
	}
	if b := c.do("GET", "/search?q=zebraRun&type=code", nil).Body.String(); !strings.Contains(b, "<mark>zebraRun</mark>") || !strings.Contains(b, "/blob/"+"0123456789012345678901234567890123456789/main.go#L2") {
		t.Errorf("code hit missing (%d bytes)", len(b))
	}
	n := func(path string) int {
		before := qc.N()
		if w := c.do("GET", path, nil); w.Code != 200 {
			t.Fatal(path, w.Code)
		}
		return qc.N() - before
	}
	small := map[string]int{}
	paths := []string{"/search?q=zebra&type=repos", "/search?q=zebra&type=code", "/search?q=zebra&type=symbols", "/search?q=zebra&type=issues", "/search?q=zebra&type=mr", "/search?q=own&type=users"}
	for _, p := range paths {
		small[p] = n(p)
	}
	var rid int64
	pool.QueryRow(ctx, `SELECT id FROM repos WHERE name='zebra-pub'`).Scan(&rid)
	for i := 3; i < 20; i++ {
		exec(`INSERT INTO issues (repo_id, number, author_id, title) VALUES ($1,$2,$3,'zebra more')`, rid, i, owner.ID)
		exec(`INSERT INTO repos (owner_id, name, description, visibility) VALUES ($1,'zebra-'||$2::text,'zebra','public')`, owner.ID, strconv.Itoa(i))
	}
	for _, p := range paths {
		if big := n(p); big != small[p] {
			t.Errorf("%s: %d vs %d queries (N+1)", p, small[p], big)
		}
	}
}

func TestGlobalSearchRateLimitAnonymous(t *testing.T) {
	pool, _ := db.TestPoolCounted(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir()})
	set, _ := settings.Get(context.Background(), pool)
	set.AllowAnonymousRead = true
	settings.Save(context.Background(), pool, set)
	c := newClient(t, s.Handler())
	got429 := false
	for i := 0; i < 30 && !got429; i++ {
		got429 = c.do("GET", "/search?q=abc", nil).Code == 429
	}
	if !got429 {
		t.Error("anonymous search is not rate limited")
	}
}
