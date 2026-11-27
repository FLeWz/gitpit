// Command gitpit-runner polls a gitpit server for CI jobs and runs them (docs/RUNNER-PROTOCOL.md).
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"gitpit/internal/runner"
	"gitpit/internal/runnerclient"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	host, _ := os.Hostname()
	var (
		url    = flag.String("url", env("GITPIT_URL", ""), "gitpit server base URL (GITPIT_URL)")
		regTok = flag.String("registration-token", env("GITPIT_REGISTRATION_TOKEN", ""), "registration token, only needed on first start (GITPIT_REGISTRATION_TOKEN)")
		name   = flag.String("name", env("GITPIT_RUNNER_NAME", host), "runner name (GITPIT_RUNNER_NAME)")
		tags   = flag.String("tags", env("GITPIT_RUNNER_TAGS", ""), "comma-separated tags (GITPIT_RUNNER_TAGS)")
		conc   = flag.Int("concurrency", 1, "parallel jobs")
		docker = flag.Bool("docker", true, "enable docker executor")
		vm     = flag.Bool("vm", false, "enable vm executor")
		vmImgs = flag.String("vm-images-dir", env("GITPIT_VM_IMAGES_DIR", ""), "directory with <name>.qcow2 base images")
		state  = flag.String("state-dir", env("GITPIT_RUNNER_DIR", "/data"), "dir for the stored runner token, caches and artifacts (GITPIT_RUNNER_DIR)")
	)
	flag.Parse()
	if *url == "" {
		fatal(errors.New("GITPIT_URL / -url is required"))
	}
	if err := os.MkdirAll(*state, 0o700); err != nil {
		fatal(err)
	}
	artDir := filepath.Join(*state, "artifacts")
	work := filepath.Join(*state, "work")
	for _, d := range []string{artDir, work} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			fatal(err)
		}
	}

	stop, stopCancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stopCancel()

	var cands []runner.Executor
	if *docker {
		cands = append(cands, runner.NewDocker(runner.DockerConfig{CacheDir: filepath.Join(*state, "cache"), ArtifactDir: artDir}))
	}
	if *vm {
		cands = append(cands, runner.NewVM(runner.VMConfig{ImagesDir: *vmImgs, WorkDir: work}))
	}
	execs := runnerclient.AvailableExecutors(stop, cands)
	if len(execs) == 0 {
		fatal(errors.New("no executor available"))
	}
	names := make([]string, 0, len(execs))
	for n := range execs {
		names = append(names, n)
	}
	sort.Strings(names)

	c := &runnerclient.Client{BaseURL: *url}
	if err := runnerclient.EnsureToken(stop, c, *state, *regTok, *name, splitTags(*tags), names); err != nil {
		fatal(err)
	}

	// First signal: stop polling and let jobs finish. Second: kill them.
	kill, killCancel := context.WithCancel(context.Background())
	defer killCancel()
	go func() {
		<-stop.Done()
		stopCancel() // restore default signal handling: a second SIGTERM kills the process
		slog.Info("shutting down; waiting for running jobs")
	}()
	slog.Info("runner started", "name", *name, "executors", names, "concurrency", *conc)
	(&runnerclient.Agent{Client: c, Executors: execs, Concurrency: *conc, WorkDir: work, ArtifactDir: artDir}).Run(stop, kill)
}

func fatal(err error) {
	slog.Error("gitpit-runner", "err", err)
	os.Exit(1)
}

func splitTags(s string) []string {
	var out []string
	for _, t := range strings.Split(s, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}
