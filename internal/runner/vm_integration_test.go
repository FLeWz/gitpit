//go:build vm

package runner

import (
	"bytes"
	"context"
	"os"
	"testing"
)

// Needs /dev/kvm and a cloud-init base image: GITPIT_TEST_VM_IMAGES=<dir> with <name>.qcow2, GITPIT_TEST_VM_IMAGE=<name>.
func TestVMRun(t *testing.T) {
	v := NewVM(VMConfig{ImagesDir: os.Getenv("GITPIT_TEST_VM_IMAGES")})
	if err := v.Available(context.Background()); err != nil {
		t.Skip(err)
	}
	var log bytes.Buffer
	j := &Job{ID: 900101, Image: os.Getenv("GITPIT_TEST_VM_IMAGE"), ProjectPath: "o/r", Script: []string{"echo vm-ok", "exit 3"}}
	// clone needs a reachable repo; point CloneURL at one for a real run
	j.CloneURL = os.Getenv("GITPIT_TEST_CLONE_URL")
	code, err := v.Run(context.Background(), j, &log)
	t.Logf("code=%d err=%v log=%s", code, err, log.String())
	if err != nil || code != 3 {
		t.Fatal("unexpected result")
	}
}
