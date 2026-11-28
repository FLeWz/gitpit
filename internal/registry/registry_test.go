package registry_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gitpit/internal/auth"
	"gitpit/internal/ci"
	"gitpit/internal/db"
	"gitpit/internal/registry"
	"gitpit/internal/repo"
	"gitpit/internal/settings"
	"gitpit/internal/user"
)

type env struct {
	t     *testing.T
	ctx   context.Context
	store *repo.Store
	reg   *registry.Server
	srv   *httptest.Server
	users map[string]*user.User
	pats  map[string]string // "<name>/<scope>" -> token
}

const pw = "correct horse battery"

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := db.TestPool(t)
	store := &repo.Store{DB: pool, Root: t.TempDir()}
	reg := registry.New(store)
	reg.JobToken = func(ctx context.Context, tok string) (int64, bool, error) {
		id, untrusted, err := ci.JobTokenInfo(ctx, pool, tok)
		if err == ci.ErrBadToken {
			err = registry.ErrBadToken
		}
		return id, untrusted, err
	}
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)
	return &env{t: t, ctx: context.Background(), store: store, reg: reg, srv: srv, users: map[string]*user.User{}, pats: map[string]string{}}
}

func (e *env) user(name string) *user.User {
	h, _ := auth.HashPassword(pw)
	u, err := user.Create(e.ctx, e.store.DB, name, "", "user", h)
	if err != nil {
		e.t.Fatal(err)
	}
	e.users[name] = u
	return u
}

func (e *env) repo(owner, name, vis string) *repo.Repo {
	r, err := e.store.Create(e.ctx, e.users[owner], name, repo.CreateOpts{Visibility: vis})
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) pat(name string, scopes ...string) string {
	tok, err := auth.CreatePAT(e.ctx, e.store.DB, e.users[name].ID, "t", scopes)
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

func (e *env) anonRead(on bool) {
	s, _ := settings.Get(e.ctx, e.store.DB)
	s.AllowAnonymousRead = on
	if err := settings.Save(e.ctx, e.store.DB, s); err != nil {
		e.t.Fatal(err)
	}
}

type cred struct{ user, pass string }

func (e *env) do(c *cred, method, path string, body []byte, hdr ...string) (*http.Response, []byte) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rd)
	if c != nil {
		req.SetBasicAuth(c.user, c.pass)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func dg(b []byte) string { h := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(h[:]) }

// errCode extracts the first error code of a registry error body.
func errCode(b []byte) string {
	var v struct{ Errors []struct{ Code string } }
	json.Unmarshal(b, &v)
	if len(v.Errors) == 0 {
		return ""
	}
	return v.Errors[0].Code
}

func (e *env) expect(c *cred, method, path string, body []byte, status int, code string, hdr ...string) *http.Response {
	e.t.Helper()
	resp, b := e.do(c, method, path, body, hdr...)
	if resp.StatusCode != status || (code != "" && errCode(b) != code) {
		e.t.Fatalf("%s %s as %v = %d %s (%s), want %d %s", method, path, c, resp.StatusCode, errCode(b), b, status, code)
	}
	return resp
}

// push uploads one config + one layer blob (monolithic and session style) and tags a manifest.
func (e *env) push(c *cred, name, tag string, layer []byte) (manifest []byte, digest string) {
	e.t.Helper()
	cfg := []byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`)
	e.expect(c, "POST", "/v2/"+name+"/blobs/uploads/?digest="+dg(cfg), cfg, 201, "")
	resp := e.expect(c, "POST", "/v2/"+name+"/blobs/uploads/", nil, 202, "")
	loc := resp.Header.Get("Location")
	e.expect(c, "PUT", loc+"?digest="+dg(layer), layer, 201, "")
	manifest = []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.docker.container.image.v1+json","size":%d,"digest":%q},"layers":[{"mediaType":"application/vnd.docker.image.rootfs.diff.tar.gzip","size":%d,"digest":%q}]}`,
		registry.MediaDockerManifest, len(cfg), dg(cfg), len(layer), dg(layer)))
	r := e.expect(c, "PUT", "/v2/"+name+"/manifests/"+tag, manifest, 201, "", "Content-Type", registry.MediaDockerManifest)
	return manifest, r.Header.Get("Docker-Content-Digest")
}

