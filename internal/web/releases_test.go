package web

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gitpit/internal/auth"
	"gitpit/internal/db"
	"gitpit/internal/repo"
)

type relEnv struct {
	s                           *Server
	h                           http.Handler
	alice, bob, carol, dave, an *client // owner, writer, reader, stranger, anonymous
	pat                         string  // alice's repo:write PAT
	rp                          *repo.Repo
}

// relSetup: alice/pub (public) and alice/priv (private), bob write + carol read collaborators on both,
// with a pushed work tree (main, feature/x, tag v1).
func relSetup(t *testing.T) *relEnv {
	ctx := context.Background()
	pool := db.TestPool(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir()})
	alice := addUser(t, pool, "alice", "user")
	addUser(t, pool, "bob", "user")
	addUser(t, pool, "carol", "user")
	addUser(t, pool, "dave", "user")
	e := &relEnv{s: s, h: s.Handler()}
	wd := t.TempDir()
	sh(t, wd, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(wd, "a.txt"), []byte("hello\n"), 0o644)
	os.MkdirAll(filepath.Join(wd, "sub"), 0o755)
	os.WriteFile(filepath.Join(wd, "sub", "b.txt"), []byte("world\n"), 0o644)
	sh(t, wd, "add", ".")
	sh(t, wd, "commit", "-qm", "one")
	sh(t, wd, "tag", "v1")
	sh(t, wd, "checkout", "-qb", "feature/x")
	for _, name := range []string{"pub", "priv"} {
		vis := map[string]string{"pub": "public", "priv": "private"}[name]
		rp, err := s.Repos.Create(ctx, alice, name, repo.CreateOpts{Visibility: vis, DefaultBranch: "main"})
		if err != nil {
			t.Fatal(err)
		}
		sh(t, wd, "push", "-q", s.Repos.Dir(rp), "main", "feature/x", "v1")
		s.Repos.SetCollaborator(ctx, rp, "bob", "write")
		s.Repos.SetCollaborator(ctx, rp, "carol", "read")
		if name == "pub" {
			e.rp = rp
		}
	}
	for _, p := range []struct {
		c    **client
		name string
	}{{&e.alice, "alice"}, {&e.bob, "bob"}, {&e.carol, "carol"}, {&e.dave, "dave"}} {
		*p.c = newClient(t, e.h)
		(*p.c).login(p.name, "password123")
	}
	e.an = newClient(t, e.h)
	var err error
	if e.pat, err = auth.CreatePAT(ctx, pool, alice.ID, "ci", []string{"repo:write"}); err != nil {
		t.Fatal(err)
	}
	return e
}

type file struct{ name, ctype, body string }

