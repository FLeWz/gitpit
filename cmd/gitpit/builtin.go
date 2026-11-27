package main

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"

	"gitpit/internal/api"
	"gitpit/internal/config"
	"gitpit/internal/runner"
	"gitpit/internal/runnerclient"
	"gitpit/internal/settings"
)

// startBuiltinRunner launches the in-process runner (GITPIT_BUILTIN_RUNNER = docker | vm | docker,vm | off).
// It talks to this server over loopback HTTP, i.e. through the same protocol as a remote runner.
func startBuiltinRunner(ctx context.Context, cfg *config.Config, a *api.API) {
	var cands []runner.Executor
	work, artifacts := filepath.Join(cfg.DataDir, "ci", "work"), filepath.Join(cfg.DataDir, "ci", "run-artifacts")
	tcg := false // read once at start: changing vm_allow_tcg needs a restart
	if st, err := settings.Get(ctx, a.CI.DB); err == nil {
		tcg = st.VMAllowTCG
	}
	for _, name := range strings.Split(strings.ToLower(cfg.BuiltinRunner), ",") {
		switch strings.TrimSpace(name) {
		case "docker":
			cands = append(cands, runner.NewDocker(runner.DockerConfig{Host: cfg.DockerHost,
				CacheDir: filepath.Join(cfg.DataDir, "ci", "cache"), ArtifactDir: artifacts}))
		case "vm":
			if cfg.VMEnabled {
				cands = append(cands, runner.NewVM(runner.VMConfig{ImagesDir: filepath.Join(cfg.DataDir, "vm", "images"),
					WorkDir: filepath.Join(cfg.DataDir, "vm", "run"), AllowTCG: tcg}))
			} else {
				slog.Warn("built-in vm runner requested but GITPIT_VM_ENABLED is not set; vm executor disabled")
			}
		case "", "off":
		default:
			slog.Warn("unknown GITPIT_BUILTIN_RUNNER entry ignored", "entry", name)
		}
	}
	if len(cands) == 0 {
		return
	}
	execs := runnerclient.AvailableExecutors(ctx, cands) // warns once per unavailable executor, never fatal
	if len(execs) == 0 {
		slog.Warn("built-in runner disabled: no executor available; CI jobs wait for a remote gitpit-runner")
		return
	}
	for _, d := range []string{work, artifacts} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			slog.Error("built-in runner", "err", err)
			return
		}
	}
	go func() {
		if err := a.RunBuiltin(ctx, ctx, loopbackURL(cfg.HTTPAddr), execs, cfg.RunnerConcur, work, artifacts); err != nil {
			slog.Error("built-in runner stopped", "err", err)
		}
	}()
	slog.Info("built-in runner started", "concurrency", cfg.RunnerConcur)
}

// loopbackURL turns a listen address (":3000", "0.0.0.0:3000", "[::]:3000") into a dialable URL.
func loopbackURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://127.0.0.1:3000"
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}