func TestParseName(t *testing.T) {
	for _, tc := range []struct {
		in, owner, repo, img string
		ok                   bool
	}{
		{"alice/app", "alice", "app", "", true},
		{"Alice/App", "alice", "app", "", true},
		{"alice/app/web", "alice", "app", "web", true},
		{"alice/app/a/b.c/d__e", "alice", "app", "a/b.c/d__e", true},
		{"alice", "", "", "", false},
		{"alice/", "", "", "", false},
		{"alice/app/", "", "", "", false},
		{"alice/-app", "", "", "", false},
		{"alice/app-", "", "", "", false},
		{"alice/a..b", "", "", "", false},
		{"alice/app//x", "", "", "", false},
		{"alice/app/x y", "", "", "", false},
		{"alice/app/../x", "", "", "", false},
		{"alice/" + strings.Repeat("a", 260), "", "", "", false},
	} {
		o, r, i, ok := registry.ParseName(tc.in)
		if ok != tc.ok || o != tc.owner || r != tc.repo || i != tc.img {
			t.Errorf("ParseName(%q) = %q %q %q %v", tc.in, o, r, i, ok)
		}
	}
}

// The exact request sequence docker uses, plus the edge cases of the spec.
func TestDockerSequence(t *testing.T) {
	e := newEnv(t)
	e.user("alice")
	e.repo("alice", "app", "private")
	c := &cred{"alice", pw}

	resp := e.expect(nil, "GET", "/v2/", nil, 401, "UNAUTHORIZED")
	if resp.Header.Get("WWW-Authenticate") != `Basic realm="Gitpit registry"` || resp.Header.Get("Docker-Distribution-API-Version") != "registry/2.0" {
		t.Fatalf("challenge headers: %v", resp.Header)
	}
	e.expect(&cred{"alice", "wrong-password"}, "GET", "/v2/", nil, 401, "UNAUTHORIZED")
	e.expect(c, "GET", "/v2/", nil, 200, "")

	layer := bytes.Repeat([]byte("0123456789"), 1000)
	cfg := []byte(`{"architecture":"arm64","os":"linux"}`)
	e.expect(c, "HEAD", "/v2/alice/app/blobs/"+dg(layer), nil, 404, "")
	// chunked upload with Content-Range, status in between
	resp = e.expect(c, "POST", "/v2/Alice/App/blobs/uploads/", nil, 202, "")
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/v2/Alice/App/blobs/uploads/") || resp.Header.Get("Docker-Upload-UUID") == "" {
		t.Fatalf("location %q", loc)
	}
	resp = e.expect(c, "PATCH", loc, layer[:4000], 202, "", "Content-Range", "0-3999", "Content-Type", "application/octet-stream")
	if resp.Header.Get("Range") != "0-3999" {
		t.Fatalf("range %q", resp.Header.Get("Range"))
	}
	e.expect(c, "PATCH", loc, layer[5000:], 416, "BLOB_UPLOAD_INVALID", "Content-Range", "5000-9999") // gap
	resp = e.expect(c, "GET", loc, nil, 204, "")
	if resp.Header.Get("Range") != "0-3999" {
		t.Fatalf("status range %q", resp.Header.Get("Range"))
	}
	e.expect(c, "PATCH", loc, layer[4000:], 202, "", "Content-Range", "4000-9999")
	e.expect(c, "PUT", loc+"?digest="+dg([]byte("other")), nil, 400, "DIGEST_INVALID") // verified, upload dropped
	e.expect(c, "PUT", loc+"?digest="+dg(layer), nil, 404, "BLOB_UPLOAD_UNKNOWN")

	resp = e.expect(c, "POST", "/v2/alice/app/blobs/uploads/", nil, 202, "")
	loc = resp.Header.Get("Location")
	e.expect(c, "PATCH", loc, layer, 202, "")
	resp = e.expect(c, "PUT", loc+"?digest="+dg(layer), nil, 201, "")
	if resp.Header.Get("Docker-Content-Digest") != dg(layer) || resp.Header.Get("Location") != "/v2/alice/app/blobs/"+dg(layer) {
		t.Fatalf("finish headers %v", resp.Header)
	}
	e.expect(c, "POST", "/v2/alice/app/blobs/uploads/?digest="+dg(cfg), cfg, 201, "")
	e.expect(c, "POST", "/v2/alice/app/blobs/uploads/?digest="+dg(layer), cfg, 400, "DIGEST_INVALID")

	resp = e.expect(c, "HEAD", "/v2/alice/app/blobs/"+dg(layer), nil, 200, "")
	if resp.Header.Get("Content-Length") != "10000" || resp.Header.Get("Docker-Content-Digest") != dg(layer) {
		t.Fatalf("head blob %v", resp.Header)
	}
	// Range read
	r2, body := e.do(c, "GET", "/v2/alice/app/blobs/"+dg(layer), nil, "Range", "bytes=2-5")
	if r2.StatusCode != 206 || string(body) != "2345" || r2.Header.Get("Content-Range") != "bytes 2-5/10000" {
		t.Fatalf("range read %d %q %v", r2.StatusCode, body, r2.Header)
	}
	_, body = e.do(c, "GET", "/v2/alice/app/blobs/"+dg(layer), nil)
	if !bytes.Equal(body, layer) {
		t.Fatal("full read differs")
	}
	e.expect(c, "GET", "/v2/alice/app/blobs/sha256:xyz", nil, 400, "DIGEST_INVALID")

	// manifests: missing blob, bad json, wrong media type, digest mismatch, then ok
	m := func(cfgD string) []byte {
		return []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"size":%d,"digest":%q},"layers":[{"size":10000,"digest":%q}]}`,
			registry.MediaDockerManifest, len(cfg), cfgD, dg(layer)))
	}
	ct := []string{"Content-Type", registry.MediaDockerManifest}
	e.expect(c, "PUT", "/v2/alice/app/manifests/v1", m(dg([]byte("nope"))), 400, "MANIFEST_BLOB_UNKNOWN", ct...)
	e.expect(c, "PUT", "/v2/alice/app/manifests/v1", []byte("{not json"), 400, "MANIFEST_INVALID", ct...)
	e.expect(c, "PUT", "/v2/alice/app/manifests/v1", m(dg(cfg)), 400, "MANIFEST_INVALID", "Content-Type", "text/plain")
	e.expect(c, "PUT", "/v2/alice/app/manifests/bad%20tag", m(dg(cfg)), 400, "TAG_INVALID", ct...)
	e.expect(c, "PUT", "/v2/alice/app/manifests/"+dg([]byte("x")), m(dg(cfg)), 400, "DIGEST_INVALID", ct...)
	man := m(dg(cfg))
	resp = e.expect(c, "PUT", "/v2/alice/app/manifests/v1", man, 201, "", ct...)
	mdg := resp.Header.Get("Docker-Content-Digest")
	if mdg != dg(man) {
		t.Fatalf("manifest digest %s", mdg)
	}
	for _, ref := range []string{"v1", mdg} {
		r3, b3 := e.do(c, "GET", "/v2/alice/app/manifests/"+ref, nil)
		if r3.StatusCode != 200 || !bytes.Equal(b3, man) || r3.Header.Get("Content-Type") != registry.MediaDockerManifest || r3.Header.Get("Docker-Content-Digest") != mdg {
			t.Fatalf("get manifest %s: %d %v", ref, r3.StatusCode, r3.Header)
		}
	}
	e.expect(c, "HEAD", "/v2/alice/app/manifests/v1", nil, 200, "")
	e.expect(c, "GET", "/v2/alice/app/manifests/nope", nil, 404, "MANIFEST_UNKNOWN")

	// tags + pagination; sub-path images are separate
	for _, tg := range []string{"v2", "v3", "v10"} {
		e.expect(c, "PUT", "/v2/alice/app/manifests/"+tg, man, 201, "", ct...)
	}
	e.expect(c, "PUT", "/v2/alice/app/web/manifests/only", man, 201, "", ct...)
	e.expect(c, "GET", "/v2/alice/app/web/tags/list", nil, 200, "")
	e.expect(c, "GET", "/v2/alice/app/manifests/only", nil, 404, "MANIFEST_UNKNOWN") // tags are per image path
}

func TestTagListAndDelete(t *testing.T) {
	e := newEnv(t)
	e.user("alice")
	e.repo("alice", "app", "private")
	c := &cred{"alice", pw}
	man, mdg := e.push(c, "alice/app", "v1", []byte("layer"))
	ct := []string{"Content-Type", registry.MediaDockerManifest}
	for _, tg := range []string{"v2", "v3", "v10"} {
		e.expect(c, "PUT", "/v2/alice/app/manifests/"+tg, man, 201, "", ct...)
	}
	e.expect(c, "PUT", "/v2/alice/app/manifests/latest", man, 201, "", ct...)
	list := func(q string) (tags []string, link string) {
		r, b := e.do(c, "GET", "/v2/alice/app/tags/list"+q, nil)
		var v struct {
			Name string
			Tags []string
		}
		if r.StatusCode != 200 || json.Unmarshal(b, &v) != nil || v.Name != "alice/app" {
			t.Fatalf("tags%s: %d %s", q, r.StatusCode, b)
		}
		return v.Tags, r.Header.Get("Link")
	}
	if got, link := list(""); strings.Join(got, ",") != "latest,v1,v10,v2,v3" || link != "" {
		t.Fatalf("all tags %v %q", got, link)
	}
	got, link := list("?n=2")
	if strings.Join(got, ",") != "latest,v1" || !strings.Contains(link, "last=v1") || !strings.Contains(link, `rel="next"`) {
		t.Fatalf("page 1 %v %q", got, link)
	}
	if got, link := list("?n=2&last=v1"); strings.Join(got, ",") != "v10,v2" || !strings.Contains(link, "last=v2") {
		t.Fatalf("page 2 %v %q", got, link)
	}
	if got, link := list("?n=2&last=v2"); strings.Join(got, ",") != "v3" || link != "" {
		t.Fatalf("page 3 %v %q", got, link)
	}
	e.expect(c, "GET", "/v2/alice/app/tags/list?n=x", nil, 400, "PAGINATION_NUMBER_INVALID")
	e.expect(c, "GET", "/v2/alice/nope/tags/list", nil, 404, "NAME_UNKNOWN")

	// delete by tag keeps the manifest, by digest removes it and its tags
	e.expect(c, "DELETE", "/v2/alice/app/manifests/v3", nil, 202, "")
	e.expect(c, "GET", "/v2/alice/app/manifests/v3", nil, 404, "MANIFEST_UNKNOWN")
	e.expect(c, "GET", "/v2/alice/app/manifests/"+mdg, nil, 200, "")
	e.expect(c, "DELETE", "/v2/alice/app/manifests/"+mdg, nil, 202, "")
	if got, _ := list(""); len(got) != 0 {
		t.Fatalf("tags after delete: %v", got)
	}
	e.expect(c, "DELETE", "/v2/alice/app/manifests/"+mdg, nil, 404, "MANIFEST_UNKNOWN")

	// catalog
	e.push(c, "alice/app/web/api", "x", []byte("layer2"))
	r, b := e.do(c, "GET", "/v2/_catalog", nil)
	if r.StatusCode != 200 || !strings.Contains(string(b), `"alice/app/web/api"`) {
		t.Fatalf("catalog %d %s", r.StatusCode, b)
	}
	e.expect(nil, "GET", "/v2/_catalog", nil, 401, "UNAUTHORIZED")
}

// Permission matrix through the HTTP API (all decisions go through repo.Can).
func TestPermissionMatrix(t *testing.T) {
	e := newEnv(t)
	for _, n := range []string{"owner", "writer", "reader", "stranger"} {
		e.user(n)
	}
	pub := e.repo("owner", "pub", "public")
	priv := e.repo("owner", "priv", "private")
	for _, r := range []*repo.Repo{pub, priv} {
		e.store.SetCollaborator(e.ctx, r, "writer", "write")
		e.store.SetCollaborator(e.ctx, r, "reader", "read")
	}
	owner := &cred{"owner", pw}
	e.push(owner, "owner/pub", "v1", []byte("pub-layer"))
	e.push(owner, "owner/priv", "v1", []byte("priv-layer"))
	man, _ := e.push(owner, "owner/pub", "v2", []byte("pub-layer"))

	type row struct {
		who               *cred
		pubPull, privPull int // manifest GET status
		pubPush, privPush int // upload POST status
		pubCode, privCode string
		pubPut            int // manifest PUT status
	}
	writer, reader, stranger := &cred{"writer", pw}, &cred{"reader", pw}, &cred{"stranger", pw}
	anon := (*cred)(nil)
	for _, anonOn := range []bool{false, true} {
		e.anonRead(anonOn)
		wantAnonPub := 401
		if anonOn {
			wantAnonPub = 200
		}
		rows := []row{
			{owner, 200, 200, 202, 202, "", "", 201},
			{writer, 200, 200, 202, 202, "", "", 201},
			{reader, 200, 200, 403, 403, "DENIED", "DENIED", 403},
			{stranger, 200, 404, 403, 404, "DENIED", "NAME_UNKNOWN", 403},
			{anon, wantAnonPub, 401, 401, 401, "", "", 401},
		}
		for _, r := range rows {
			e.expect(r.who, "GET", "/v2/owner/pub/manifests/v1", nil, r.pubPull, "")
			e.expect(r.who, "GET", "/v2/owner/priv/manifests/v1", nil, r.privPull, "")
			e.expect(r.who, "POST", "/v2/owner/pub/blobs/uploads/", nil, r.pubPush, r.pubCode)
			e.expect(r.who, "POST", "/v2/owner/priv/blobs/uploads/", nil, r.privPush, r.privCode)
			e.expect(r.who, "PUT", "/v2/owner/pub/manifests/new", man, r.pubPut, "", registryCT()...)
		}
	}
	// unknown repo: authenticated -> 404, anonymous -> 401 (no existence leak)
	e.expect(stranger, "GET", "/v2/owner/ghost/manifests/v1", nil, 404, "NAME_UNKNOWN")
	e.expect(anon, "GET", "/v2/owner/ghost/manifests/v1", nil, 401, "")
	e.expect(stranger, "GET", "/v2/ghost/ghost/manifests/v1", nil, 404, "NAME_UNKNOWN")
	e.expect(owner, "GET", "/v2/Owner/PRIV/manifests/v1", nil, 200, "") // names map case-insensitively
	// reader cannot delete
	e.expect(reader, "DELETE", "/v2/owner/pub/manifests/v1", nil, 403, "DENIED")
	// catalog shows what the viewer can read
	catalog := func(c *cred) string { _, b := e.do(c, "GET", "/v2/_catalog", nil); return string(b) }
	if s := catalog(stranger); !strings.Contains(s, "owner/pub") || strings.Contains(s, "owner/priv") {
		t.Fatalf("stranger catalog %s", s)
	}
	if s := catalog(reader); !strings.Contains(s, "owner/priv") {
		t.Fatalf("reader catalog %s", s)
	}

	// PAT scopes
	rd, wr := &cred{"reader", e.pat("reader", "repo:read")}, &cred{"owner", e.pat("owner", "repo:write")}
	ro := &cred{"owner", e.pat("owner", "repo:read")}
	e.expect(ro, "GET", "/v2/owner/priv/manifests/v1", nil, 200, "")
	e.expect(ro, "POST", "/v2/owner/priv/blobs/uploads/", nil, 403, "DENIED") // read-only token cannot push
	e.expect(wr, "POST", "/v2/owner/priv/blobs/uploads/", nil, 202, "")
	e.expect(wr, "GET", "/v2/owner/priv/manifests/v1", nil, 200, "") // write implies pull
	e.expect(rd, "GET", "/v2/owner/priv/manifests/v1", nil, 200, "")
	e.expect(&cred{"owner", "gpt_bogus"}, "GET", "/v2/", nil, 401, "")
	e.expect(&cred{"stranger", wr.pass}, "GET", "/v2/", nil, 401, "") // PAT of another user

	// archived: pull ok, push denied
	if err := e.store.SetArchived(e.ctx, pub, true); err != nil {
		t.Fatal(err)
	}
	e.expect(owner, "GET", "/v2/owner/pub/manifests/v1", nil, 200, "")
	e.expect(owner, "POST", "/v2/owner/pub/blobs/uploads/", nil, 403, "DENIED")
	e.expect(owner, "DELETE", "/v2/owner/pub/manifests/v1", nil, 403, "DENIED")
}

func registryCT() []string { return []string{"Content-Type", registry.MediaDockerManifest} }

// A blob is only readable through a repo it is linked to; mounting needs read access to the source.
func TestCrossRepoBlobs(t *testing.T) {
	e := newEnv(t)
	e.user("alice")
	e.user("bob")
	e.repo("alice", "secret", "private")
	e.repo("bob", "mine", "private")
	e.repo("alice", "open", "public")
	a, b := &cred{"alice", pw}, &cred{"bob", pw}
	secret := []byte("top secret layer bytes")
	e.push(a, "alice/secret", "v1", secret)

	// bob guesses the digest: unknown in his repo, and alice's repo is invisible to him
	e.expect(b, "GET", "/v2/bob/mine/blobs/"+dg(secret), nil, 404, "BLOB_UNKNOWN")
	e.expect(b, "HEAD", "/v2/bob/mine/blobs/"+dg(secret), nil, 404, "")
	e.expect(b, "GET", "/v2/alice/secret/blobs/"+dg(secret), nil, 404, "NAME_UNKNOWN")
	// and cannot reference it in a manifest
	cfg := []byte("{}")
	e.expect(b, "POST", "/v2/bob/mine/blobs/uploads/?digest="+dg(cfg), cfg, 201, "")
	man := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"size":2,"digest":%q},"layers":[{"size":%d,"digest":%q}]}`, registry.MediaDockerManifest, dg(cfg), len(secret), dg(secret)))
	e.expect(b, "PUT", "/v2/bob/mine/manifests/steal", man, 400, "MANIFEST_BLOB_UNKNOWN", registryCT()...)
	// mount from a repo bob cannot read: silently becomes a normal upload session
	r := e.expect(b, "POST", "/v2/bob/mine/blobs/uploads/?mount="+dg(secret)+"&from=alice/secret", nil, 202, "")
	if r.Header.Get("Docker-Upload-UUID") == "" {
		t.Fatal("expected an upload session")
	}
	e.expect(b, "HEAD", "/v2/bob/mine/blobs/"+dg(secret), nil, 404, "")
	// uploads sessions are bound to their repo
	loc := r.Header.Get("Location")
	e.expect(a, "PATCH", strings.Replace(loc, "/bob/mine/", "/alice/secret/", 1), []byte("x"), 404, "BLOB_UPLOAD_UNKNOWN")

	// mount from a readable repo works (alice's public repo, bob has read access)
	pubLayer := []byte("public layer")
	e.push(a, "alice/open", "v1", pubLayer)
	e.expect(b, "POST", "/v2/bob/mine/blobs/uploads/?mount="+dg(pubLayer)+"&from=alice/open", nil, 201, "")
	e.expect(b, "GET", "/v2/bob/mine/blobs/"+dg(pubLayer), nil, 200, "")
	// re-uploading known bytes still has to prove the content (digest verified) before linking
	e.expect(b, "POST", "/v2/bob/mine/blobs/uploads/?digest="+dg(secret), []byte("not the secret"), 400, "DIGEST_INVALID")
	e.expect(b, "HEAD", "/v2/bob/mine/blobs/"+dg(secret), nil, 404, "")
	// whoever really has the bytes may link them (dedup on disk)
	e.expect(b, "POST", "/v2/bob/mine/blobs/uploads/?digest="+dg(secret), secret, 201, "")
	e.expect(b, "GET", "/v2/bob/mine/blobs/"+dg(secret), nil, 200, "")
	// deleting in bob's repo does not touch alice's
	e.expect(b, "DELETE", "/v2/bob/mine/blobs/"+dg(secret), nil, 202, "")
	e.expect(a, "GET", "/v2/alice/secret/blobs/"+dg(secret), nil, 200, "")
}

