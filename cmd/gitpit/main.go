// Command gitpit is the server binary: web, git HTTP/SSH, scheduler, built-in runner.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"gitpit/internal/api"
	"gitpit/internal/auth"
	"gitpit/internal/ci"
	"gitpit/internal/config"
	"gitpit/internal/db"
	"gitpit/internal/githook"
	"gitpit/internal/gitssh"
	"gitpit/internal/web"
)

func main() {
	// Hooks run inside git: no config/DB-pool setup, minimal startup.
	if len(os.Args) > 1 && os.Args[1] == "hook" {
		os.Exit(githook.Run(os.Args[2:], os.Stdin, os.Stdout, os.Stderr, os.Getenv))
	}
	healthcheck := flag.Bool("healthcheck", false, "probe /healthz on the local HTTP port and exit")
	flag.Parse()

	cfg, err := config.FromEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(2)
	}
	if *healthcheck {
		os.Exit(probe(cfg.HTTPAddr))
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel})))
	if err := run(cfg); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(cfg *config.Config) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, cfg.DatabaseURL, cfg.DBMaxConns)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		return err
	}

	secret, err := auth.LoadSecret(ctx, pool, cfg.Secret)
	if err != nil {
		return fmt.Errorf("load secret: %w", err)
	}
	setup, err := auth.NewSetup(ctx, pool, cfg.BaseURL)
	if err != nil {
		return fmt.Errorf("bootstrap: %w", err)
	}
	web := web.NewServer(pool, web.Options{BaseURL: cfg.BaseURL, Setup: setup, Secret: secret,
		DataDir: cfg.DataDir, SSHHost: cfg.SSHHost, SSHPort: cfg.SSHPortPublic, TrustedProxies: cfg.TrustedProxies, PagesDomain: cfg.PagesDomain})

	if err := web.Repos.RecoverImports(ctx); err != nil {
		return fmt.Errorf("recover imports: %w", err)
	}
	if err := web.Repos.EnsureHooks(ctx); err != nil {
		slog.Warn("refresh repo hooks", "err", err)
	}
	web.CI = ci.NewStore(pool, web.Repos, secret, cfg.BaseURL)
	web.CI.Registry = web.Registry
	capi := &api.API{CI: web.CI}
	capi.Routes(web.Mux)
	go web.CI.Run(ctx)                    // LISTEN loop, pipeline triggers, scheduler, retention cleanup
	go web.Registry.Run(ctx)              // stale upload + unreferenced blob cleanup
	go web.Codenav.Run(ctx)               // symbol indexer (1 low-priority worker)
	go startBuiltinRunner(ctx, cfg, capi) // executor probes may take a few seconds

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           web.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errc := make(chan error, 2)
	go func() { errc <- srv.ListenAndServe() }()
	if cfg.SSHAddr != "" {
		ssh := &gitssh.Server{Store: web.Repos}
		go func() { errc <- ssh.ListenAndServe(ctx, cfg.SSHAddr) }()
		slog.Info("ssh listening", "addr", cfg.SSHAddr)
	}
	slog.Info("listening", "addr", cfg.HTTPAddr, "base_url", cfg.BaseURL)

	select {
	case err := <-errc:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

// probe is the container HEALTHCHECK (alpine has no curl by default).
func probe(addr string) int {
	if len(addr) > 0 && addr[0] == ':' {
		addr = "127.0.0.1" + addr
	}
	c := http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://" + addr + "/healthz")
	if err != nil {
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
