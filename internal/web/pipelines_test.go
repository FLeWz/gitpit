package web

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitpit/internal/ci"
	"gitpit/internal/db"
	"gitpit/internal/repo"
)

func TestAnsiHTML(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"plain", `<div class="l">plain</div>`},
		{"\x1b[31mred\x1b[0m ok", `<div class="l"><span class="a31">red</span> ok</div>`},
		{"\x1b[1;32mgo\x1b[0m", `<div class="l"><span class="a32 ab">go</span></div>`},
		{"\x1b[38;5;31mx", `<div class="l">x</div>`}, // 256-colour args are not mistaken for 31
		{"a\x1b[2Kb\x1b]0;t\x07", "<div class=\"l\">ab]0;t\x07</div>"},
		{"<script>alert(1)</script> & \"q\"", `<div class="l">&lt;script&gt;alert(1)&lt;/script&gt; &amp; &#34;q&#34;</div>`},
		{"\x1b[31m<b>x</b>\x1b[0m", `<div class="l"><span class="a31">&lt;b&gt;x&lt;/b&gt;</span></div>`},
		{"10%\r50%\r100%", `<div class="l">100%</div>`},
		{"section_start:1:build[collapsed=true]\r\x1b[0K\x1b[36mBuilding <i>\x1b[0m", `<div class="l sec col"><span class="a36">Building &lt;i&gt;</span></div>`},
		{"section_end:2:build\r\x1b[0K", `<div class="l secend"></div>`},
	} {
		if got := ansiHTML(c.in); got != c.want {
			t.Errorf("ansiHTML(%q)\n got %s\nwant %s", c.in, got, c.want)
		}
	}
	// colour carries over to the next line until reset
	if got := ansiHTML("\x1b[33mone\ntwo\x1b[0m"); got != `<div class="l"><span class="a33">one</span></div><div class="l"><span class="a33">two</span></div>` {
		t.Errorf("state: %s", got)
	}
	// hostile section names/attributes never reach markup
	if got := ansiHTML("section_start:1:a\"><script>\r"); strings.Contains(got, "<script>") {
		t.Errorf("unsafe: %s", got)
	}
}

type ciEnv struct {
	s          *Server
	h          http.Handler
	a, c, b, x *client // alice (owner), carol (read collaborator), bob (stranger), anonymous
	rp         int64
	job        int64
	pipe       int64
}

const testCI = "stages: [build, deploy]\nbuild:\n  stage: build\n  script: [echo hi]\ndeploy:\n  stage: deploy\n  needs: [build]\n  when: manual\n  script: [echo deploy]\n"