func TestQuotaAndGC(t *testing.T) {
	e := newEnv(t)
	e.user("alice")
	rp := e.repo("alice", "app", "private")
	c := &cred{"alice", pw}
	s, _ := settings.Get(e.ctx, e.store.DB)
	s.RegistryQuotaMB = 1
	settings.Save(e.ctx, e.store.DB, s)

	e.push(c, "alice/app", "small", bytes.Repeat([]byte("a"), 100<<10))
	big := bytes.Repeat([]byte("b"), 1<<20)
	e.expect(c, "POST", "/v2/alice/app/blobs/uploads/?digest="+dg(big), big, 403, "DENIED")
	resp := e.expect(c, "POST", "/v2/alice/app/blobs/uploads/", nil, 202, "")
	e.expect(c, "PATCH", resp.Header.Get("Location"), big, 403, "DENIED") // rejected while streaming
	e.expect(c, "GET", resp.Header.Get("Location"), nil, 404, "BLOB_UPLOAD_UNKNOWN")
	s.RegistryQuotaMB = 0
	settings.Save(e.ctx, e.store.DB, s)
	e.push(c, "alice/app", "big", big)

	// GC keeps referenced blobs, drops unreferenced ones after the grace period, and stale uploads
	old := func() {
		e.store.DB.Exec(e.ctx, `UPDATE registry_blobs SET created_at=now()-interval '2 hours'`)
		e.store.DB.Exec(e.ctx, `UPDATE registry_repo_blobs SET created_at=now()-interval '2 hours'`)
	}
	orphan := []byte("orphan blob")
	e.expect(c, "POST", "/v2/alice/app/blobs/uploads/?digest="+dg(orphan), orphan, 201, "")
	stale := e.expect(c, "POST", "/v2/alice/app/blobs/uploads/", nil, 202, "").Header.Get("Docker-Upload-UUID")
	e.store.DB.Exec(e.ctx, `UPDATE registry_uploads SET started_at=now()-interval '25 hours' WHERE uuid=$1`, stale)
	fresh := e.expect(c, "POST", "/v2/alice/app/blobs/uploads/", nil, 202, "").Header.Get("Docker-Upload-UUID")
	e.reg.GC(e.ctx) // everything is younger than 1 h: nothing blob-related goes
	if _, err := os.Stat(blobFile(e, orphan)); err != nil {
		t.Fatal("fresh orphan removed within the grace period")
	}
	old()
	e.reg.GC(e.ctx)
	if _, err := os.Stat(blobFile(e, orphan)); err == nil {
		t.Fatal("old unreferenced blob kept")
	}
	e.expect(c, "HEAD", "/v2/alice/app/blobs/"+dg(orphan), nil, 404, "")
	e.expect(c, "HEAD", "/v2/alice/app/blobs/"+dg(big), nil, 200, "") // referenced by the "big" manifest
	if _, err := os.Stat(blobFile(e, big)); err != nil {
		t.Fatal("referenced blob removed")
	}
	e.expect(c, "GET", "/v2/alice/app/blobs/uploads/"+stale, nil, 404, "BLOB_UPLOAD_UNKNOWN")
	e.expect(c, "GET", "/v2/alice/app/blobs/uploads/"+fresh, nil, 204, "")
	// delete the manifests: the layers go too, but only once their repo link is past the grace period
	e.store.DB.Exec(e.ctx, `DELETE FROM registry_manifests WHERE repo_id=$1`, rp.ID)
	e.store.DB.Exec(e.ctx, `UPDATE registry_repo_blobs SET created_at=now()`)
	e.reg.GC(e.ctx)
	if _, err := os.Stat(blobFile(e, big)); err != nil {
		t.Fatal("blob removed before its link aged past the grace period")
	}
	old()
	e.reg.GC(e.ctx)
	if _, err := os.Stat(blobFile(e, big)); err == nil {
		t.Fatal("unreferenced layer kept after GC")
	}
}

