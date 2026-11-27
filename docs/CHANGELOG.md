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
