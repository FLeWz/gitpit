// Package config parses GITPIT_* environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

type Config struct {
	DataDir            string
	DatabaseURL        string
	DBMaxConns         int
	HTTPAddr           string
	SSHAddr            string // empty = SSH off
	BaseURL            string
	SSHHost            string
	SSHPortPublic      string
	Secret             string // empty = generated and stored in DB on first run
	BuiltinRunner      string
	RunnerConcur       int
	DockerHost         string
	VMEnabled          bool
	ImportAllowPrivate bool   // GITPIT_IMPORT_ALLOW_PRIVATE
	PagesDomain        string // GITPIT_PAGES_DOMAIN: Pages host mode <owner>.<domain>; "" = path mode only
	LogLevel           slog.Level

	TrustedProxies []netip.Prefix // GITPIT_TRUSTED_PROXIES; forwarding headers are honoured only from these peers
}

// Load reads config through lookup (os.LookupEnv in production).
func Load(lookup func(string) (string, bool)) (*Config, error) {
	// str: unset or empty -> def.
	str := func(k, def string) string {
		if v, _ := lookup(k); v != "" {
			return v
		}
		return def
	}
	c := &Config{
		DataDir:       str("GITPIT_DATA_DIR", "/data"),
		DatabaseURL:   str("GITPIT_DATABASE_URL", ""),
		HTTPAddr:      str("GITPIT_HTTP_ADDR", ":3000"),
		BaseURL:       strings.TrimRight(str("GITPIT_BASE_URL", "http://localhost:3000"), "/"),
		SSHPortPublic: str("GITPIT_SSH_PORT_PUBLIC", "2222"),
		Secret:        str("GITPIT_SECRET", ""),
		BuiltinRunner: str("GITPIT_BUILTIN_RUNNER", "docker"),
		DockerHost:    str("GITPIT_DOCKER_HOST", "unix:///var/run/docker.sock"),
	}
	// Explicitly set-but-empty SSH addr means "off".
	if v, ok := lookup("GITPIT_SSH_ADDR"); ok {
		c.SSHAddr = v
	} else {
		c.SSHAddr = ":2222"
	}
	if c.DatabaseURL == "" {
		return nil, errors.New("GITPIT_DATABASE_URL is required")
	}
	var err error
	if c.DBMaxConns, err = intVar(lookup, "GITPIT_DB_MAX_CONNS", 10); err != nil {
		return nil, err
	}
	if c.RunnerConcur, err = intVar(lookup, "GITPIT_RUNNER_CONCURRENCY", 2); err != nil {
		return nil, err
	}
	if v, _ := lookup("GITPIT_VM_ENABLED"); v != "" {
		if c.VMEnabled, err = strconv.ParseBool(v); err != nil {
			return nil, fmt.Errorf("GITPIT_VM_ENABLED: %w", err)
		}
	}
	if c.TrustedProxies, err = ParsePrefixes(str("GITPIT_TRUSTED_PROXIES", "")); err != nil {
		return nil, fmt.Errorf("GITPIT_TRUSTED_PROXIES: %w", err)
	}
	if v, _ := lookup("GITPIT_IMPORT_ALLOW_PRIVATE"); v != "" {
		if c.ImportAllowPrivate, err = strconv.ParseBool(v); err != nil {
			return nil, fmt.Errorf("GITPIT_IMPORT_ALLOW_PRIVATE: %w", err)
		}
	}
	if err = c.LogLevel.UnmarshalText([]byte(str("GITPIT_LOG_LEVEL", "info"))); err != nil {
		return nil, fmt.Errorf("GITPIT_LOG_LEVEL: %w", err)
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("GITPIT_BASE_URL %q is not a valid URL", c.BaseURL)
	}
	if c.PagesDomain = strings.ToLower(strings.Trim(str("GITPIT_PAGES_DOMAIN", ""), ".")); c.PagesDomain != "" {
		if !domainRe.MatchString(c.PagesDomain) || c.PagesDomain == u.Hostname() {
			return nil, fmt.Errorf("GITPIT_PAGES_DOMAIN %q must be a bare host name (no scheme/port) different from the GITPIT_BASE_URL host", c.PagesDomain)
		}
	}
	c.SSHHost = str("GITPIT_SSH_HOST", u.Hostname())
	return c, nil
}

var domainRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

func FromEnv() (*Config, error) { return Load(os.LookupEnv) }

func intVar(lookup func(string) (string, bool), k string, def int) (int, error) {
	v, _ := lookup(k)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s must be a positive integer, got %q", k, v)
	}
	return n, nil
}
