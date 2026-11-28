//go:build docker

package registry_test

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Real docker client against a registry on 127.0.0.1 (docker treats loopback as insecure-registry
// automatically). Only images named gitpit-test/* and 127.0.0.1:<port>/alice/app* are created, and removed.
func dockerCmd(t *testing.T, cfg string, stdin []byte, args ...string) string {
	t.Helper()
	cmd := exec.Command("docker", args...)
	cmd.Env = append(os.Environ(), "DOCKER_CONFIG="+cfg) // login credentials stay in a temp dir
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestRegistryDockerClientRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("no docker")
	}
	e := newEnv(t)
	e.user("alice")
	rp := e.repo("alice", "app", "private")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: e.reg}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	host := ln.Addr().String()
	cfg := t.TempDir()
	local, remote := "gitpit-test/tiny:1", host+"/alice/app:v1"
	t.Cleanup(func() { exec.Command("docker", "rmi", "-f", local, remote, host+"/alice/app/sub:imported").Run() })

	// a tiny image without pulling anything: import an empty-ish tar
	rootfs := mkTar(map[string][]byte{"hello.txt": []byte("hello from gitpit")}, "hello.txt")
	dockerCmd(t, cfg, rootfs, "import", "-", local)
	imageID := dockerCmd(t, cfg, nil, "image", "inspect", "-f", "{{.Id}}", local)
	layers := dockerCmd(t, cfg, nil, "image", "inspect", "-f", "{{.RootFS.Layers}}", local)
	dockerCmd(t, cfg, nil, "tag", local, remote)

	// no credentials: push is refused after the challenge
	if out, err := exec.Command("docker", "push", remote).CombinedOutput(); err == nil {
		t.Fatalf("anonymous push to a private repo worked: %s", out)
	}
	cmd := exec.Command("docker", "login", "-u", "alice", "--password-stdin", host)
	cmd.Env = append(os.Environ(), "DOCKER_CONFIG="+cfg)
	cmd.Stdin = strings.NewReader(pw)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("docker login: %v\n%s", err, out)
	}
	dockerCmd(t, cfg, nil, "push", remote)
	if tags, _ := e.reg.Tags(e.ctx, rp.ID, "", true); len(tags) != 1 || tags[0].Tag != "v1" {
		t.Fatalf("tags after push: %+v", tags)
	}
	dockerCmd(t, cfg, nil, "rmi", "-f", remote, local)
	dockerCmd(t, cfg, nil, "pull", remote)
	if got := dockerCmd(t, cfg, nil, "image", "inspect", "-f", "{{.Id}}", remote); got != imageID {
		t.Fatalf("pulled image id %s, pushed %s", got, imageID)
	}
	// a second push of the same layers is a no-op upload (HEAD finds the blobs)
	dockerCmd(t, cfg, nil, "tag", remote, host+"/alice/app:v2")
	dockerCmd(t, cfg, nil, "push", host+"/alice/app:v2")
	dockerCmd(t, cfg, nil, "rmi", host+"/alice/app:v2")

	// docker save -> server-side import (what registry_push does) -> docker pull
	saved := t.TempDir() + "/img.tar"
	dockerCmd(t, cfg, nil, "save", "-o", saved, remote)
	if _, err := e.reg.ImportImage(e.ctx, rp, func() (io.ReadCloser, error) { return os.Open(saved) }, "sub", "imported"); err != nil {
		t.Fatalf("import of a real docker save tar: %v", err)
	}
	dockerCmd(t, cfg, nil, "pull", host+"/alice/app/sub:imported")
	if got := dockerCmd(t, cfg, nil, "image", "inspect", "-f", "{{.RootFS.Layers}}", host+"/alice/app/sub:imported"); got != layers {
		t.Fatalf("imported layers %s, original %s", got, layers)
	}
	dockerCmd(t, cfg, nil, "logout", host)
}
