//go:build docker

package runner

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
)

func dockerJob(id int64, script ...string) *Job {
	return &Job{ID: id, Image: "alpine:3", ProjectPath: "o/r", Script: script,
		CloneURL: "http://x:tok3n@127.0.0.1:1/o/r.git", SecretValues: []string{"hunter2"}}
}

func newTestDocker(t *testing.T) *Docker {
	d := NewDocker(DockerConfig{})
	if err := d.Available(context.Background()); err != nil {
		t.Skip(err)
	}
	return d
}

func leftovers(t *testing.T, d *Docker, id string) int {
	cli, _ := d.client()
	cs, _ := cli.ContainerList(context.Background(), container.ListOptions{All: true, Filters: filters.NewArgs(filters.Arg("label", "gitpit.job="+id))})
	return len(cs)
}

func TestDockerRun(t *testing.T) {
	d := newTestDocker(t)
	cases := []struct {
		name   string
		script []string
		code   int
		out    string
	}{
		{"echo", []string{"echo hello-gitpit", "pwd"}, 0, "hello-gitpit\n/builds/o/r"},
		{"exit code", []string{"echo before", "exit 7"}, 7, "before"},
		{"sh -e fails fast", []string{"false", "echo not-reached"}, 1, ""},
		{"masks secrets", []string{"echo pw=hunter2"}, 0, "pw=[MASKED]"},
	}
	for i, c := range cases {
		var log bytes.Buffer
		id := int64(900010 + i)
		j := dockerJob(id, c.script...)
		j.CloneURL = ""
		j.AfterScript = []string{"echo after-ran"}
		code, err := d.Run(context.Background(), j, &log)
		if err != nil || code != c.code || !strings.Contains(log.String(), c.out) || strings.Contains(log.String(), "not-reached") || strings.Contains(log.String(), "hunter2") {
			t.Fatalf("%s: code=%d err=%v log=%q", c.name, code, err, log.String())
		}
		if !strings.Contains(log.String(), "after-ran") {
			t.Fatalf("%s: after_script did not run: %q", c.name, log.String())
		}
		if n := leftovers(t, d, fmt.Sprint(id)); n != 0 {
			t.Fatalf("%s: %d containers left", c.name, n)
		}
	}
}

func TestDockerCloneFailureCleans(t *testing.T) {
	d := newTestDocker(t)
	var log bytes.Buffer
	_, err := d.Run(context.Background(), dockerJob(900001, "echo hi"), &log) // unreachable clone URL
	if err == nil || !strings.Contains(err.Error(), "clone failed") || strings.Contains(log.String(), "tok3n") {
		t.Fatalf("err=%v log=%s", err, log.String())
	}
	if n := leftovers(t, d, "900001"); n != 0 {
		t.Fatalf("%d containers left", n)
	}
}

func TestDockerCancelCleans(t *testing.T) {
	d := newTestDocker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	j := dockerJob(900002, "sleep 60")
	j.CloneURL = ""
	_, err := d.Run(ctx, j, &bytes.Buffer{})
	if err == nil {
		t.Fatal("expected error")
	}
	cli, _ := d.client()
	if n := leftovers(t, d, "900002"); n != 0 {
		t.Fatalf("%d containers left", n)
	}
	if nets, _ := cli.NetworkList(context.Background(), network.ListOptions{Filters: filters.NewArgs(filters.Arg("name", "gitpit-job-900002"))}); len(nets) != 0 {
		t.Fatal("network left")
	}
}
