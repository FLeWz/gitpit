package config

import "testing"

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestLoad(t *testing.T) {
	db := "postgres://x@db/x"
	tests := []struct {
		name    string
		env     map[string]string
		wantErr bool
		check   func(*Config) bool
	}{
		{"missing db", map[string]string{}, true, nil},
		{"defaults", map[string]string{"GITPIT_DATABASE_URL": db}, false, func(c *Config) bool {
			return c.DataDir == "/data" && c.HTTPAddr == ":3000" && c.SSHAddr == ":2222" &&
				c.DBMaxConns == 10 && c.SSHHost == "localhost" && c.BuiltinRunner == "docker"
		}},
		{"ssh off", map[string]string{"GITPIT_DATABASE_URL": db, "GITPIT_SSH_ADDR": ""}, false, func(c *Config) bool { return c.SSHAddr == "" }},
		{"ssh host from base url", map[string]string{"GITPIT_DATABASE_URL": db, "GITPIT_BASE_URL": "https://git.example.com/"}, false, func(c *Config) bool {
			return c.SSHHost == "git.example.com" && c.BaseURL == "https://git.example.com"
		}},
		{"pages domain", map[string]string{"GITPIT_DATABASE_URL": db, "GITPIT_PAGES_DOMAIN": "Pages.Example.com."}, false, func(c *Config) bool { return c.PagesDomain == "pages.example.com" }},
		{"pages domain default off", map[string]string{"GITPIT_DATABASE_URL": db}, false, func(c *Config) bool { return c.PagesDomain == "" }},
		{"pages domain with scheme", map[string]string{"GITPIT_DATABASE_URL": db, "GITPIT_PAGES_DOMAIN": "https://pages.example.com"}, true, nil},
		{"pages domain with port", map[string]string{"GITPIT_DATABASE_URL": db, "GITPIT_PAGES_DOMAIN": "pages.example.com:3000"}, true, nil},
		{"pages domain = app host", map[string]string{"GITPIT_DATABASE_URL": db, "GITPIT_BASE_URL": "https://git.example.com", "GITPIT_PAGES_DOMAIN": "git.example.com"}, true, nil},
		{"bad conns", map[string]string{"GITPIT_DATABASE_URL": db, "GITPIT_DB_MAX_CONNS": "x"}, true, nil},
		{"bad level", map[string]string{"GITPIT_DATABASE_URL": db, "GITPIT_LOG_LEVEL": "loud"}, true, nil},
		{"bad base url", map[string]string{"GITPIT_DATABASE_URL": db, "GITPIT_BASE_URL": "nohost"}, true, nil},
		{"bad trusted proxies", map[string]string{"GITPIT_DATABASE_URL": db, "GITPIT_TRUSTED_PROXIES": "x"}, true, nil},
		{"trusted proxies", map[string]string{"GITPIT_DATABASE_URL": db, "GITPIT_TRUSTED_PROXIES": "172.16.0.0/12,192.168.1.1"}, false, func(c *Config) bool { return len(c.TrustedProxies) == 2 }},
		{"bad vm bool", map[string]string{"GITPIT_DATABASE_URL": db, "GITPIT_VM_ENABLED": "maybe"}, true, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Load(env(tc.env))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if err == nil && !tc.check(c) {
				t.Fatalf("unexpected config: %+v", c)
			}
		})
	}
}
