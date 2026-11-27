// Command gitpit-runner polls a gitpit server for CI jobs and runs them (docs/RUNNER-PROTOCOL.md).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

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
	execs := availableExecutors(stop, cands)
	if len(execs) == 0 {
		fatal(errors.New("no executor available"))
	}
	names := make([]string, 0, len(execs))
	for n := range execs {
		names = append(names, n)
	}
	sort.Strings(names)

	c := &runnerclient.Client{BaseURL: *url}
	if err := ensureToken(stop, c, *state, *regTok, *name, splitTags(*tags), names); err != nil {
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
	(&Agent{Client: c, Executors: execs, Concurrency: *conc, WorkDir: work, ArtifactDir: artDir}).Run(stop, kill)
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

// availableExecutors keeps executors whose Available check passes; others get one warning.
func availableExecutors(ctx context.Context, cands []runner.Executor) map[string]runner.Executor {
	out := map[string]runner.Executor{}
	for _, e := range cands {
		c, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := e.Available(c)
		cancel()
		if err != nil {
			slog.Warn("executor unavailable, not advertising", "executor", e.Name(), "err", err)
			continue
		}
		out[e.Name()] = e
	}
	return out
}

// ensureToken loads the stored runner token or registers once and stores it (0600).
func ensureToken(ctx context.Context, c *runnerclient.Client, stateDir, regToken, name string, tags, execs []string) error {
	file := filepath.Join(stateDir, "runner-token")
	if b, err := os.ReadFile(file); err == nil && strings.TrimSpace(string(b)) != "" {
		c.Token = strings.TrimSpace(string(b))
		return nil
	}
	if regToken == "" {
		return errors.New("no stored runner token and no registration token given")
	}
	var tok string
	err := runnerclient.Retry(ctx, 0, time.Second, time.Minute, func() (err error) {
		tok, err = c.Register(ctx, regToken, name, tags, execs)
		if err != nil {
			slog.Warn("register failed", "err", err)
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("register: %w", err)
	}
	return os.WriteFile(file, []byte(tok+"\n"), 0o600)
}
