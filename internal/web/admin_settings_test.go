package web

import (
	"net/url"
	"strings"
	"testing"

	"gitpit/internal/settings"
)

func TestAdminSettingsAndStats(t *testing.T) {
	s, pool := setup(t, "http://x")
	addUser(t, pool, "root", "admin")
	addUser(t, pool, "bob", "user")
	anon := newClient(t, s.Handler())
	for _, p := range []string{"/admin/settings", "/admin/stats"} {
		if w := anon.do("GET", p, nil); w.Code != 303 {
			t.Fatalf("anon %s: %d", p, w.Code)
		}
	}
	bob := newClient(t, s.Handler())
	bob.login("bob", "password123")
	for _, p := range []string{"/admin/settings", "/admin/stats"} {
		if w := bob.do("GET", p, nil); w.Code != 403 {
			t.Fatalf("user %s: %d", p, w.Code)
		}
	}
	if w := bob.post("/admin/settings", nil); w.Code != 403 {
		t.Fatalf("user POST: %d", w.Code)
	}
	c := newClient(t, s.Handler())
	c.login("root", "password123")
	if w := c.do("GET", "/admin/settings", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `value="10485760"`) {
		t.Fatalf("settings page: %d", w.Code)
	}
	form := url.Values{"allow_anonymous_read": {"on"}, "anon_mr_max_push_bytes": {"2048"}, "anon_mr_max_per_ip_hour": {"3"},
		"anon_mr_max_open_per_repo": {"7"}, "ci_retention_days": {"0"}, "ci_job_memory_mb": {"512"}, "ci_job_cpus": {"1"}, "registry_quota_mb": {"5"}}
	if w := c.post("/admin/settings", form); w.Code != 422 {
		t.Fatalf("invalid retention: %d", w.Code)
	}
	form.Set("ci_retention_days", "14")
	if w := c.post("/admin/settings", form); w.Code != 200 {
		t.Fatalf("save: %d", w.Code)
	}
	got, _ := settings.Get(t.Context(), pool)
	if !got.AllowAnonymousRead || got.AllowAnonymousMRs || got.CIRetentionDays != 14 || got.AnonMaxOpenPerRepo != 7 || got.RegistryQuotaMB != 5 {
		t.Fatalf("saved: %+v", got)
	}
	if got.PagesEnabled {
		t.Fatal("pages_enabled must stay off unless ticked")
	}
	form.Set("pages_enabled", "on")
	if c.post("/admin/settings", form); true {
		if got, _ = settings.Get(t.Context(), pool); !got.PagesEnabled {
			t.Fatal("pages_enabled not saved")
		}
	}
	form.Set("ci_job_cpus", "abc")
	if w := c.post("/admin/settings", form); w.Code != 422 {
		t.Fatalf("non-numeric: %d", w.Code)
	}
	w := c.do("GET", "/admin/stats", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Goroutines") || !strings.Contains(w.Body.String(), "git version") {
		t.Fatalf("stats: %d %s", w.Code, w.Body.String())
	}
}

func TestImportFormAndStatusPage(t *testing.T) {
	s, pool := setup(t, "http://x")
	u := addUser(t, pool, "root", "admin")
	c := newClient(t, s.Handler())
	c.login("root", "password123")
	if w := c.post("/new", url.Values{"name": {"x"}, "import_url": {"file:///etc"}}); w.Code != 422 {
		t.Fatalf("file url: %d", w.Code)
	}
	pool.Exec(t.Context(), `INSERT INTO repos (owner_id,name,import_status) VALUES ($1,'imp','running')`, u.ID)
	w := c.do("GET", "/root/imp", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "import.js") {
		t.Fatalf("status page: %d", w.Code)
	}
}
