package api

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gitpit/internal/ci"
	"gitpit/internal/db"
	"gitpit/internal/repo"
	"gitpit/internal/runner"
	"gitpit/internal/runnerclient"
	"gitpit/internal/user"
)

type fakeExec struct {
	run func(ctx context.Context, j *runner.Job, log io.Writer) (int, error)
}

func (f *fakeExec) Name() string                    { return "docker" }
func (f *fakeExec) Available(context.Context) error { return nil }
func (f *fakeExec) Run(ctx context.Context, j *runner.Job, log io.Writer) (int, error) {
	return f.run(ctx, j, log)
}

type fixture struct {
	st  *ci.Store
	api *API
	srv *httptest.Server
	r   *repo.Repo
	u   *user.User
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@x.test"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newFixture(t *testing.T, yml string) (*fixture, string) { return newFixtureAt(t, yml, nil) }

// newFixtureAt lets hook reconfigure the (not yet started) server and return the base URL jobs should use.
func newFixtureAt(t *testing.T, yml string, hook func(*httptest.Server) string) (*fixture, string) {
	t.Helper()
	ctx := context.Background()
	pool := db.TestPool(t)
	store := &repo.Store{DB: pool, Root: t.TempDir()}
	u, err := user.Create(ctx, pool, "alice", "", "user", "h")
	if err != nil {
		t.Fatal(err)
	}
	r, err := store.Create(ctx, u, "proj", repo.CreateOpts{})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv := httptest.NewUnstartedServer(mux)
	base := ""
	if hook != nil {
		base = hook(srv)
	}
	srv.Start()
	t.Cleanup(srv.Close)
	if base == "" {
		base = srv.URL
	}
	st := ci.NewStore(pool, store, "secret", base)
	a := &API{CI: st, Wait: 2 * time.Second}
	a.Routes(mux)

	work := t.TempDir()
	gitRun(t, work, "init", "-q", "-b", "main")
	os.WriteFile(work+"/"+ci.ConfigFile, []byte(yml), 0o644)
	gitRun(t, work, "add", "-A")
	gitRun(t, work, "commit", "-q", "-m", "c")
	gitRun(t, work, "push", "-q", store.Dir(r), "HEAD:refs/heads/main")
	return &fixture{st, a, srv, r, u}, gitRun(t, work, "rev-parse", "HEAD")
}

func (f *fixture) waitPipeline(t *testing.T, id int64, want string) *ci.Pipeline {
	t.Helper()
	var p *ci.Pipeline
	for i := 0; i < 200; i++ {
		var err error
		if p, err = f.st.GetPipeline(context.Background(), f.r.ID, id); err != nil {
			t.Fatal(err)
		}
		if p.Status == want {
			return p
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("pipeline stuck in %q, want %q: %+v", p.Status, want, p.Jobs)
	return nil
}

func TestProtocolEndToEnd(t *testing.T) {
	f, sha := newFixture(t, `
stages: [build, test]
build:
  stage: build
  script: [make]
  artifacts: {paths: [out.txt]}
test:
  stage: test
  script: [make test]
  variables: {WHO: world}
`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.st.Run(ctx)
	f.st.SetVariable(ctx, f.r.ID, "API_KEY", "super-secret-key", true, false)

	artDirPath := t.TempDir()
	var depSeen []string
	var ids []int64
	exe := &fakeExec{run: func(ctx context.Context, j *runner.Job, log io.Writer) (int, error) {
		ids = append(ids, j.ID)
		// the executor must get everything the payload promises
		if j.Variables["CI_COMMIT_SHA"] != sha || j.Variables["API_KEY"] != "super-secret-key" || j.Ref != "refs/heads/main" ||
			j.ProjectPath != "alice/proj" || !strings.Contains(j.CloneURL, "gitpit-ci-token:") || !strings.HasSuffix(j.CloneURL, "/alice/proj.git") ||
			j.Variables["CI_JOB_TOKEN"] == "" || j.Timeout != time.Hour {
			t.Errorf("bad job: %+v", j)
		}
		io.WriteString(log, "key is "+j.Variables["API_KEY"]+"\n") // reaches the runner-side mask writer
		if len(j.ArtifactPaths) > 0 {
			var buf bytes.Buffer
			zw := zip.NewWriter(&buf)
			w, _ := zw.Create("out.txt")
			w.Write([]byte("built"))
			zw.Close()
			os.WriteFile(filepath.Join(artDirPath, itoa(j.ID)+".zip"), buf.Bytes(), 0o600)
		}
		depSeen = append(depSeen, j.DependencyArtifacts...)
		return 0, nil
	}}
	go func() {
		f.api.RunBuiltin(ctx, ctx, f.srv.URL, map[string]runner.Executor{"docker": exe}, 1, t.TempDir(), artDirPath)
	}()

	p, err := f.st.CreatePipeline(ctx, f.r, "refs/heads/main", sha, "push", nil, f.u)
	if err != nil {
		t.Fatal(err)
	}
	p = f.waitPipeline(t, p.ID, ci.Success)
	if len(p.Jobs) != 2 || len(ids) != 2 {
		t.Fatalf("jobs: %+v", p.Jobs)
	}
	b := p.Jobs[0]
	if !b.HasArtifacts || b.ExitCode == nil || *b.ExitCode != 0 || b.RunnerID == nil {
		t.Errorf("build job: %+v", b)
	}
	log, _ := f.st.LogReader(b.ID).ReadFrom(0, 1<<16)
	if !strings.Contains(string(log), "key is [MASKED]") || strings.Contains(string(log), "super-secret-key") {
		t.Errorf("log = %q", log)
	}
	if len(depSeen) != 1 || !strings.HasSuffix(depSeen[0], "dep-"+itoa(b.ID)+".zip") {
		t.Errorf("dependency artifacts: %v", depSeen)
	}
	rs, _ := f.st.ListRunners(ctx, nil)
	if len(rs) != 1 || !strings.HasPrefix(rs[0].Name, "builtin-docker") || rs[0].LastSeen == nil {
		t.Errorf("runners: %+v", rs)
	}
	if toks, _ := f.st.ListRegistrationTokens(ctx, nil); len(toks) != 0 {
		t.Errorf("builtin registration token left behind: %v", toks)
	}
}

func itoa(i int64) string { return strconv.FormatInt(i, 10) }

func do(t *testing.T, method, url, token, body string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestProtocolStatusCodes(t *testing.T) {
	f, sha := newFixture(t, "j: {script: [x]}\n")
	ctx := context.Background()
	base := f.srv.URL + "/api/v1"

	if r, _ := do(t, "POST", base+"/jobs/request", "", "{}", nil); r.StatusCode != 401 {
		t.Errorf("no token: %d", r.StatusCode)
	}
	if r, _ := do(t, "POST", base+"/jobs/request", "gpr_bogus", "{}", nil); r.StatusCode != 401 {
		t.Errorf("bad token: %d", r.StatusCode)
	}
	if r, _ := do(t, "POST", base+"/runners/register", "", `{"registration_token":"nope","name":"x","executors":["docker"]}`, nil); r.StatusCode != 403 {
		t.Errorf("bad registration token: %d", r.StatusCode)
	}
	reg, _, _ := f.st.NewRegistrationToken(ctx, nil)
	r, body := do(t, "POST", base+"/runners/register", "", `{"registration_token":"`+reg+`","name":"x","tags":["a"],"executors":["docker"]}`, nil)
	if r.StatusCode != 201 || !strings.Contains(body, "runner_token") {
		t.Fatalf("register: %d %s", r.StatusCode, body)
	}
	tok := strings.Split(strings.Split(body, `"runner_token":"`)[1], `"`)[0]
	if r, _ := do(t, "POST", base+"/jobs/request", tok, "{}", nil); r.StatusCode != 204 { // Wait is 2 s in the fixture
		t.Fatalf("empty queue: %d", r.StatusCode)
	}
	p, _ := f.st.CreatePipeline(ctx, f.r, "refs/heads/main", sha, "push", nil, nil)
	r, body = do(t, "POST", base+"/jobs/request", tok, "{}", nil)
	if r.StatusCode != 200 {
		t.Fatalf("request: %d %s", r.StatusCode, body)
	}
	if strings.Contains(body, "super") || !strings.Contains(body, `"clone_url":"http://gitpit-ci-token:gpj_`) {
		t.Errorf("payload: %s", body)
	}
	if !strings.Contains(body, `"memory_bytes":2147483648`) || !strings.Contains(body, `"cpus":2`) { // settings defaults
		t.Errorf("job limits missing from payload: %s", body)
	}
	pl, _ := f.st.GetPipeline(ctx, f.r.ID, p.ID)
	id := itoa(pl.Jobs[0].ID)
	j := base + "/jobs/" + id

	if r, b := do(t, "PATCH", j, tok, `{"status":"running"}`, nil); r.StatusCode != 200 || !strings.Contains(b, `"cancel":false`) {
		t.Errorf("heartbeat: %d %s", r.StatusCode, b)
	}
	if r, _ := do(t, "PATCH", j, tok, `{"status":"pending"}`, nil); r.StatusCode != 400 {
		t.Errorf("bad status: %d", r.StatusCode)
	}
	hdr := func(rng string) map[string]string { return map[string]string{"Content-Range": rng} }
	if r, _ := do(t, "PATCH", j+"/trace", tok, "hello\n", hdr("bytes 0-5/*")); r.StatusCode != 202 {
		t.Errorf("trace: %d", r.StatusCode)
	}
	if r, _ := do(t, "PATCH", j+"/trace", tok, "x", hdr("bytes 50-50/*")); r.StatusCode != 416 || r.Header.Get("Range") != "0-5" {
		t.Errorf("trace gap: %d %q", r.StatusCode, r.Header.Get("Range"))
	}
	if r, _ := do(t, "PATCH", j+"/trace", tok, "hello\n", nil); r.StatusCode != 400 {
		t.Errorf("trace without range: %d", r.StatusCode)
	}
	if r, _ := do(t, "GET", j+"/artifacts/"+id, tok, "", nil); r.StatusCode != 404 {
		t.Errorf("non-dependency artifacts: %d", r.StatusCode)
	}
	if r, _ := do(t, "PATCH", j, tok, `{"status":"success","exit_code":0}`, nil); r.StatusCode != 200 {
		t.Errorf("final: %d", r.StatusCode)
	}
	if r, _ := do(t, "PATCH", j, tok, `{"status":"success","exit_code":0}`, nil); r.StatusCode != 409 {
		t.Errorf("second final: %d", r.StatusCode)
	}
	if r, _ := do(t, "PATCH", base+"/jobs/99999", tok, `{"status":"running"}`, nil); r.StatusCode != 404 {
		t.Errorf("unknown job: %d", r.StatusCode)
	}
	if log, _ := f.st.LogReader(pl.Jobs[0].ID).ReadFrom(0, 100); string(log) != "hello\n" {
		t.Errorf("log %q", log)
	}
}

var _ = runnerclient.StatusRunning
