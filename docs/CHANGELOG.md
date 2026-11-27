# Changelog

## Milestone 1: Skeleton
- Env config (`internal/config`), pgx pool + embedded numbered migrations under advisory lock (`internal/db`), `/healthz`, security headers.
- Dockerfile, compose, Makefile (`make test` starts a throwaway Postgres).

## Milestone 2: Auth
- Migration 0002: users, sessions, invites, password_resets, pats. `internal/user` (model/queries), `internal/auth` (argon2id, DB sessions + CSRF middleware, invites, reset links, PATs, token-bucket limiter, bootstrap setup token, secret in settings).
- Web: `/setup?token=`, `/login`, `/logout`, `/invite/<token>`, `/reset/<token>`, `/settings/{password,tokens,sessions}`, `/admin/users`, `/admin/invites` (also usable by non-admins when `allow_user_invites` is on). Shared `layout.html`, `app.css`, vendored htmx.
- API for later milestones: `auth.UserFrom(ctx)`, `auth.SessionFrom`, `auth.AuthenticatePAT`, `web.Server.{Mux,Render,RequireUser,RequireAdmin}`, `db.TestPool`.
- Limits: rate limiter keys on the TCP peer (X-Forwarded-For not trusted); CSRF is enforced only when a session cookie is present (login itself has no CSRF token, SameSite=Lax cookie).