func blobFile(e *env, b []byte) string {
	h := strings.TrimPrefix(dg(b), "sha256:")
	return filepath.Join(e.store.Root, "registry", "blobs", "sha256", h[:2], h)
}

// runningJob returns a CI job token of a pipeline of repo r (git push of a CI file included).
func runningJob(t *testing.T, e *env, owner *user.User, r *repo.Repo, untrusted bool) (token string, finish func()) {
	t.Helper()
	work := t.TempDir()
	os.WriteFile(work+"/"+ci.ConfigFile, []byte("j: {script: [x]}\n"), 0o644)
	run := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", work, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	run("add", "-A")
	run("commit", "-q", "-m", "c")
	run("push", "-q", e.store.Dir(r), "HEAD:refs/heads/main")
	sha := run("rev-parse", "HEAD")
	st := ci.NewStore(e.store.DB, e.store, "s", "http://reg.test")
	reg, _, _ := st.NewRegistrationToken(e.ctx, nil)
	rt, err := st.Register(e.ctx, reg, "r", nil, []string{"docker"}, "")
	if err != nil {
		t.Fatal(err)
	}
	rn, _ := st.AuthRunner(e.ctx, rt)
	if _, err := st.CreatePipeline(e.ctx, r, "refs/heads/main", sha, "push", nil, owner); err != nil {
		t.Fatal(err)
	}
	if untrusted {
		e.store.DB.Exec(e.ctx, `UPDATE pipelines SET untrusted=true`)
	}
	c, err := st.Claim(e.ctx, rn)
	if err != nil || c == nil {
		t.Fatalf("claim %v %v", c, err)
	}
	return c.Token, func() { st.ReportStatus(e.ctx, rn.ID, c.Job.ID, ci.Success, nil) }
}

