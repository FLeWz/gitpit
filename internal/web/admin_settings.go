package web

import (
	"net/http"
	"strconv"
	"strings"

	"gitpit/internal/settings"
	"gitpit/internal/user"
)

func (s *Server) adminSettingsRoutes() {
	s.Mux.HandleFunc("GET /admin/settings", s.RequireAdmin(func(w http.ResponseWriter, r *http.Request, u *user.User) {
		cur, err := settings.Get(r.Context(), s.Pool)
		if err != nil {
			s.Fail(w, r, err)
			return
		}
		s.Render(w, r, 200, "admin_settings", Page{Title: "Instance settings", Data: cur})
	}))
	s.Mux.HandleFunc("POST /admin/settings", s.RequireAdmin(s.adminSettingsSave))
	s.Mux.HandleFunc("GET /admin/stats", s.RequireAdmin(s.adminStats))
}

func (s *Server) adminSettingsSave(w http.ResponseWriter, r *http.Request, u *user.User) {
	f := func(k string) bool { return r.PostFormValue(k) == "on" }
	var bad string
	n := func(k string) int {
		v, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue(k)))
		if err != nil && bad == "" {
			bad = "numeric fields must be whole numbers"
		}
		return v
	}
	in := settings.Settings{AllowUserInvites: f("allow_user_invites"), AllowAnonymousRead: f("allow_anonymous_read"),
		AllowAnonymousMRs: f("allow_anonymous_merge_requests"), VMAllowTCG: f("vm_allow_tcg"), PagesEnabled: f("pages_enabled"),
		AnonMaxPushBytes: n("anon_mr_max_push_bytes"), AnonMaxPerIPHour: n("anon_mr_max_per_ip_hour"),
		AnonMaxOpenPerRepo: n("anon_mr_max_open_per_repo"), CIRetentionDays: n("ci_retention_days"),
		CIJobMemoryMB: n("ci_job_memory_mb"), CIJobCPUs: n("ci_job_cpus"), RegistryQuotaMB: n("registry_quota_mb")}
	err := settings.Save(r.Context(), s.Pool, in)
	if bad != "" {
		err = user.InvalidError(bad)
	}
	if msg, ok := inputErr(err); ok {
		s.Render(w, r, http.StatusUnprocessableEntity, "admin_settings", Page{Title: "Instance settings", Error: msg, Data: in})
		return
	}
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	s.Render(w, r, 200, "admin_settings", Page{Title: "Instance settings", Flash: "Settings saved.", Data: in})
}