func ciSetup(t *testing.T) *ciEnv {
	t.Helper()
	pool := db.TestPool(t)
	s := NewServer(pool, Options{BaseURL: "http://git.test", DataDir: t.TempDir()})
	s.CI = ci.NewStore(pool, s.Repos, "test-secret", "http://git.test")
	alice := addUser(t, pool, "alice", "user")
	addUser(t, pool, "bob", "user")
	addUser(t, pool, "carol", "user")
	addUser(t, pool, "root", "admin")
	h := s.Handler()
	e := &ciEnv{s: s, h: h, a: newClient(t, h), b: newClient(t, h), c: newClient(t, h), x: newClient(t, h)}
	e.a.login("alice", "password123")
	e.b.login("bob", "password123")
	e.c.login("carol", "password123")
	if _, err := s.Repos.Create(context.Background(), alice, "priv", repo.CreateOpts{Visibility: "private", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	rp, err := s.Repos.Get(context.Background(), alice, "alice", "priv")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Repos.SetCollaborator(context.Background(), rp, "carol", "read"); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	os.WriteFile(filepath.Join(work, ".gitpit-ci.yml"), []byte(testCI), 0o644)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"commit", "-q", "-m", "c"}, {"push", "-q", s.Repos.Dir(rp), "HEAD:refs/heads/main"}} {
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@x.test"}, args...)...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	sha, err := s.Repos.Git(rp).ResolveRef(context.Background(), "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.CI.CreatePipeline(context.Background(), rp, "refs/heads/main", sha, "push", nil, alice)
	if err != nil {
		t.Fatal(err)
	}
	p, err = s.CI.GetPipeline(context.Background(), rp.ID, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.rp, e.pipe = rp.ID, p.ID
	for _, j := range p.Jobs {
		if j.Name == "build" {
			e.job = j.ID
		}
	}
	return e
}

func TestPipelinesUI(t *testing.T) {
	e := ciSetup(t)
	ctx := context.Background()
	pp, jp := "/alice/priv/pipelines/"+itoa(e.pipe), "/alice/priv/jobs/"+itoa(e.job)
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

	// strangers and anonymous see nothing of a private repo
	for _, p := range []string{"/alice/priv/pipelines", pp, jp, jp + "/log", jp + "/log/stream", jp + "/artifacts", "/alice/priv/ci/lint", "/alice/priv/pipelines/new"} {
		code(e.b, "GET", p, nil, 404)
		code(e.x, "GET", p, nil, 404)
	}
	code(e.b, "POST", jp+"/retry", nil, 404)

	// reader: can look, cannot act
	list := code(e.c, "GET", "/alice/priv/pipelines", nil, 200)
	if !strings.Contains(list, "#"+itoa(e.pipe)) || !strings.Contains(list, "pipeline: ") {
		t.Fatalf("list / header badge:\n%s", list)
	}
	if !strings.Contains(list, "CI/CD reference") || !strings.Contains(list, "<table>") {
		t.Fatal("pipelines page misses the embedded CI reference (doc.md)")
	}
	if strings.Contains(list, "Run pipeline</button>") {
		t.Fatal("reader sees run button")
	}
	det := code(e.c, "GET", pp, nil, 200)
	for _, w := range []string{"build", "deploy", "needs: build", "manual", "push on"} {
		if !strings.Contains(det, w) {
			t.Fatalf("detail lacks %q:\n%s", w, det)
		}
	}
	if strings.Contains(det, "/play") || strings.Contains(det, "Cancel pipeline") {
		t.Fatal("reader sees action buttons")
	}
	code(e.c, "GET", jp, nil, 200)
	code(e.c, "GET", "/alice/priv/pipelines/new", nil, 403)
	for _, p := range []string{pp + "/retry", pp + "/cancel", jp + "/retry", jp + "/cancel", jp + "/play", "/alice/priv/pipelines"} {
		code(e.c, "POST", p, url.Values{"ref": {"main"}}, 403)
	}
	for _, p := range []string{"/alice/priv/settings/ci"} {
		code(e.c, "GET", p, nil, 403)
	}
	code(e.c, "POST", "/alice/priv/settings/ci/variables", url.Values{"key": {"K"}, "value": {"v"}}, 403)
	code(e.c, "POST", "/alice/priv/settings/ci/tokens", nil, 403)

	// owner: play the manual job after build succeeded, retry, cancel
	if _, err := e.s.Pool.Exec(ctx, `UPDATE jobs SET status='failed' WHERE id=$1`, e.job); err != nil {
		t.Fatal(err)
	}
	if p := code(e.a, "GET", pp, nil, 200); !strings.Contains(p, "Retry failed") {
		t.Fatalf("no retry button:\n%s", p)
	}
	code(e.a, "POST", jp+"/retry", nil, 303)
	if j, _ := e.s.CI.GetJob(ctx, e.rp, e.job); j.Status != ci.Pending {
		t.Fatalf("after retry: %s", j.Status)
	}
	code(e.a, "POST", jp+"/cancel", nil, 303)
	if j, _ := e.s.CI.GetJob(ctx, e.rp, e.job); j.Status != ci.Canceled {
		t.Fatalf("after cancel: %s", j.Status)
	}
	code(e.a, "POST", pp+"/retry", nil, 303)
	code(e.a, "POST", pp+"/cancel", nil, 303)
	code(e.a, "GET", "/alice/priv/pipelines/999999", nil, 404)

	// manual run
	code(e.a, "GET", "/alice/priv/pipelines/new", nil, 200)
	code(e.a, "POST", "/alice/priv/pipelines", url.Values{"ref": {"nope"}}, 422)
	code(e.a, "POST", "/alice/priv/pipelines", url.Values{"ref": {"main"}, "vars": {"bad line"}}, 422)
	code(e.a, "POST", "/alice/priv/pipelines", url.Values{"ref": {"main"}, "vars": {"CI_X=1"}}, 422)
	w := e.a.post("/alice/priv/pipelines", url.Values{"ref": {"main"}, "vars": {"FOO=bar\n\nBAZ=a=b"}})
	if w.Code != 303 || !strings.HasPrefix(w.Header().Get("Location"), "/alice/priv/pipelines/") {
		t.Fatalf("run: %d %s", w.Code, w.Body)
	}

	// lint: every error with key and line, no persistence
	l := code(e.c, "POST", "/alice/priv/ci/lint", url.Values{"source": {"text"}, "text": {"stages: [a]\nbuild:\n  script: x\n  bogus_key: 1\n"}}, 200)
	if !strings.Contains(l, "line 4") || !strings.Contains(l, "bogus_key") || !strings.Contains(l, "error(s)") {
		t.Fatalf("lint:\n%s", l)
	}
	if l := code(e.c, "POST", "/alice/priv/ci/lint", url.Values{"source": {"repo"}}, 200); !strings.Contains(l, "Valid configuration") {
		t.Fatalf("lint repo file:\n%s", l)
	}
	if g := code(e.c, "GET", "/alice/priv/ci/lint", nil, 200); !strings.Contains(g, "echo deploy") {
		t.Fatal("lint form not prefilled from default branch")
	}

	// variables: masked value is never echoed, plain values are shown
	body := code(e.a, "POST", "/alice/priv/settings/ci/variables", url.Values{"key": {"TOKEN"}, "value": {"s3cr3t-value-123"}, "masked": {"on"}}, 200)
	if strings.Contains(body, "s3cr3t-value-123") || !strings.Contains(body, "TOKEN") || !strings.Contains(body, "masked") {
		t.Fatalf("masked variable:\n%s", body)
	}
	if strings.Contains(code(e.a, "GET", "/alice/priv/settings/ci", nil, 200), "s3cr3t-value-123") {
		t.Fatal("masked value echoed on GET")
	}
	body = code(e.a, "POST", "/alice/priv/settings/ci/variables", url.Values{"key": {"SHORT"}, "value": {"abc"}, "masked": {"on"}}, 422)
	if strings.Contains(body, ">abc<") || !strings.Contains(body, "masked value") {
		t.Fatalf("invalid masked:\n%s", body)
	}
	if b := code(e.a, "POST", "/alice/priv/settings/ci/variables", url.Values{"key": {"PLAIN"}, "value": {"visible-1"}, "protected": {"on"}}, 200); !strings.Contains(b, "visible-1") || !strings.Contains(b, "protected") {
		t.Fatalf("plain variable:\n%s", b)
	}
	if b := code(e.a, "POST", "/alice/priv/settings/ci/variables/delete", url.Values{"key": {"PLAIN"}}, 200); strings.Contains(b, "visible-1") {
		t.Fatal("variable not deleted")
	}

	// repo registration token: secret shown once, then revocable
	b := code(e.a, "POST", "/alice/priv/settings/ci/tokens", nil, 200)
	if !strings.Contains(b, "gitpit-runner --url http://git.test --registration-token gpreg_") {
		t.Fatalf("token page:\n%s", b)
	}
	if strings.Contains(code(e.a, "GET", "/alice/priv/settings/ci", nil, 200), "gpreg_") {
		t.Fatal("token shown twice")
	}
	toks, _ := e.s.CI.ListRegistrationTokens(ctx, &e.rp)
	if len(toks) != 1 {
		t.Fatalf("tokens: %v", toks)
	}
	code(e.a, "POST", "/alice/priv/settings/ci/tokens/"+itoa(toks[0].ID)+"/delete", nil, 200)
	if toks, _ = e.s.CI.ListRegistrationTokens(ctx, &e.rp); len(toks) != 0 {
		t.Fatal("token not revoked")
	}
}

func TestAdminRunnersUI(t *testing.T) {
	e := ciSetup(t)
	root := newClient(t, e.h)
	root.login("root", "password123")
	if err := os.MkdirAll(filepath.Join(e.s.Opts.DataDir, "vm", "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(e.s.Opts.DataDir, "vm", "images", "ubuntu-24.04.qcow2"), []byte("x"), 0o644)
	for _, c := range []*client{e.a, e.x} {
		w := c.do("GET", "/admin/runners", nil)
		if w.Code != 403 && w.Code != 303 {
			t.Fatalf("non-admin: %d", w.Code)
		}
	}
	if w := e.a.post("/admin/runners/tokens", nil); w.Code != 403 {
		t.Fatalf("non-admin token: %d", w.Code)
	}
	reg, _, _ := e.s.CI.NewRegistrationToken(context.Background(), nil)
	if _, err := e.s.CI.Register(context.Background(), reg, "runner-one", []string{"linux"}, []string{"docker", "vm"}, "v9"); err != nil {
		t.Fatal(err)
	}
	p := root.do("GET", "/admin/runners", nil)
	for _, w := range []string{"runner-one", "docker, vm", "linux", "v9", "ubuntu-24.04.qcow2", "Token #"} {
		if !strings.Contains(p.Body.String(), w) {
			t.Fatalf("admin page lacks %q:\n%s", w, p.Body)
		}
	}
	if w := root.post("/admin/runners/tokens", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "--registration-token gpreg_") {
		t.Fatalf("new token: %d\n%s", w.Code, w.Body)
	}
	rs, _ := e.s.CI.ListRunners(context.Background(), nil)
	if w := root.post("/admin/runners/"+itoa(rs[0].ID)+"/delete", nil); w.Code != 200 {
		t.Fatalf("delete: %d", w.Code)
	}
	if rs, _ = e.s.CI.ListRunners(context.Background(), nil); len(rs) != 0 {
		t.Fatal("runner not deleted")
	}
}

func TestJobLogStream(t *testing.T) {
	e := ciSetup(t)
	streamEvery = 20 * time.Millisecond
	t.Cleanup(func() { streamEvery = time.Second })
	ctx := context.Background()
	if _, err := e.s.Pool.Exec(ctx, `UPDATE jobs SET status='running' WHERE id=$1`, e.job); err != nil {
		t.Fatal(err)
	}
	path := e.s.CI.LogPath(e.job)
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte("first <b>line</b>\n\x1b[31mred\x1b[0m\npartial"), 0o644)

	srv := httptest.NewServer(e.h)
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/alice/priv/jobs/"+itoa(e.job)+"/log/stream", nil)
	req.Header.Set("Cookie", e.a.cookie.Name+"="+e.a.cookie.Value)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		f.WriteString(" done\nlast\n")
		f.Close()
		time.Sleep(100 * time.Millisecond)
		e.s.Pool.Exec(ctx, `UPDATE jobs SET status='success' WHERE id=$1`, e.job)
	}()
	var got strings.Builder
	ended := make(chan bool, 1)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			got.WriteString(sc.Text() + "\n")
			if sc.Text() == "event: done" {
				ended <- true
				return
			}
		}
		ended <- false
	}()
	select {
	case ok := <-ended:
		if !ok {
			t.Fatalf("stream closed without done:\n%s", got.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("stream did not terminate:\n%s", got.String())
	}
	out := got.String()
	for _, w := range []string{`first &lt;b&gt;line&lt;/b&gt;`, `<span class="a31">red</span>`, "partial done", "last", "event: log", "id: "} {
		if !strings.Contains(out, w) {
			t.Fatalf("stream lacks %q:\n%s", w, out)
		}
	}
	if strings.Contains(out, "<b>") {
		t.Fatalf("unescaped log content:\n%s", out)
	}
	if n := strings.Count(out, "partial"); n != 1 {
		t.Fatalf("partial line sent %d times:\n%s", n, out)
	}

	// resume with Last-Event-ID: nothing before the offset is sent again; finished job ends at once
	req, _ = http.NewRequest("GET", srv.URL+"/alice/priv/jobs/"+itoa(e.job)+"/log/stream", nil)
	req.Header.Set("Cookie", e.a.cookie.Name+"="+e.a.cookie.Value)
	st, _ := os.Stat(path)
	req.Header.Set("Last-Event-ID", itoa(st.Size()-5)) // "last\n" remains
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var all strings.Builder
	sc := bufio.NewScanner(resp2.Body)
	for sc.Scan() {
		all.WriteString(sc.Text() + "\n")
	}
	if !strings.Contains(all.String(), ">last<") || strings.Contains(all.String(), "first") || !strings.Contains(all.String(), "event: done") {
		t.Fatalf("resume:\n%s", all.String())
	}

	// static log is the raw text
	w := e.a.do("GET", "/alice/priv/jobs/"+itoa(e.job)+"/log", nil)
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") || !strings.Contains(w.Body.String(), "partial done") {
		t.Fatalf("log: %d %s", w.Code, w.Body)
	}
}
