package registry_test

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Optional: skopeo (when installed) pushes and pulls a docker-archive through the registry.
func TestSkopeoRoundTrip(t *testing.T) {
	sk, err := exec.LookPath("skopeo")
	if err != nil {
		t.Skip("skopeo not installed")
	}
	e := newEnv(t)
	e.user("alice")
	e.repo("alice", "app", "private")
	layer := mkTar(map[string][]byte{"hello.txt": []byte("hi")}, "hello.txt")
	cfg := fmt.Sprintf(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[%q]}}`, dg(layer))
	arch := t.TempDir() + "/img.tar"
	os.WriteFile(arch, mkTar(map[string][]byte{"l/layer.tar": layer, "cfg.json": []byte(cfg),
		"manifest.json": []byte(`[{"Config":"cfg.json","RepoTags":["t:1"],"Layers":["l/layer.tar"]}]`)}, "l/layer.tar", "cfg.json", "manifest.json"), 0o644)
	host := strings.TrimPrefix(e.srv.URL, "http://")
	run := func(args ...string) {
		if out, err := exec.Command(sk, args...).CombinedOutput(); err != nil {
			t.Fatalf("skopeo %v: %v\n%s", args, err, out)
		}
	}
	run("copy", "--dest-tls-verify=false", "--dest-creds=alice:"+pw, "docker-archive:"+arch, "docker://"+host+"/alice/app:sk")
	run("copy", "--src-tls-verify=false", "--src-creds=alice:"+pw, "docker://"+host+"/alice/app:sk", "dir:"+t.TempDir()+"/out")
}