func TestJobToken(t *testing.T) {
	e := newEnv(t)
	alice := e.user("alice")
	mine := e.repo("alice", "mine", "private")
	e.repo("alice", "other", "private")
	tok, finish := runningJob(t, e, alice, mine, false)
	j := &cred{registry.CIUser, tok}
	e.expect(j, "GET", "/v2/", nil, 200, "")
	e.push(j, "alice/mine", "ci", []byte("built in ci")) // push own repo
	e.expect(j, "GET", "/v2/alice/mine/manifests/ci", nil, 200, "")
	e.push(j, "alice/mine/sub/img", "ci", []byte("built in ci 2"))
	// other repos of the same owner: not visible at all
	e.expect(j, "GET", "/v2/alice/other/manifests/ci", nil, 404, "NAME_UNKNOWN")
	e.expect(j, "POST", "/v2/alice/other/blobs/uploads/", nil, 404, "NAME_UNKNOWN")
	e.expect(&cred{registry.CIUser, "gpj_wrong"}, "GET", "/v2/", nil, 401, "")
	if s := func() string { _, b := e.do(j, "GET", "/v2/_catalog", nil); return string(b) }(); strings.Contains(s, "other") || !strings.Contains(s, "alice/mine") {
		t.Fatalf("job catalog %s", s)
	}
	finish() // token dies with the job
	e.expect(j, "GET", "/v2/", nil, 401, "")
	e.expect(j, "POST", "/v2/alice/mine/blobs/uploads/", nil, 401, "")

	// pipelines of anonymous merge requests never push (they may still pull their own repo)
	tok2, _ := runningJob(t, e, alice, mine, true)
	u := &cred{registry.CIUser, tok2}
	e.expect(u, "GET", "/v2/alice/mine/manifests/ci", nil, 200, "")
	e.expect(u, "POST", "/v2/alice/mine/blobs/uploads/", nil, 403, "DENIED")
	e.expect(u, "DELETE", "/v2/alice/mine/manifests/ci", nil, 403, "DENIED")
}

func TestPasswordRateLimit(t *testing.T) {
	e := newEnv(t)
	e.user("alice")
	var last int
	for i := 0; i < 60; i++ {
		resp, _ := e.do(&cred{"alice", fmt.Sprintf("guess-%d", i)}, "GET", "/v2/", nil)
		last = resp.StatusCode
	}
	if last != 429 {
		t.Fatalf("password guessing not limited, last status %d", last)
	}
}

func TestDisabledUserDenied(t *testing.T) {
	e := newEnv(t)
	u := e.user("alice")
	e.repo("alice", "app", "private")
	e.store.DB.Exec(e.ctx, `UPDATE users SET disabled=true WHERE id=$1`, u.ID)
	e.expect(&cred{"alice", pw}, "GET", "/v2/alice/app/manifests/x", nil, 401, "")
}
