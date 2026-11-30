// Package settings is the typed view of the instance key/value `settings` table.
// Key names are documented in docs/SETTINGS.md; other packages read the same keys.
package settings

import (
	"context"
	"strconv"

	"gitpit/internal/user"
)

type Settings struct {
	AllowUserInvites   bool // allow_user_invites
	AllowAnonymousRead bool // allow_anonymous_read
	AllowAnonymousMRs  bool // allow_anonymous_merge_requests
	AnonMaxPushBytes   int  // anon_mr_max_push_bytes
	AnonMaxPerIPHour   int  // anon_mr_max_per_ip_hour
	AnonMaxOpenPerRepo int  // anon_mr_max_open_per_repo
	CIRetentionDays    int  // ci_retention_days
	CIJobMemoryMB      int  // ci_job_memory_mb
	CIJobCPUs          int  // ci_job_cpus
	VMAllowTCG         bool // vm_allow_tcg
	RegistryQuotaMB    int  // registry_quota_mb: per-repo image storage, 0 = unlimited
	PagesEnabled       bool // pages_enabled: master switch for Pages (default off)
}

// Defaults are used for every key that is missing or unparsable.
func Defaults() Settings {
	return Settings{AnonMaxPushBytes: 10 << 20, AnonMaxPerIPHour: 5, AnonMaxOpenPerRepo: 20,
		CIRetentionDays: 90, CIJobMemoryMB: 2048, CIJobCPUs: 2}
}

type intField struct {
	key      string
	p        func(*Settings) *int
	min, max int
	label    string
}

var intFields = []intField{
	{"anon_mr_max_push_bytes", func(s *Settings) *int { return &s.AnonMaxPushBytes }, 1024, 1 << 30, "anonymous push size limit (bytes)"},
	{"anon_mr_max_per_ip_hour", func(s *Settings) *int { return &s.AnonMaxPerIPHour }, 1, 10000, "anonymous MRs per IP per hour"},
	{"anon_mr_max_open_per_repo", func(s *Settings) *int { return &s.AnonMaxOpenPerRepo }, 1, 100000, "open anonymous MRs per repo"},
	{"ci_retention_days", func(s *Settings) *int { return &s.CIRetentionDays }, 1, 36500, "CI retention (days)"},
	{"ci_job_memory_mb", func(s *Settings) *int { return &s.CIJobMemoryMB }, 64, 1 << 20, "CI job memory (MB)"},
	{"ci_job_cpus", func(s *Settings) *int { return &s.CIJobCPUs }, 1, 256, "CI job CPUs"},
	{"registry_quota_mb", func(s *Settings) *int { return &s.RegistryQuotaMB }, 0, 1 << 30, "registry quota per repository (MB)"},
}

type boolField struct {
	key string
	p   func(*Settings) *bool
}

var boolFields = []boolField{
	{"allow_user_invites", func(s *Settings) *bool { return &s.AllowUserInvites }},
	{"allow_anonymous_read", func(s *Settings) *bool { return &s.AllowAnonymousRead }},
	{"allow_anonymous_merge_requests", func(s *Settings) *bool { return &s.AllowAnonymousMRs }},
	{"vm_allow_tcg", func(s *Settings) *bool { return &s.VMAllowTCG }},
	{"pages_enabled", func(s *Settings) *bool { return &s.PagesEnabled }},
}

// Get loads all settings in one query; missing or out-of-range values fall back to defaults.
func Get(ctx context.Context, db user.DBTX) (Settings, error) {
	s := Defaults()
	rows, err := db.Query(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	kv := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return s, err
		}
		kv[k] = v
	}
	if err := rows.Err(); err != nil {
		return s, err
	}
	for _, f := range boolFields {
		if v, ok := kv[f.key]; ok {
			*f.p(&s) = v == "true"
		}
	}
	for _, f := range intFields {
		if n, err := strconv.Atoi(kv[f.key]); err == nil && n >= f.min && n <= f.max {
			*f.p(&s) = n
		}
	}
	return s, nil
}

// Validate returns a user.InvalidError naming the first out-of-range field.
func (s Settings) Validate() error {
	for _, f := range intFields {
		if n := *f.p(&s); n < f.min || n > f.max {
			return user.InvalidError(f.label + " must be between " + strconv.Itoa(f.min) + " and " + strconv.Itoa(f.max))
		}
	}
	return nil
}

// Save validates and writes every key in one statement.
func Save(ctx context.Context, db user.DBTX, s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	var keys, vals []string
	for _, f := range boolFields {
		keys, vals = append(keys, f.key), append(vals, strconv.FormatBool(*f.p(&s)))
	}
	for _, f := range intFields {
		keys, vals = append(keys, f.key), append(vals, strconv.Itoa(*f.p(&s)))
	}
	_, err := db.Exec(ctx, `INSERT INTO settings (key,value) SELECT * FROM unnest($1::text[], $2::text[])
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, keys, vals)
	return err
}
