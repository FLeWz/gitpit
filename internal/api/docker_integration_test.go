//go:build docker

package api

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"gitpit/internal/ci"
	"gitpit/internal/githttp"
	"gitpit/internal/runner"
)

// Full path with the real docker executor: pipeline -> scheduler -> built-in runner (HTTP) -> containers
// that clone over git HTTP with the job token -> logs, artifacts, final status.
func TestDockerPipelineEndToEnd(t *testing.T) {
	d := runner.NewDocker(runner.DockerConfig{ArtifactDir: t.TempDir()})
	if err := d.Available(context.Background()); err != nil {
		t.Skip(err)
	}
	gw, err := exec.Command("docker", "network", "inspect", "bridge", "-f", "{{(index .IPAM.Config 0).Gateway}}").Output()
	if err != nil {
		t.Skip("no docker bridge gateway:", err)
	}
	var port int
	f, sha := newFixtureAt(t, `
stages: [build, test]
build:
  stage: build
  image: alpine:3
  script:
    - echo "building in $CI_PROJECT_PATH at $CI_COMMIT_SHORT_SHA"
    - ls .gitpit-ci.yml
    - mkdir out && echo artifact > out/a.txt
    - echo "secret is $API_KEY"
  artifacts: {paths: [out/]}
test:
  stage: test
  image: alpine:3
  script:
    - echo "test sees $WHO"
    - cat out/a.txt
  variables: {WHO: docker}
`, func(srv *httptest.Server) string {
		l, err := net.Listen("tcp", "0.0.0.0:0") // containers reach the host through the bridge gateway
		if err != nil {
			t.Fatal(err)
		}
		srv.Listener = l
		port = l.Addr().(*net.TCPAddr).Port
		return fmt.Sprintf("http://%s:%d", strings.TrimSpace(string(gw)), port)
	})
	gh, err := githttp.New(f.st.Repos)
	if err != nil {
		t.Fatal(err)
	}
	f.srv.Config.Handler.(*http.ServeMux).Handle("/alice/", gh)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.st.Run(ctx)
	f.st.SetVariable(ctx, f.r.ID, "API_KEY", "docker-secret-key", true, false)
	artifacts := t.TempDir()
	go f.api.RunBuiltin(ctx, ctx, fmt.Sprintf("http://127.0.0.1:%d", port), map[string]runner.Executor{
		"docker": runner.NewDocker(runner.DockerConfig{ArtifactDir: artifacts})}, 1, t.TempDir(), artifacts)

	p, err := f.st.CreatePipeline(ctx, f.r, "refs/heads/main", sha, "push", nil, f.u)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Minute)
	for ; time.Now().Before(deadline); time.Sleep(time.Second) {
		if p, _ = f.st.GetPipeline(ctx, f.r.ID, p.ID); p.Status == ci.Success || p.Status == ci.Failed {
			break
		}
	}
	for _, j := range p.Jobs {
		log, _ := f.st.LogReader(j.ID).ReadFrom(0, 1<<20)
		t.Logf("job %s [%s]:\n%s", j.Name, j.Status, log)
	}
	if p.Status != ci.Success {
		t.Fatalf("pipeline %s", p.Status)
	}
	b, _ := f.st.LogReader(p.Jobs[0].ID).ReadFrom(0, 1<<20)
	tl, _ := f.st.LogReader(p.Jobs[1].ID).ReadFrom(0, 1<<20)
	if !strings.Contains(string(b), "building in alice/proj at "+sha[:8]) || !strings.Contains(string(b), "secret is [MASKED]") || strings.Contains(string(b), "docker-secret-key") ||
		!strings.Contains(string(tl), "test sees docker") || !strings.Contains(string(tl), "artifact") || strings.Contains(string(b)+string(tl), "gpj_") {
		t.Errorf("unexpected logs:\n%s\n%s", b, tl)
	}
	if !p.Jobs[0].HasArtifacts {
		t.Error("artifacts not uploaded")
	}
}
