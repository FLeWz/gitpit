package ci

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitpit/internal/registry"
)

func TestRegistryPushParse(t *testing.T) {
	ok := func(y string) *Job {
		t.Helper()
		cfg, err := Parse([]byte(y), nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, y)
		}
		return cfg.Jobs[0]
	}
	j := ok("build:\n  script: [x]\n  artifacts: {paths: [image.tar]}\n  registry_push: {artifact: image.tar}\n")
	if len(j.RegistryPush) != 1 || j.RegistryPush[0] != (RegistryPush{Artifact: "image.tar"}) {
		t.Fatalf("single: %+v", j.RegistryPush)
	}
	j = ok("build:\n  script: [x]\n  artifacts: {paths: [a.tar, b.tar]}\n  registry_push:\n    - {artifact: a.tar, image: 'web:v1'}\n    - {artifact: b.tar, image: 'sub/api:$CI_COMMIT_SHORT_SHA'}\n")
	if len(j.RegistryPush) != 2 || j.RegistryPush[1].Image != "sub/api:$CI_COMMIT_SHORT_SHA" {
		t.Fatalf("list: %+v", j.RegistryPush)
	}
	for _, tc := range []struct{ yml, key, msg string }{
		{"b:\n  script: [x]\n  artifacts: {paths: [i.tar]}\n  registry_push: {artifact: i.tar, flavour: x}\n", "flavour", "unknown keyword"},
		{"b:\n  script: [x]\n  artifacts: {paths: [i.tar]}\n  registry_push: {image: x}\n", "registry_push:artifact", "artifact"},
		{"b:\n  script: [x]\n  artifacts: {paths: [i.tar]}\n  registry_push: {artifact: ../i.tar}\n", "registry_push:artifact", "relative"},
		{"b:\n  script: [x]\n  artifacts: {paths: [i.tar]}\n  registry_push: {artifact: i.tar, image: 'Bad_Name!:x'}\n", "registry_push:image", "invalid image"},
		{"b:\n  script: [x]\n  artifacts: {paths: [i.tar]}\n  registry_push: {artifact: i.tar, image: 'web:bad tag'}\n", "registry_push:image", "invalid image tag"},
		{"b:\n  script: [x]\n  registry_push: {artifact: i.tar}\n", "registry_push", "artifacts:paths"},
		{"b:\n  script: [x]\n  artifacts: {paths: [i.tar]}\n  registry_push: 5\n", "registry_push", "mapping"},
	} {
		_, err := Parse([]byte(tc.yml), nil)
		var ce *Error
		if !errors.As(err, &ce) || ce.Line == 0 || ce.Key != tc.key || !strings.Contains(ce.Msg, tc.msg) {
			t.Errorf("%q: got %v", tc.yml, err)
		}
	}
}

