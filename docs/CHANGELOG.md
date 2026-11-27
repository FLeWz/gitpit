# Changelog

## Milestone 1: Skeleton
- Env config (`internal/config`), pgx pool + embedded numbered migrations under advisory lock (`internal/db`), `/healthz`, security headers.
- Dockerfile, compose, Makefile (`make test` starts a throwaway Postgres).

## Milestone 2: Auth
- Migration 0002: users, sessions, invites, password_resets, pats. `internal/user` (model/queries), `internal/auth` (argon2id, DB sessions + CSRF middleware, invites, reset links, PATs, token-bucket limiter, bootstrap setup token, secret in settings).
- Web: `/setup?token=`, `/login`, `/logout`, `/invite/<token>`, `/reset/<token>`, `/settings/{password,tokens,sessions}`, `/admin/users`, `/admin/invites` (also usable by non-admins when `allow_user_invites` is on). Shared `layout.html`, `app.css`, vendored htmx.
- API for later milestones: `auth.UserFrom(ctx)`, `auth.SessionFrom`, `auth.AuthenticatePAT`, `web.Server.{Mux,Render,RequireUser,RequireAdmin}`, `db.TestPool`.
- Limits: rate limiter keys on the TCP peer (X-Forwarded-For not trusted); CSRF is enforced only when a session cookie is present (login itself has no CSRF token, SameSite=Lax cookie).

## Milestone 8: Remote runner
- `internal/runnerclient`: protocol client (`Client.{Register,RequestJob,UpdateJob,PatchTrace,UploadArtifacts,DownloadDependencyArtifacts}`), `JobPayload` + `ToJob`, `Retry` with exponential backoff. Wire format in `docs/RUNNER-PROTOCOL.md`.
- `cmd/gitpit-runner`: registers once (token stored in `<state-dir>/runner-token`), worker pool, masked + chunked trace streaming, 20 s heartbeat that kills the job on cancel, artifact upload, graceful SIGTERM. Unavailable executors are warned about once and not advertised.
- Dockerfile: new `runner` target (placed before `runtime`, which stays last).
- Limits: server side not built yet; no trace resync on offset mismatch; exits if no executor is available.

