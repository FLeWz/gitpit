package runner

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func testJob() *Job {
	return &Job{ID: 7, Image: "alpine:3", ProjectPath: "bob/app", Variables: map[string]string{"A": "1"},
		Services: []Service{{Image: "registry.io/lib/postgres:14"}, {Image: "redis", Alias: "cache"}}}
}

func TestDockerConfig(t *testing.T) {
	d := NewDocker(DockerConfig{})
	j := testJob()
	cfg, hc := d.jobConfig(j, false)
	if cfg.Image != "alpine:3" || cfg.WorkingDir != "/builds/bob/app" {
		t.Fatalf("%+v", cfg)
	}
	if hc.Memory != 2<<30 || hc.NanoCPUs != 2e9 || hc.Privileged || len(hc.Binds) != 0 {
		t.Fatalf("limits/privileges: %+v", hc)
	}
	if hc.Mounts[0].Source != "gitpit-job-7-src" || hc.Mounts[0].Target != "/builds/bob/app" {
		t.Fatalf("%+v", hc.Mounts)
	}
	if c, _ := d.jobConfig(j, true); c.Image != "alpine/git" {
		t.Fatal(c.Image)
	}
	var aliases []string
	for _, s := range allServices(j) {
		aliases = append(aliases, serviceAlias(s))
	}
	if !reflect.DeepEqual(aliases, []string{"postgres", "cache"}) {
		t.Fatal(aliases)
	}
	j.UseDockerInDocker = true
	svcs := allServices(j)
	_, shc := serviceConfig(j, svcs[2])
	if !shc.Privileged || !strings.Contains(strings.Join(jobEnv(j), " "), "DOCKER_HOST=tcp://docker:2375") {
		t.Fatal("dind not configured")
	}
	if _, shc := serviceConfig(j, svcs[0]); shc.Privileged {
		t.Fatal("non-dind service privileged")
	}
	env := jobEnv(&Job{ID: 1, Variables: map[string]string{"X": "y"}})
	if !strings.Contains(strings.Join(env, " "), "X=y") {
		t.Fatal(env)
	}
}

func TestDockerAvailableNoSocket(t *testing.T) {
	d := NewDocker(DockerConfig{Host: "unix:///nonexistent/gitpit.sock"})
	if err := d.Available(context.Background()); err == nil || !strings.Contains(err.Error(), "not reachable") {
		t.Fatalf("got %v", err)
	}
}

func TestCheckPaths(t *testing.T) {
	for _, p := range []string{"/etc", "../x", "a/../../x", ""} {
		if checkPaths([]string{p}) == nil {
			t.Errorf("%q accepted", p)
		}
	}
	if err := checkPaths([]string{"dist/", "vendor/**", "a/b.txt"}); err != nil {
		t.Fatal(err)
	}
}

func TestCacheFileIsPerProject(t *testing.T) {
	a := cacheFile("/c", &Job{ProjectPath: "a/b", Cache: Cache{Key: "../k"}})
	b := cacheFile("/c", &Job{ProjectPath: "x/b", Cache: Cache{Key: "../k"}})
	if a == b || filepath.Dir(a) != "/c" {
		t.Fatal(a, b)
	}
}

func TestZipTarRoundTrip(t *testing.T) {
	dir := t.TempDir()
	zp := filepath.Join(dir, "a.zip")
	f, _ := os.Create(zp)
	zw := zip.NewWriter(f)
	w, _ := zw.Create("d/hello.txt")
	w.Write([]byte("hi"))
	zw.Close()
	f.Close()
	var tarBuf, zipBuf bytes.Buffer
	if err := zipToTar(zp, &tarBuf); err != nil {
		t.Fatal(err)
	}
	if err := tarToZip(&tarBuf, &zipBuf); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBuf.Bytes()), int64(zipBuf.Len()))
	if err != nil || len(zr.File) != 1 || zr.File[0].Name != "d/hello.txt" {
		t.Fatalf("%v %v", err, zr)
	}
}

func TestVMBuilders(t *testing.T) {
	a := strings.Join(qemuArgs("/o.qcow2", "/s.iso", 2222, 1024, 2, false), " ")
	for _, want := range []string{"-enable-kvm", "-m 1024", "-smp 2", "-nographic", "hostfwd=tcp:127.0.0.1:2222-:22", "file=/o.qcow2"} {
		if !strings.Contains(a, want) {
			t.Errorf("missing %q in %s", want, a)
		}
	}
	if b := strings.Join(qemuArgs("o", "s", 1, 1, 1, true), " "); strings.Contains(b, "-enable-kvm") || !strings.Contains(b, "tcg") {
		t.Error(b)
	}
	if got := strings.Join(overlayArgs("/b.qcow2", "/o.qcow2"), " "); got != "create -f qcow2 -b /b.qcow2 -F qcow2 /o.qcow2" {
		t.Error(got)
	}
	ud := userData("ssh-ed25519 AAAA key\n")
	if !strings.HasPrefix(ud, "#cloud-config\n") || !strings.Contains(ud, "- ssh-ed25519 AAAA key\n") {
		t.Error(ud)
	}
	s, err := vmScript(&Job{ID: 1, ProjectPath: "o/r", Variables: map[string]string{"V": "it's"}}, []string{"echo hi"}, true)
	if err != nil || !strings.Contains(s, `export V='it'\''s'`) || !strings.Contains(s, "cd '/builds/o/r'") || !strings.HasSuffix(s, "echo hi\n") {
		t.Errorf("%v\n%s", err, s)
	}
	if _, err := vmScript(&Job{Variables: map[string]string{"a b": "x"}}, nil, false); err == nil {
		t.Error("bad var name accepted")
	}
}

func TestVMAvailableWithoutKVM(t *testing.T) {
	v := NewVM(VMConfig{})
	v.kvmPath = "/nonexistent/kvm"
	if err := v.Available(context.Background()); err == nil || !strings.Contains(err.Error(), "kvm") {
		t.Fatalf("got %v", err)
	}
}

func TestVMRunRejectsBadImage(t *testing.T) {
	if _, err := NewVM(VMConfig{}).Run(context.Background(), &Job{Image: "../etc/passwd"}, &bytes.Buffer{}); err == nil {
		t.Fatal("accepted traversal")
	}
}