func TestRegistryPushPlanDefaultTag(t *testing.T) {
	cfg, err := Parse([]byte("b:\n  script: [x]\n  artifacts: {paths: [i.tar]}\n  registry_push:\n    - {artifact: i.tar}\n    - {artifact: i.tar, image: web}\n    - {artifact: i.tar, image: 'api:$VER'}\n    - {artifact: '$OUT', image: ':rel'}\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := BuildPlan(cfg, map[string]string{"CI_COMMIT_SHORT_SHA": "abc123", "VER": "7", "OUT": "o.tar"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := plan[0].RegistryPush
	want := []RegistryPush{{"i.tar", ":abc123"}, {"i.tar", "web:abc123"}, {"i.tar", "api:7"}, {"o.tar", ":rel"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func saveTar(t *testing.T) []byte {
	t.Helper()
	layer := func() []byte {
		var b bytes.Buffer
		w := tar.NewWriter(&b)
		w.WriteHeader(&tar.Header{Name: "f", Mode: 0o644, Size: 2})
		w.Write([]byte("hi"))
		w.Close()
		return b.Bytes()
	}()
	h := sha256.Sum256(layer)
	cfg := fmt.Sprintf(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":["sha256:%s"]}}`, hex.EncodeToString(h[:]))
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, f := range [][2]string{{"l/layer.tar", string(layer)}, {"cfg.json", cfg}, {"manifest.json", `[{"Config":"cfg.json","Layers":["l/layer.tar"]}]`}} {
		w.WriteHeader(&tar.Header{Name: f[0], Mode: 0o644, Size: int64(len(f[1]))})
		w.Write([]byte(f[1]))
	}
	w.Close()
	return b.Bytes()
}

func (e *env) writeArtifact(t *testing.T, jobID int64, files map[string][]byte) {
	t.Helper()
	dir := e.s.artifactDir(jobID)
	os.MkdirAll(dir, 0o755)
	f, _ := os.Create(filepath.Join(dir, "artifacts.zip"))
	zw := zip.NewWriter(f)
	for n, b := range files {
		w, _ := zw.Create(n)
		w.Write(b)
	}
	zw.Close()
	f.Close()
}

func (e *env) log(jobID int64) string {
	b, _ := os.ReadFile(e.s.LogPath(jobID))
	return string(b)
}

func TestRegistryPushPublishesAfterSuccess(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.s.Registry = registry.New(e.s.Repos)
	e.pipeline(t, "build:\n  script: [x]\n  artifacts: {paths: [image.tar]}\n  registry_push: {artifact: image.tar, image: 'svc:rel'}\n")
	c, err := e.s.Claim(ctx, e.rn)
	if err != nil || c == nil {
		t.Fatalf("claim %v %v", c, err)
	}
	// predefined registry variables, the password is the job token (masked)
	env, err := e.s.BuildEnv(ctx, c.Job, c.Token)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"CI_REGISTRY": "git.test", "CI_REGISTRY_IMAGE": "git.test/alice/proj", "CI_REGISTRY_USER": "gitpit-ci-token", "CI_REGISTRY_PASSWORD": c.Token} {
		if env.Vars[k] != v {
			t.Errorf("%s = %q, want %q", k, env.Vars[k], v)
		}
	}
	masked := false
	for _, s := range env.Secrets {
		masked = masked || s == c.Token
	}
	if !masked {
		t.Error("job token (= CI_REGISTRY_PASSWORD) is not in the masked values")
	}
	e.writeArtifact(t, c.Job.ID, map[string][]byte{"image.tar": saveTar(t)})
	if _, err := e.s.ReportStatus(ctx, e.rn.ID, c.Job.ID, Success, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	var n int
	for time.Now().Before(deadline) {
		e.s.DB.QueryRow(ctx, `SELECT count(*) FROM registry_tags WHERE repo_id=$1 AND image_path='svc' AND tag='rel'`, e.r.ID).Scan(&n)
		if n == 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n != 1 {
		t.Fatalf("image not published; log:\n%s", e.log(c.Job.ID))
	}
	for time.Now().Before(deadline) && !strings.Contains(e.log(c.Job.ID), "published") {
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(e.log(c.Job.ID), "published git.test/alice/proj/svc:rel") {
		t.Fatalf("no success trailer: %q", e.log(c.Job.ID))
	}
}

func TestRegistryPushFailuresAreVisible(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.s.Registry = registry.New(e.s.Repos)
	e.pipeline(t, "build:\n  script: [x]\n  artifacts: {paths: [image.tar]}\n  registry_push: {artifact: image.tar}\n")
	c, _ := e.s.Claim(ctx, e.rn)
	id := c.Job.ID
	e.s.publishImages(ctx, id)
	if l := e.log(id); !strings.Contains(l, "WARNING: registry_push") || !strings.Contains(l, "no artifacts") {
		t.Fatalf("missing artifacts not reported: %q", l)
	}
	e.writeArtifact(t, id, map[string][]byte{"image.tar": []byte("not a tar")})
	e.s.publishImages(ctx, id)
	if l := e.log(id); !strings.Contains(l, "image.tar:") {
		t.Fatalf("bad tar not reported: %q", l)
	}
	e.writeArtifact(t, id, map[string][]byte{"other.tar": saveTar(t)})
	e.s.publishImages(ctx, id)
	if l := e.log(id); !strings.Contains(l, `artifact "image.tar" not found`) {
		t.Fatalf("missing entry not reported: %q", l)
	}
	// untrusted pipelines never publish, even with a valid tar
	e.writeArtifact(t, id, map[string][]byte{"image.tar": saveTar(t)})
	e.s.DB.Exec(ctx, `UPDATE pipelines SET untrusted=true`)
	e.s.publishImages(ctx, id)
	var n int
	e.s.DB.QueryRow(ctx, `SELECT count(*) FROM registry_manifests`).Scan(&n)
	if n != 0 || !strings.Contains(e.log(id), "anonymous merge requests") {
		t.Fatalf("untrusted pipeline published (%d) or not reported: %q", n, e.log(id))
	}
}