## Milestone 3: Repos core
- Migration 0003: `repos`, `repo_collaborators`. `internal/repo`: `Store{DB, Root}` (Create/Get/ListForUser/Delete/Rename/Transfer/SetArchived/UpdateSettings/collaborators), name validation, and the one permission function `repo.Can(user, repo, Read|Write|Admin|Owner)`. Bare repos live at `<DataDir>/repos/<owner>/<name>.git`; create sets `receive.procReceiveRefs=refs/for`, `receive.advertisePushOptions` and installs `pre-receive`/`post-receive`/`proc-receive` hooks that exec `gitpit hook <name>` (silently skipped when the binary isn't on PATH, e.g. in tests; override with `GITPIT_BIN`).
- `internal/githttp`: `git http-backend` via CGI at `/<owner>/<repo>.git/{info/refs,git-upload-pack,git-receive-pack}`. Basic auth = username + PAT only (`repo:read` fetch, `repo:write` push and fetch). Anonymous fetch only for public repos with instance setting `allow_anonymous_read`; anonymous push is always rejected (until M10b). Chunked push bodies are spooled to `<DataDir>/tmp` (http-backend needs Content-Length).
- `internal/githook`: `gitpit hook ...` is dispatched in `main` before config/DB load. `post-receive` sets `pushed_at` via `GITPIT_DATABASE_URL`; `pre-receive`/`proc-receive` are stubs (TODO milestone 10). Hook env: `GITPIT_REPO_ID`, `GITPIT_USER_ID` (empty = anonymous), `GITPIT_USERNAME`, `GITPIT_VIA=http|ssh`, `GITPIT_DATABASE_URL`.
- Web: `/` = own profile (initials avatar, repo list with search/sort/visibility filter), `/<user>`, `/new`, `/<owner>/<repo>` (clone URLs + empty-repo help; browse is M4), `/<owner>/<repo>/settings` (general, archive, rename, transfer, delete with typed confirmation) and `/settings/collaborators`. All `/<owner>/...` paths go through one catch-all (`dispatch`) because ServeMux can't mix `/{owner}/{repo}` with `/static/`; add repo pages with `s.RepoMux.HandleFunc("GET /tree/{ref}/{path...}", ...)`, read the repo with `RepoFrom(r)`, gate writes with `s.RequireRepo(repo.Write, h)`. Private/missing repos both 404.
- Limits: no bio field on profiles; no admin UI for `allow_anonymous_read` yet (set via `auth.SetSetting`); deleting a user cascades repo rows but leaves their dirs on disk (cleaned if the name is re-created); git auth failures aren't rate-limited; import-from-URL is M12.

## Milestone 5: SSH
- Migration 0004: `ssh_keys` (SHA256 fingerprint unique). `auth.{ParseSSHKey,AddSSHKey,ListSSHKeys,DeleteSSHKey,UserBySSHKey,TouchSSHKey}`: one key per line, no options, RSA >= 2048, duplicates rejected globally.
- Web: `/settings/ssh-keys` (list/add/delete) + settings tab.
- `internal/gitssh.Server{Store, MaxSessions}.{ListenAndServe,Serve}(ctx, ...)`: gliderlabs/ssh, ed25519 host key at `<DataDir>/ssh/host_ed25519` (0600, created on first start), public-key auth only (disabled users rejected, re-checked per command), only `git-upload-pack|git-receive-pack '<owner>/<repo>[.git]'`, no shell/pty/env, `repo.Can` (invisible and missing repos give the same "repository not found"), hook env with `GITPIT_VIA=ssh`, bounded concurrency (32 git commands, extras refused), updates `last_used_at`. Started from `main` when `GITPIT_SSH_ADDR` is non-empty; stops with the signal context.
- Limits: no auth-failure rate limiting, no per-session timeout/idle limit, no SSH certificates, host key is not shown in the UI.

## Milestone 4: Browse
- `internal/web/browse*.go` + `browse_*.html`: repo home (tree with last-commit column, README via goldmark + bluemonday, clone URLs, empty-repo help), `tree|blob|raw|blame|commits/<ref>[/<path>]`, `commit/<sha>` (unified/split via `?view=split`, 3000-line cap note, binary flag), `branches`, `tags`, `compare/<a>...<b>` (diff from merge base; `compare/?a=&b=` form), ref dropdown, breadcrumbs. Refs with slashes: longest existing branch/tag prefix wins, else a leading sha.
- Highlighting: chroma classes, stylesheet generated at `/static/chroma.css` (light + dark). Line anchors `#L10-L20` via `static/browse.js`. Files >1 MB/binary: no highlight, "view raw". Raw: `text/plain` (images by type), `attachment` for html/svg/xml, `nosniff`, sandbox CSP.
- Code-nav hook: `renderBlob(lines, lang, symbols map[string]bool)` in `browse_blob.go`; `blob()` passes nil today, wrap target is `<a class="sym" data-sym=NAME>`.
- Add a page: `s.RepoMux.HandleFunc(...)` in `browseRoutes` with `s.browse(withPath, handler)`.
- Limits: README relative links/images not rewritten; compare shows no commit list; blame is unhighlighted; latest-pipeline badge left to CI.

## Milestone 10a: Issues
- Migration 0006: `repo_counters(repo_id, kind, next)` (per-repo number sequences; allocate with `issue.NextNumber(ctx, tx, repoID, kind)` inside the inserting tx — merge requests reuse it with kind `"mr"`), `issues` (generated `tsvector` + GIN), `issue_comments`, `labels`, `issue_labels`; every FK and list filter indexed.
- `internal/issue`: `Store{DB}` with Create/Get/List (2 queries per page: tab counts + page with labels, assignee, comment count inline)/Update/Close/Reopen/SetAssignee/Assignable, comments (Add/Edit/Delete, author or repo admin), labels (Create/Update/Delete/Attach/Detach, write access). Permissions enforced in the package (`ErrForbidden`/`ErrNotFound`): any logged-in reader may open issues and comment; author or write may edit/close; assignee + labels need write; archived or `issues_enabled=false` blocks all mutations.
- `issue.RenderMarkdown(src) template.HTML` (goldmark GFM, raw HTML dropped, bluemonday UGC) and `RenderMarkdownIn(src, issuesURL)` which also links `#123`.
- Web: `/<o>/<r>/issues` (filters, search, open/closed tabs, paging), `/issues/new`, `/issues/{n}` (edit, close/reopen, assignee, labels, comments), `/labels`. Issues off -> 404. "Issues" link added to `repotabs` when enabled.
- Limits: the Issues tab has no open-count badge (counts are on the list page); title search uses `english` stemming and PG drops `<tag>`-like tokens; `#123` links are not suppressed inside markdown link text; deleting a user deletes their issues/comments.

## Milestone 6b/7: CI server (no pipelines UI yet)
- Migration 0005: `pipelines`, `jobs`, `runners`, `runner_registration_tokens`, `ci_variables`, `pipeline_triggers` (all FK/filter columns indexed).
- `internal/ci` (`Store`, built with `ci.NewStore`, exposed as `web.CI`): `CreatePipeline/Create` (reads `.gitpit-ci.yml` at the sha, all §11.1 `CI_*` variables; config errors become a failed pipeline carrying the message; `ErrNoPipeline` when there is no file / nothing matches), `RunManual`, trigger processing, scheduler (`Eval`/`Tick`: stages, `needs`, manual, `allow_failure`, `retry`, runner_lost after 2 min, cancel flag), `Claim`/`WaitClaim` (`FOR UPDATE SKIP LOCKED`, tag/executor/repo-scope match, one shared LISTEN connection), variables (AES-GCM, key = HKDF(`GITPIT_SECRET`)), runner + registration token management, logs (`/data/ci/logs/<id>.log`, `LogReader.ReadFrom(offset,max)`), artifacts (`/data/ci/artifacts/<id>/artifacts.zip`), retention (`ci_retention_days` setting, default 90, daily).
- Push triggers: `post-receive` inserts `pipeline_triggers` rows + `NOTIFY gitpit_pipelines`; the server consumes them (branches and tags; deletions and `refs/for/*` are ignored).
- `internal/api`: runner protocol at `/api/v1/...` exactly as in `docs/RUNNER-PROTOCOL.md`; `API.RunBuiltin` is the in-process runner. `cmd/gitpit` starts it per `GITPIT_BUILTIN_RUNNER` / `GITPIT_RUNNER_CONCURRENCY` and reaches the server over loopback HTTP (same client as a remote runner). Missing docker socket: one warning, executor not advertised.
- `internal/githttp`: Basic auth user `gitpit-ci-token` + job token = fetch-only access to the job's own repo while the job is `running`.
- `runnerclient.Agent` (+ `AvailableExecutors`, `EnsureToken`) moved out of `cmd/gitpit-runner` so the server can reuse it.
- Secrets: masked/protected repo variables are injected only when the job is claimed; protected ones only on the default branch; `NewPipeline.Untrusted` pipelines (anonymous MRs, hook for the MR milestone) get none. Server also masks traces per chunk.
- Limits: manual jobs start as `manual` from the start (play checks dependencies); YAML-variable references to secret repo variables work, but `rules:if` on them sees a placeholder; `CI_JOB_TOKEN`/clone URL use `GITPIT_BASE_URL`, so the built-in docker runner needs a base URL reachable from containers; trace masking is per chunk (runner masks across chunks); resource limits are executor defaults (no instance setting yet); runner `version` is not sent by the current client.
