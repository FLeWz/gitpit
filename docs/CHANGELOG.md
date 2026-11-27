# Changelog

## Milestone 1: Skeleton
- Env config (`internal/config`), pgx pool + embedded numbered migrations under advisory lock (`internal/db`), `/healthz`, security headers.
- Dockerfile, compose, Makefile (`make test` starts a throwaway Postgres).
