package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"gitpit/internal/db"
	"gitpit/internal/registry"
)

// regDo talks to /v2/ through the full handler stack (middleware, mux) like docker does.
func regDo(h http.Handler, method, path, user, pass string, body []byte, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	r.RemoteAddr = "10.0.0.9:1"
	if user != "" {
		r.SetBasicAuth(user, pass)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func sum(b []byte) string { h := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(h[:]) }

func pushTiny(t *testing.T, h http.Handler, name, tag string) {
	t.Helper()
	cfg, layer := []byte(`{"architecture":"arm64","os":"linux"}`), []byte("layer-"+name+tag)
	for _, b := range [][]byte{cfg, layer} {
		if w := regDo(h, "POST", "/v2/"+name+"/blobs/uploads/?digest="+sum(b), "alice", "password123", b); w.Code != 201 {
			t.Fatalf("blob: %d %s", w.Code, w.Body)
		}
	}
	m := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"size":%d,"digest":%q},"layers":[{"size":%d,"digest":%q}]}`,
		registry.MediaOCIManifest, len(cfg), sum(cfg), len(layer), sum(layer))
	if w := regDo(h, "PUT", "/v2/"+name+"/manifests/"+tag, "alice", "password123", []byte(m), "Content-Type", registry.MediaOCIManifest); w.Code != 201 {
		t.Fatalf("manifest: %d %s", w.Code, w.Body)
	}
}

func TestPackagesUI(t *testing.T) {
	pool := db.TestPool(t)
	s := NewServer(pool, Options{BaseURL: "https://git.test", DataDir: t.TempDir()})
	addUser(t, pool, "alice", "user")
	addUser(t, pool, "bob", "user")
	addUser(t, pool, "carol", "user")
	h := s.Handler()
	a, b, anon := newClient(t, h), newClient(t, h), newClient(t, h)
	a.login("alice", "password123")
	b.login("bob", "password123")
	a.post("/new", url.Values{"name": {"app"}, "visibility": {"private"}})
	a.post("/new", url.Values{"name": {"empty"}, "visibility": {"private"}})
	a.post("/alice/app/settings/collaborators", url.Values{"username": {"carol"}, "level": {"read"}})

	// the registry is mounted at /v2/ on the full stack and challenges anonymous callers
	if w := regDo(h, "GET", "/v2/", "", "", nil); w.Code != 401 || w.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("/v2/ anonymous: %d %v", w.Code, w.Header())
	}
	if w := regDo(h, "GET", "/v2/", "alice", "password123", nil); w.Code != 200 {
		t.Fatalf("/v2/ authed: %d", w.Code)
	}
	// docker clients send Basic auth and no cookie: registry writes need no CSRF token
	pushTiny(t, h, "alice/app", "v1")
	pushTiny(t, h, "alice/app", "v2")
	pushTiny(t, h, "alice/app/api/web", "rel")

	for _, p := range []string{"/alice/app", "/alice/app/packages"} {
		w := a.do("GET", p, nil)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `/alice/app/packages"`) || !strings.Contains(w.Body.String(), "Packages") {
			t.Fatalf("%s: tab missing (%d)", p, w.Code)
		}
	}
	body := a.do("GET", "/alice/app/packages", nil).Body.String()
	for _, want := range []string{`data-copy-val="docker pull git.test/alice/app:v2"`, `data-copy-val="docker pull git.test/alice/app/api/web:rel"`,
		`href="/alice/app/packages/_"`, `href="/alice/app/packages/api/web"`, `aria-current="page"`} {
		if !strings.Contains(body, want) {
			t.Errorf("list missing %s", want)
		}
	}
	page := a.do("GET", "/alice/app/packages/_", nil)
	for _, want := range []string{"docker pull git.test/alice/app:v1", "docker pull git.test/alice/app:v2", "linux/arm64", `name="tag" value="v1"`} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("image page missing %s", want)
		}
	}
	if w := a.do("GET", "/alice/app/packages/api/web", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "git.test/alice/app/api/web:rel") {
		t.Fatalf("sub image page %d", w.Code)
	}
	for _, p := range []string{"/alice/app/packages/nope", "/alice/app/packages/Bad..Name"} {
		if w := a.do("GET", p, nil); w.Code != 404 {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
	// private repo: stranger and anonymous get the same 404 as a missing repo
	for who, c := range map[string]*client{"bob": b, "anon": anon} {
		if w := c.do("GET", "/alice/app/packages", nil); w.Code != 404 {
			t.Errorf("%s sees packages of a private repo: %d", who, w.Code)
		}
	}
	// reader sees them but cannot delete (no buttons, POST forbidden)
	carol := newClient(t, h)
	carol.login("carol", "password123")
	if w := carol.do("GET", "/alice/app/packages/_", nil); w.Code != 200 || strings.Contains(w.Body.String(), "packages/delete") {
		t.Fatalf("reader page: %d (delete form must be hidden)", w.Code)
	}
	if w := carol.post("/alice/app/packages/delete", url.Values{"image": {""}, "tag": {"v1"}}); w.Code != 403 {
		t.Fatalf("reader delete: %d", w.Code)
	}
	if w := b.post("/alice/app/packages/delete", url.Values{"image": {""}, "tag": {"v1"}}); w.Code != 404 {
		t.Fatalf("stranger delete: %d", w.Code)
	}
	// CSRF is enforced on delete
	if w := a.do("POST", "/alice/app/packages/delete", url.Values{"image": {""}, "tag": {"v1"}}); w.Code != 403 {
		t.Fatalf("delete without csrf: %d", w.Code)
	}
	// delete a tag, then the whole image
	if w := a.post("/alice/app/packages/delete", url.Values{"image": {""}, "tag": {"v1"}}); w.Code != 303 || w.Header().Get("Location") != "/alice/app/packages/_" {
		t.Fatalf("delete tag: %d %v", w.Code, w.Header())
	}
	if w := regDo(h, "GET", "/v2/alice/app/manifests/v1", "alice", "password123", nil); w.Code != 404 {
		t.Fatalf("tag still pullable: %d", w.Code)
	}
	if w := regDo(h, "GET", "/v2/alice/app/manifests/v2", "alice", "password123", nil); w.Code != 200 {
		t.Fatalf("other tag gone: %d", w.Code)
	}
	if w := a.post("/alice/app/packages/delete", url.Values{"image": {"api/web"}}); w.Code != 303 || w.Header().Get("Location") != "/alice/app/packages" {
		t.Fatalf("delete image: %d %v", w.Code, w.Header())
	}
	if w := a.do("GET", "/alice/app/packages/api/web", nil); w.Code != 404 {
		t.Fatalf("deleted image page: %d", w.Code)
	}
	// empty state
	w := a.do("GET", "/alice/empty/packages", nil)
	for _, want := range []string{"No container images yet", "docker login git.test", "docker push git.test/alice/empty:latest", "CI_REGISTRY_PASSWORD"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("empty state missing %q", want)
		}
	}
}