// mp POSTs multipart fields+files as c (with its session CSRF unless noCSRF) and optional extra headers.
func (c *client) mp(path string, fields map[string]string, files []file, noCSRF bool, hdr map[string]string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if c.cookie != nil && !noCSRF {
		fields["csrf"] = c.csrf()
	}
	for k, v := range fields {
		mw.WriteField(k, v)
	}
	for _, f := range files {
		h := map[string][]string{"Content-Disposition": {`form-data; name="file"; filename="` + fnEsc.Replace(f.name) + `"`}, "Content-Type": {f.ctype}}
		p, _ := mw.CreatePart(h)
		io.WriteString(p, f.body)
	}
	mw.Close()
	r := httptest.NewRequest("POST", path, &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return c.send(r, hdr)
}

func (c *client) send(r *http.Request, hdr map[string]string) *httptest.ResponseRecorder {
	r.RemoteAddr = c.ip
	if c.cookie != nil {
		r.AddCookie(c.cookie)
	}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	return w
}

func (e *relEnv) code(c *client, method, path string) int { return c.do(method, path, nil).Code }

func TestReleasePermissions(t *testing.T) {
	e := relSetup(t)
	ctx := context.Background()
	// bob publishes one release and one draft
	for _, tag := range []string{"pub", "priv"} {
		if w := e.bob.mp("/alice/"+tag+"/releases", map[string]string{"tag": "v1", "existing": "1", "title": "One"}, nil, false, nil); w.Code != 303 {
			t.Fatalf("bob create on %s: %d %s", tag, w.Code, w.Body)
		}
		if w := e.alice.mp("/alice/"+tag+"/releases", map[string]string{"tag": "v2", "title": "Two", "draft": "1"}, nil, false, nil); w.Code != 303 {
			t.Fatalf("alice draft on %s: %d %s", tag, w.Code, w.Body)
		}
	}
	// expected codes: list, draft page, GET /releases/new, POST /releases (create) -- only checked for non-writers
	type row struct {
		c         *client
		name      string
		pub, priv [4]int
	}
	for _, r := range []row{
		{e.alice, "alice", [4]int{200, 200, 200, 0}, [4]int{200, 200, 200, 0}},
		{e.bob, "bob", [4]int{200, 200, 200, 0}, [4]int{200, 200, 200, 0}},
		{e.carol, "carol", [4]int{200, 404, 403, 403}, [4]int{200, 404, 403, 403}},
		{e.dave, "dave", [4]int{200, 404, 403, 403}, [4]int{404, 404, 404, 404}},
		{e.an, "anon", [4]int{404, 404, 404, 404}, [4]int{404, 404, 404, 404}}, // allow_anonymous_read off
	} {
		for tag, want := range map[string][4]int{"pub": r.pub, "priv": r.priv} {
			base := "/alice/" + tag
			got := [4]int{e.code(r.c, "GET", base+"/releases"), e.code(r.c, "GET", base+"/releases/tag/v2"), e.code(r.c, "GET", base+"/releases/new"), 0}
			if want[3] != 0 {
				got[3] = r.c.mp(base+"/releases", map[string]string{"tag": "x-" + r.name}, nil, false, nil).Code
			}
			if got != want {
				t.Errorf("%s on %s: list/draft/new/create = %v, want %v", r.name, tag, got, want)
			}
		}
	}
	// drafts never leak in the list/download either
	if p := e.carol.do("GET", "/alice/pub/releases", nil).Body.String(); strings.Contains(p, ">Two<") || !strings.Contains(p, ">One<") {
		t.Error("carol sees the draft in the list")
	}
	if p := e.alice.do("GET", "/alice/pub/releases", nil).Body.String(); !strings.Contains(p, ">Two<") || !strings.Contains(p, "Draft") {
		t.Error("owner misses the draft")
	}
	if got := e.code(e.carol, "GET", "/alice/pub/releases/latest"); got != 303 {
		t.Errorf("latest: %d", got)
	}
	// anonymous read on: public readable, private still hidden
	auth.SetSetting(ctx, e.s.Pool, "allow_anonymous_read", "true")
	if got := e.code(e.an, "GET", "/alice/pub/releases"); got != 200 {
		t.Errorf("anon public with setting: %d", got)
	}
	if got := e.code(e.an, "GET", "/alice/pub/releases/tag/v2"); got != 404 {
		t.Errorf("anon draft: %d", got)
	}
	if got := e.code(e.an, "GET", "/alice/pub/releases/new"); got != 303 {
		t.Errorf("anon new form: %d", got)
	}
	if got := e.code(e.an, "GET", "/alice/priv/releases"); got != 404 {
		t.Errorf("anon private: %d", got)
	}
	if got := e.code(e.an, "GET", "/alice/pub/archive/v1.zip"); got != 200 {
		t.Errorf("anon archive: %d", got)
	}
	// archived: read-only, even for the owner
	if err := e.s.Repos.SetArchived(ctx, e.rp, true); err != nil {
		t.Fatal(err)
	}
	if got := e.alice.mp("/alice/pub/releases", map[string]string{"tag": "v9"}, nil, false, nil).Code; got != 403 {
		t.Errorf("archived create: %d", got)
	}
	if got := e.code(e.carol, "GET", "/alice/pub/releases"); got != 200 {
		t.Errorf("archived list: %d", got)
	}
}

func TestReleaseWebFlow(t *testing.T) {
	e := relSetup(t)
	a := e.alice
	w := a.mp("/alice/pub/releases", map[string]string{"tag": "v1.0", "target": "feature/x", "title": "<script>alert(1)</script>Big",
		"body": "<img src=x onerror=alert(1)>\n\n[x](javascript:alert(2)) **bold**"}, []file{{"app.bin", "application/octet-stream", "BINARY"}, {"notes.html", "text/html", "<script>1</script>"}}, false, nil)
	if w.Code != 303 || w.Header().Get("Location") != "/alice/pub/releases/tag/v1.0" {
		t.Fatalf("create: %d %s %s", w.Code, w.Header().Get("Location"), w.Body)
	}
	// the tag exists and points at feature/x's commit
	if got := e.code(a, "GET", "/alice/pub/archive/v1.0.zip"); got != 200 {
		t.Fatalf("new tag not archivable: %d", got)
	}
	list := a.do("GET", "/alice/pub/releases", nil).Body.String()
	for _, want := range []string{"Latest", "Source code (zip)", "Source code (tar.gz)", "app.bin", "6 B", "/alice/pub/releases/download/v1.0/app.bin", "sha256 ", "<strong>bold</strong>", `Releases <span class="Counter">1</span>`} {
		if !strings.Contains(list, want) {
			t.Errorf("list misses %q", want)
		}
	}
	for _, bad := range []string{"<script>alert", "onerror", "javascript:"} {
		if strings.Contains(list, bad) {
			t.Errorf("unsanitized %q in page", bad)
		}
	}
	if !strings.Contains(list, "&lt;script&gt;alert(1)&lt;/script&gt;Big") {
		t.Error("title not escaped")
	}
	// download: bytes, attachment, nosniff, count
	d := a.do("GET", "/alice/pub/releases/download/v1.0/app.bin", nil)
	if d.Code != 200 || d.Body.String() != "BINARY" || !strings.HasPrefix(d.Header().Get("Content-Disposition"), "attachment") || d.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("download: %d %q %v", d.Code, d.Body, d.Header())
	}
	e.an.do("GET", "/alice/pub/releases/download/v1.0/app.bin", nil)     // anon off: 404, not counted
	e.carol.do("HEAD", "/alice/pub/releases/download/v1.0/app.bin", nil) // HEAD: not counted
	if h := a.do("GET", "/alice/pub/releases/download/v1.0/notes.html", nil); h.Header().Get("Content-Type") != "text/html" || !strings.HasPrefix(h.Header().Get("Content-Disposition"), "attachment") {
		t.Errorf("html asset: %v", h.Header())
	}
	if p := a.do("GET", "/alice/pub/releases/tag/v1.0", nil).Body.String(); !strings.Contains(p, "1 download</span>") {
		t.Errorf("download count: %s", p)
	}
	if got := e.code(a, "GET", "/alice/pub/releases/download/v1.0/missing"); got != 404 {
		t.Errorf("missing asset: %d", got)
	}
	if got := e.code(a, "GET", "/alice/pub/releases/latest"); got != 303 {
		t.Errorf("latest: %d", got)
	}
	// duplicate tag, bad tag
	if w := a.mp("/alice/pub/releases", map[string]string{"tag": "v1.0", "existing": "1"}, nil, false, nil); w.Code != 422 || !strings.Contains(w.Body.String(), "already exists") {
		t.Errorf("duplicate: %d", w.Code)
	}
	if w := a.mp("/alice/pub/releases", map[string]string{"tag": "-bad"}, nil, false, nil); w.Code != 422 {
		t.Errorf("bad tag: %d", w.Code)
	}
	// edit: prerelease drops Latest; notes change
	if w := a.mp("/alice/pub/releases/edit/v1.0", map[string]string{"title": "Big", "body": "new notes", "prerelease": "1"}, nil, false, nil); w.Code != 303 {
		t.Fatalf("edit: %d %s", w.Code, w.Body)
	}
	p := a.do("GET", "/alice/pub/releases/tag/v1.0", nil).Body.String()
	if !strings.Contains(p, "new notes") || !strings.Contains(p, "Pre-release") || strings.Contains(p, ">Latest<") {
		t.Errorf("after edit: %s", p)
	}
	if got := e.code(a, "GET", "/alice/pub/releases/latest"); got != 404 {
		t.Errorf("latest with only a prerelease: %d", got)
	}
	if got := e.code(a, "GET", "/alice/pub/releases/edit/v1.0"); got != 200 {
		t.Errorf("edit form: %d", got)
	}
	// tags page: link to the release, button for writers only
	tags := a.do("GET", "/alice/pub/tags", nil).Body.String()
	if !strings.Contains(tags, "/alice/pub/releases/new") || !strings.Contains(tags, "/alice/pub/releases/tag/v1.0") || !strings.Contains(tags, "releases/new?tag=v1&existing=1") {
		t.Errorf("tags page: %s", tags)
	}
	if strings.Contains(e.carol.do("GET", "/alice/pub/tags", nil).Body.String(), "releases/new") {
		t.Error("reader sees the release button")
	}
	// asset delete then release delete keeps the tag
	var id string
	for _, m := range regexpAssetID.FindAllStringSubmatch(a.do("GET", "/alice/pub/releases/edit/v1.0", nil).Body.String(), -1) {
		id = m[1]
		break
	}
	if w := a.post("/alice/pub/releases/asset-delete/"+id, url.Values{"tag": {"v1.0"}}); w.Code != 303 {
		t.Fatalf("asset delete: %d", w.Code)
	}
	if w := a.post("/alice/pub/releases/delete/v1.0", nil); w.Code != 303 {
		t.Fatalf("delete: %d", w.Code)
	}
	if got := e.code(a, "GET", "/alice/pub/releases/tag/v1.0"); got != 404 {
		t.Errorf("deleted release: %d", got)
	}
	if got := e.code(a, "GET", "/alice/pub/archive/v1.0.zip"); got != 200 {
		t.Errorf("tag removed with the release: %d", got)
	}
	if got := e.code(a, "GET", "/alice/pub/releases/download/v1.0/app.bin"); got != 404 {
		t.Errorf("asset after delete: %d", got)
	}
	if ents, _ := os.ReadDir(filepath.Join(e.s.Opts.DataDir, "releases", itoa(e.rp.ID))); len(ents) != 0 {
		t.Errorf("asset dirs left: %v", ents)
	}
	// delete with the tag checkbox
	a.mp("/alice/pub/releases", map[string]string{"tag": "v1.0", "existing": "1"}, nil, false, nil)
	a.post("/alice/pub/releases/delete/v1.0", url.Values{"delete_tag": {"1"}})
	if got := e.code(a, "GET", "/alice/pub/archive/v1.0.zip"); got != 404 {
		t.Errorf("tag kept after delete_tag: %d", got)
	}
	// CSRF is enforced for cookie sessions
	if w := a.mp("/alice/pub/releases", map[string]string{"tag": "v7"}, nil, true, nil); w.Code != 403 {
		t.Errorf("no csrf: %d", w.Code)
	}
	if w := a.do("POST", "/alice/pub/releases/delete/v1", url.Values{"x": {"1"}}); w.Code != 403 {
		t.Errorf("delete without csrf: %d", w.Code)
	}
}

