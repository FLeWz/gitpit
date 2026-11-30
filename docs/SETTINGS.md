# Instance settings (`settings` table, key/value text)

Typed access: `settings.Get(ctx, db)` / `settings.Save(ctx, db, s)` (`internal/settings`). Edited at `/admin/settings`.
Missing or invalid values fall back to the default.

| Key | Field | Default | Range |
|---|---|---|---|
| `allow_user_invites` | AllowUserInvites | false | `true`/`false` |
| `allow_anonymous_read` | AllowAnonymousRead | false | |
| `allow_anonymous_merge_requests` | AllowAnonymousMRs | false | |
| `anon_mr_max_push_bytes` | AnonMaxPushBytes | 10485760 | 1024..1 GiB |
| `anon_mr_max_per_ip_hour` | AnonMaxPerIPHour | 5 | 1..10000 |
| `anon_mr_max_open_per_repo` | AnonMaxOpenPerRepo | 20 | 1..100000 |
| `ci_retention_days` | CIRetentionDays | 90 | 1..36500 (read by `ci.Store.Cleanup`) |
| `ci_job_memory_mb` | CIJobMemoryMB | 2048 | 64..1048576 (job payload `memory_bytes`, read per claimed job) |
| `ci_job_cpus` | CIJobCPUs | 2 | 1..256 (job payload `cpus`, read per claimed job) |
| `registry_quota_mb` | RegistryQuotaMB | 0 | 0..1073741824 (0 = unlimited; image bytes linked to one repo, checked on push) |
| `vm_allow_tcg` | VMAllowTCG | false | read once at server start by the built-in VM executor (restart to apply) |
| `pages_enabled` | PagesEnabled | false | master switch for Pages (docs/PAGES.md); off = `/pages/...` and the pages domain answer 404; read on every request, effective at once |

Internal keys (not edited here): `secret`.