// The privileged docker:dind service (needed for `docker build/push` in CI) is switched per repo by
// instance admins only, and never reaches pipelines of anonymous merge requests.
func TestDockerInDockerSwitch(t *testing.T) {
	e := ciSetup(t)
	root := newClient(t, e.h)
	root.login("root", "password123")
	form := url.Values{"docker_in_docker": {"on"}}
	if w := e.a.post("/alice/priv/settings/ci/docker-in-docker", form); w.Code != 403 {
		t.Fatalf("repo admin who is not an instance admin: %d", w.Code)
	}
	if w := e.a.do("GET", "/alice/priv/settings/ci", nil); strings.Contains(w.Body.String(), `name="docker_in_docker"`) {
		t.Fatal("switch shown to a non-admin")
	}
	j, _ := e.s.CI.GetJobByID(t.Context(), e.job)
	if on, err := e.s.CI.DockerInDocker(t.Context(), j); err != nil || on {
		t.Fatalf("default: %v %v", on, err)
	}
	if w := root.post("/alice/priv/settings/ci/docker-in-docker", form); w.Code != 200 || !strings.Contains(root.do("GET", "/alice/priv/settings/ci", nil).Body.String(), `name="docker_in_docker" checked`) {
		t.Fatalf("admin save: %d", w.Code)
	}
	if on, _ := e.s.CI.DockerInDocker(t.Context(), j); !on {
		t.Fatal("switch did not reach the job payload")
	}
	e.s.Pool.Exec(t.Context(), `UPDATE pipelines SET untrusted=true`)
	if on, _ := e.s.CI.DockerInDocker(t.Context(), j); on {
		t.Fatal("untrusted pipeline got the privileged dind service")
	}
}