var regexpAssetID = regexpMust(`asset-delete/([0-9]+)`)

func TestReleaseTokenUpload(t *testing.T) {
	e := relSetup(t)
	e.alice.mp("/alice/priv/releases", map[string]string{"tag": "v1", "existing": "1"}, nil, false, nil)
	basic := func(user, pw string) map[string]string {
		r := httptest.NewRequest("GET", "/", nil)
		r.SetBasicAuth(user, pw)
		return map[string]string{"Authorization": r.Header.Get("Authorization")}
	}
	url := "/alice/priv/releases/tag/v1/assets"
	// curl -u alice:PAT -F file=@x : no cookie, no CSRF token
	w := e.an.mp(url, map[string]string{}, []file{{"x.tar.gz", "application/gzip", "DATA"}}, false, basic("alice", e.pat))
	var got []struct {
		Name, SHA256 string
		Size         int64
	}
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got) != 1 || got[0].Name != "x.tar.gz" || got[0].Size != 4 {
		t.Fatalf("multipart upload: %d %s", w.Code, w.Body)
	}
	// raw body + ?name=
	r := httptest.NewRequest("POST", url+"?name=raw.bin", strings.NewReader("RAWDATA"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded") // curl --data-binary default
	r.SetBasicAuth("alice", e.pat)
	if w := e.an.send(r, nil); w.Code != 201 {
		t.Fatalf("raw upload: %d %s", w.Code, w.Body)
	}
	if d := e.alice.do("GET", "/alice/priv/releases/download/v1/raw.bin", nil); d.Body.String() != "RAWDATA" {
		t.Fatalf("raw content: %q", d.Body)
	}
	// raw without name
	r = httptest.NewRequest("POST", url, strings.NewReader("x"))
	r.SetBasicAuth("alice", e.pat)
	if w := e.an.send(r, nil); w.Code != 422 {
		t.Errorf("raw without name: %d", w.Code)
	}
	// the account password works too
	if w := e.an.mp(url, map[string]string{}, []file{{"pw.txt", "text/plain", "x"}}, false, basic("alice", "password123")); w.Code != 201 {
		t.Errorf("password auth: %d", w.Code)
	}
	// failures: bad token, no auth, reader-only PAT, non-writer account, wrong tag
	if w := e.an.mp(url, map[string]string{}, []file{{"a", "", "x"}}, false, basic("alice", "gpt_nope")); w.Code != 401 || w.Header().Get("WWW-Authenticate") == "" {
		t.Errorf("bad token: %d", w.Code)
	}
	if w := e.an.mp(url, map[string]string{}, []file{{"a", "", "x"}}, false, nil); w.Code != 303 && w.Code != 404 {
		t.Errorf("anonymous: %d", w.Code)
	}
	rd, _ := auth.CreatePAT(context.Background(), e.s.Pool, 1, "ro", []string{"repo:read"})
	if w := e.an.mp(url, map[string]string{}, []file{{"a", "", "x"}}, false, basic("alice", rd)); w.Code != 403 {
		t.Errorf("read-only PAT: %d", w.Code)
	}
	if w := e.an.mp(url, map[string]string{}, []file{{"a", "", "x"}}, false, basic("carol", "password123")); w.Code != 403 {
		t.Errorf("reader account: %d", w.Code)
	}
	if w := e.an.mp(url, map[string]string{}, []file{{"a", "", "x"}}, false, basic("dave", "password123")); w.Code != 404 {
		t.Errorf("stranger on private repo: %d", w.Code)
	}
	if w := e.an.mp("/alice/priv/releases/tag/nope/assets", map[string]string{}, []file{{"a", "", "x"}}, false, basic("alice", e.pat)); w.Code != 404 {
		t.Errorf("unknown tag: %d", w.Code)
	}
	// duplicate name
	if w := e.an.mp(url, map[string]string{}, []file{{"pw.txt", "", "x"}}, false, basic("alice", e.pat)); w.Code != 422 {
		t.Errorf("duplicate: %d", w.Code)
	}
	// a cookie session still needs CSRF even on the asset endpoint, and works with it
	if w := e.alice.mp(url, map[string]string{}, []file{{"c.txt", "", "x"}}, true, nil); w.Code != 403 {
		t.Errorf("cookie without csrf: %d", w.Code)
	}
	if w := e.alice.mp(url, map[string]string{}, []file{{"c.txt", "", "x"}}, false, nil); w.Code != 303 {
		t.Errorf("cookie with csrf: %d", w.Code)
	}
	// Basic auth does not authenticate any other path
	r = httptest.NewRequest("GET", "/alice/priv/releases", nil)
	r.SetBasicAuth("alice", e.pat)
	if w := e.an.send(r, nil); w.Code != 404 {
		t.Errorf("basic auth on a page: %d", w.Code)
	}
}

func TestReleaseFilenames(t *testing.T) {
	e := relSetup(t)
	e.alice.mp("/alice/pub/releases", map[string]string{"tag": "v1", "existing": "1"}, nil, false, nil)
	up := func(name string) string {
		w := e.alice.mp("/alice/pub/releases/tag/v1/assets", map[string]string{}, []file{{name, "text/plain", "x"}}, false, nil)
		if w.Code != 303 {
			t.Fatalf("upload %q: %d", name, w.Code)
		}
		return ""
	}
	for _, n := range []string{"../../etc/passwd", "a\"b.txt", "evil\r\nSet-Cookie: x=1.txt", `c:\win\dir\f.exe`, "<b>x</b>.txt", "ünï.txt"} {
		up(n)
	}
	rel, _ := e.s.Releases.Get(context.Background(), e.rp.ID, "v1")
	names := map[string]bool{}
	for _, a := range rel.Assets {
		names[a.Name] = true
		d := e.alice.do("GET", "/alice/pub/releases/download/v1/"+url.PathEscape(a.Name), nil)
		cd := d.Header().Get("Content-Disposition")
		if d.Code != 200 || strings.ContainsAny(cd, "\r\n") || !strings.HasPrefix(cd, "attachment") || strings.Count(cd, `"`)%2 != 0 || strings.Contains(cd, "/") {
			t.Errorf("asset %q: %d %q", a.Name, d.Code, cd)
		}
	}
	for _, want := range []string{"passwd", "ab.txt", "f.exe", "b>.txt", "ünï.txt"} {
		if !names[want] {
			t.Errorf("no asset %q in %v", want, names)
		}
	}
	if p := e.alice.do("GET", "/alice/pub/releases", nil).Body.String(); strings.Contains(p, "<b>") {
		t.Error("asset name not escaped")
	}
	if a := attachment("a\"b\\c/d\r\ne.txt"); strings.ContainsAny(a, "\r\n\\/\"") {
		t.Errorf("attachment(): %q", a)
	}
}

func TestReleaseSizeCap(t *testing.T) {
	e := relSetup(t)
	e.s.Releases.MaxAsset = 10
	e.alice.mp("/alice/pub/releases", map[string]string{"tag": "v1", "existing": "1"}, nil, false, nil)
	w := e.an.mp("/alice/pub/releases/tag/v1/assets", map[string]string{}, []file{{"big", "", strings.Repeat("x", 11)}}, false,
		map[string]string{"Authorization": "Basic " + basicB64("alice", e.pat)})
	if w.Code != 422 || !strings.Contains(w.Body.String(), "larger") {
		t.Errorf("cap: %d %s", w.Code, w.Body)
	}
}

func TestArchives(t *testing.T) {
	e := relSetup(t)
	get := func(c *client, p string) *httptest.ResponseRecorder { return c.do("GET", p, nil) }
	z := get(e.carol, "/alice/priv/archive/v1.zip")
	if z.Code != 200 || z.Header().Get("Content-Type") != "application/zip" || z.Header().Get("Content-Disposition") != `attachment; filename=priv-v1.zip` {
		t.Fatalf("zip: %d %v", z.Code, z.Header())
	}
	zr, err := zip.NewReader(bytes.NewReader(z.Body.Bytes()), int64(z.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
		if f.Name == "priv-v1/a.txt" {
			rc, _ := f.Open()
			if b, _ := io.ReadAll(rc); string(b) != "hello\n" {
				t.Errorf("a.txt = %q", b)
			}
			rc.Close()
		}
	}
	if !strings.Contains(strings.Join(names, ","), "priv-v1/sub/b.txt") {
		t.Errorf("zip entries: %v", names)
	}
	// tar.gz of a branch with a slash
	g := get(e.carol, "/alice/priv/archive/feature/x.tar.gz")
	if g.Code != 200 || g.Header().Get("Content-Type") != "application/gzip" || !strings.Contains(g.Header().Get("Content-Disposition"), "priv-feature-x.tar.gz") {
		t.Fatalf("tgz: %d %v", g.Code, g.Header())
	}
	gz, err := gzip.NewReader(g.Body)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	found := false
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		if h.Name == "priv-feature-x/sub/b.txt" {
			found = true
		}
	}
	if !found {
		t.Error("tar.gz misses priv-feature-x/sub/b.txt")
	}
	// permissions: stranger and anonymous on the private repo
	for _, c := range []*client{e.dave, e.an} {
		if got := get(c, "/alice/priv/archive/v1.zip").Code; got != 404 {
			t.Errorf("private archive: %d", got)
		}
	}
	// ref validation
	for _, p := range []string{"/archive/--output=x.zip", "/archive/-x.zip", "/archive/a..b.zip", "/archive/nope.zip", "/archive/v1", "/archive/v1.tar", "/archive/.zip", "/archive/v1%0a.zip", "/archive/v1:x.zip", "/archive/main%5E%7Btree%7D.zip"} {
		if got := get(e.alice, "/alice/pub"+p).Code; got != 404 {
			t.Errorf("%s: %d", p, got)
		}
	}
	// the Code dropdown offers the zip
	if p := get(e.alice, "/alice/pub").Body.String(); !strings.Contains(p, `href="/alice/pub/archive/main.zip"`) {
		t.Error("no Download ZIP link on the repo home")
	}
}

func TestReleaseTabCountedNotInTabForDrafts(t *testing.T) {
	e := relSetup(t)
	e.alice.mp("/alice/pub/releases", map[string]string{"tag": "v1", "existing": "1", "draft": "1"}, nil, false, nil)
	if p := e.alice.do("GET", "/alice/pub", nil).Body.String(); !strings.Contains(p, `Releases <span class="Counter">0</span>`) {
		t.Error("draft counted in the tab")
	}
}

var fnEsc = strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\r", "%0D", "\n", "%0A")

var regexpMust = regexp.MustCompile

func basicB64(u, p string) string { return base64.StdEncoding.EncodeToString([]byte(u + ":" + p)) }
