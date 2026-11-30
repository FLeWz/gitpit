# Gitpit

A small, self-hosted git server with a GitHub-style web UI and GitLab-style CI pipelines. One Go binary, one Postgres, all state in two Docker volumes.

## Features

- **Repositories**: file browser with syntax highlighting, blame, commits, diffs, branches, tags, compare, README rendering (GFM tables, task lists). Private/public visibility, collaborators (read/write/admin), archive, rename, transfer, branch protection, import from URL.
- **Repo sidebar**: GitHub-style About column on the repo home: description, website, topics (searchable with `topic:`), licence, latest release, container images, top contributors and a language bar.
- **Code view**: full-width three-pane layout with a lazy file tree, the code, and a quick-jump outline of the file's functions, types and top-level constants. Clicking a symbol shows its definitions and references (tree-sitter, 12 languages).
- **Search**: global search bar (repos, code, symbols, issues, merge requests, users), always limited to what the viewer may read.
- **Issues and merge requests**: labels, assignees, markdown, inline review comments, approvals, merge / squash / rebase. Open an MR with a plain push: `git push origin HEAD:refs/for/<branch> -o topic=x -o title="..."`.
- **Releases**: a git tag with markdown notes and uploaded files, draft/pre-release, source zip/tar.gz, `releases/latest`; CI can upload assets with `curl` and a token ([docs/RELEASES.md](docs/RELEASES.md)).
- **Container registry**: every repo is a Docker/OCI image namespace (`docker push host/owner/repo:tag`), a Packages tab, CI variables `CI_REGISTRY*` and a `registry_push` keyword to publish an image tar from job artifacts ([docs/REGISTRY.md](docs/REGISTRY.md)).
- **Pages** (off by default): a repo admin publishes a branch/folder as a static website, served live from git at a public URL even for private repos (path mode, or `<owner>.pages.example.com` with `GITPIT_PAGES_DOMAIN`) ([docs/PAGES.md](docs/PAGES.md)).
- **Anonymous merge requests** (off by default): people without an account send a change with only `git push`, with edit token, limits and a moderation queue.
- **CI/CD**: `.gitpit-ci.yml` (GitLab-compatible subset), stages, `needs`, rules, artifacts, cache, services, manual jobs. Docker and QEMU/KVM executors, built-in runner or remote `gitpit-runner`, live logs. The supported keywords are documented at the bottom of every repo's **Pipelines** tab.
- **Users**: invite-only, admin/user roles, personal access tokens, SSH keys. Git over HTTPS accepts an access token or your account password; git over SSH is built in.
- **Admin**: instance settings, system stats, runners, users, invites.

## Quick start

```sh
git clone https://git.pecnik.dev/FLeWz/gitpit.git && cd gitpit    # or your own copy
cat > docker/.env <<EOF
PG_PASSWORD=$(openssl rand -hex 24)
GITPIT_SECRET=$(openssl rand -hex 32)
GITPIT_BASE_URL=https://git.example.com
DOCKER_GID=$(stat -c %g /var/run/docker.sock)
EOF
docker compose -f docker/docker-compose.yml up -d --build
docker compose -f docker/docker-compose.yml logs gitpit | grep setup   # one-time URL that creates the first admin
```

The web UI and git over HTTP listen on `:3000`, git over SSH on `:2222`. Put a TLS reverse proxy in front for production. See [docs/DEPLOY.md](docs/DEPLOY.md) for the proxy settings, Docker socket caveats and trusted proxies.

Back up with `pg_dump` plus a copy of the `/data` volume; nothing else holds state.

## Configuration

Environment variables only. The common ones:

| Variable | Default | Meaning |
|---|---|---|
| `GITPIT_DATABASE_URL` | required | Postgres 16+ connection URL |
| `GITPIT_BASE_URL` | `http://localhost:3000` | Public URL (clone links, invites). Must be reachable from CI job containers |
| `GITPIT_DATA_DIR` | `/data` | Repos, CI logs and artifacts, SSH host key |
| `GITPIT_SECRET` | generated | Signs cookies, encrypts CI variables. Keep it |
| `GITPIT_HTTP_ADDR` / `GITPIT_SSH_ADDR` | `:3000` / `:2222` | Listen addresses; empty SSH address turns SSH off |
| `GITPIT_TRUSTED_PROXIES` | empty | CIDRs of your reverse proxy, so client IPs and rate limits use `X-Forwarded-For` |
| `GITPIT_BUILTIN_RUNNER` | `docker` | `docker`, `vm`, `docker,vm` or `off` |
| `GITPIT_IMPORT_ALLOW_PRIVATE` | `false` | Let repo import reach private/LAN hosts |

The full list is in [docs/DESIGN-IDEA.md](docs/DESIGN-IDEA.md) section 5, and instance settings (anonymous merge requests, retention, job limits) live in **Admin → Settings** ([docs/SETTINGS.md](docs/SETTINGS.md)).

## Development

Requires Go 1.26, Docker, git, and a C toolchain (tree-sitter uses CGO).

```sh
make test          # starts a throwaway Postgres container, runs go test -race ./...
make vet
make image         # server image (image-vm adds QEMU, image-runner builds the runner)
make ui-test       # Playwright UI suite against a throwaway local instance
make ui-dev        # run that instance in the foreground (then: make ui-seed)
```

Layout: `cmd/gitpit` (server), `cmd/gitpit-runner` (remote runner), `internal/*` (flat packages), migrations under `internal/db/migrations`, UI in `internal/web` (Primer CSS + Octicons, no build step).

## Docs

- [docs/DESIGN-IDEA.md](docs/DESIGN-IDEA.md): the spec and decisions
- [docs/DEPLOY.md](docs/DEPLOY.md): deployment, proxy, Docker socket
- [docs/PAGES.md](docs/PAGES.md): Pages (static sites), URL modes, wildcard DNS/TLS, security notes
- [docs/REGISTRY.md](docs/REGISTRY.md): container registry, CI recipes, proxy settings
- [docs/UI.md](docs/UI.md): UI conventions and testing
- [docs/RUNNER-PROTOCOL.md](docs/RUNNER-PROTOCOL.md), [docs/VM-IMAGES.md](docs/VM-IMAGES.md): runners and VM images
- [docs/SETTINGS.md](docs/SETTINGS.md), [docs/CHANGELOG.md](docs/CHANGELOG.md), [docs/QUESTIONS.md](docs/QUESTIONS.md)
- [AGENTS.md](AGENTS.md): rules for coding agents working on this repo

## License

[MIT](LICENSE). Vendored Primer CSS and Octicons (in `internal/web/static/`) are MIT-licensed by GitHub; their notices are kept next to the files.
