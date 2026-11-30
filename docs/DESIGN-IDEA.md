# Gitpit
 
Gitpit is a small, self-hosted git server. Think "GitHub UI + GitLab CI pipelines" in one lean Docker image.
This file is the build spec and the rulebook for any coding agent working on this repo. Read it fully before writing code.
 
---
 
## 1. Goals and non-goals
 
**Goals**
- GitHub-like web UI: repos, file browser, commits, branches, tags, diffs, issues, merge requests (MRs).
- Merge requests **on by default** for every repo; repo admin can turn them off.
- Optional **anonymous merge requests**: people with no account open an MR with plain `git push` (see §8.2).
- GitLab-style CI/CD: pipelines defined in a YAML file in the repo (`.gitpit-ci.yml`), stages + jobs.
- Two runner executors: **docker** and **vm** (QEMU/KVM).
- Runs as one app container + one Postgres container (docker compose). Can mount the host Docker socket so the built-in runner uses host Docker.
- Invite-only user management.
- Home page (`/`) = logged-in user's profile with all their repos.
- Code navigation: click a symbol → jump to definition + list all references in the repo (GitHub calls this "code navigation"; this is search-based, not precise LSP).
- All state lives in Docker volumes.
- Low resource use: target < 100 MB RAM idle for the app (Postgres tuned small, see §6), < 50 MB image (without VM tooling), starts in < 1 s.
**Non-goals (do not build unless asked)**
- Organizations/teams, federation, wikis, Pages (the OCI image registry exists, §2/docs/REGISTRY.md; no package ecosystems like npm/maven), LFS, webhooks marketplace, OAuth login, SAML, Kubernetes executor, multi-node HA, i18n.
- SPA frontends (React/Vue/etc). No node_modules in the runtime image.
---
 
## 2. Tech stack (fixed — do not swap without asking)
 
| Concern | Choice | Why |
|---|---|---|
| Language | Go (latest stable) | Single static binary, low RAM |
| DB | PostgreSQL 16+ via `jackc/pgx/v5` (`pgxpool`), raw SQL, no ORM | Solid concurrency, LISTEN/NOTIFY, full-text search |
| Search | Postgres full-text (`tsvector` + GIN) and `pg_trgm` | Symbol + code search, no extra service |
| HTTP | `net/http` + stdlib `http.ServeMux` (Go 1.22+ patterns) | No framework |
| Templates | `html/template`, embedded with `embed` | Server-rendered |
| Interactivity | htmx + small vanilla JS | No build step |
| CSS / icons | Primer CSS 21.5 (vendored `static/primer.css`) + `static/app.css` overrides; Octicons subset embedded in the binary (`icon` template func) | Owner override: no longer "one app.css, no framework". See docs/UI.md |
| Syntax highlight | `alecthomas/chroma` (server-side) | |
| Git storage | bare repos on disk, `git` CLI for plumbing | Battle-tested, simple |
| Git over HTTPS | `git http-backend` (CGI via `net/http/cgi`) behind our auth | Smart HTTP for free |
| Git over SSH | `gliderlabs/ssh` built into the binary, calls `git-upload-pack` / `git-receive-pack` | No system sshd |
| Code nav parsing | tree-sitter (`smacker/go-tree-sitter` or official bindings) with tags queries | Defs + refs per language |
| YAML | `gopkg.in/yaml.v3` | CI config |
| Passwords | argon2id (`golang.org/x/crypto/argon2`) | |
| Docker API | `github.com/docker/docker/client` (only in runner pkg) | |
| Image registry | OCI Distribution / Docker Registry v2 server in `internal/registry`, mounted at `/v2/` on the HTTP port, stdlib only (no `distribution` dependency); docs/REGISTRY.md | Per-repo images, CI push, `docker pull` |
| VM executor | `qemu-system-*` + qcow2 overlay + cloud-init, jobs run over SSH | |
 
Rule: before adding any new dependency, check if stdlib or an existing dep does it. Justify each new dep in the commit message.
 
---
 
## 3. Repo layout
 
```
cmd/
  gitpit/            main server binary (web, git http, git ssh, scheduler, built-in runner)
  gitpit-runner/     standalone runner binary (same runner code, remote mode)
internal/
  config/           env parsing
  db/               pgx pool, migrations (embedded `internal/db/migrations/*.sql` (go:embed cannot reach a top-level dir), numbered, run on start under an advisory lock)
  auth/             sessions, passwords, invites, tokens, ssh keys
  user/             user model + handlers
  repo/             repo model, create/delete, permissions
  git/              thin wrappers over git CLI (log, tree, blob, diff, refs, merge)
  githttp/          smart HTTP handler
  gitssh/           ssh server
  web/              handlers, templates/, static/
  issue/            issues + comments
  mr/               merge requests: diff, review comments, merge, anonymous MRs
  githook/          `gitpit hook ...` subcommands git calls (pre-receive, post-receive, proc-receive)
  codenav/          tree-sitter indexer, symbol store, lookup API
  ci/               .gitpit-ci.yml parser, pipeline builder, scheduler, job queue
  runner/           executor interface + docker + vm executors, runner protocol client
  artifact/         artifact + log storage
docker/
  Dockerfile
  docker-compose.yml
docs/
AGENTS.md
```
 
Keep packages flat. No `pkg/`, no `utils/`, no interfaces with one implementation (except `runner.Executor`, which has two).
 
---
 
## 4. Data and volumes
 
Everything under one root, default `/data`, mounted as a volume:
 
```
/data/
  repos/<owner>/<name>.git bare repos
  ci/logs/<job_id>.log     job logs (append-only)
  ci/artifacts/<job_id>/   job artifacts (zip)
  ci/cache/<repo>/<key>/   CI cache
  releases/<repo_id>/<release_id>/<asset_id>   release asset files (name only in DB)
  registry/blobs/sha256/<ab>/<hex>   image layers/configs, content-addressed, shared across repos (access per repo via DB links)
  registry/uploads/<uuid>  in-progress blob uploads (stale after 24 h)
  ssh/host_ed25519         generated on first start
  vm/images/               base qcow2 images for vm executor
  vm/run/                  per-job overlays (deleted after job)
```
 
Database lives in the Postgres container's own volume (`gitpit-pg`). Backup = `pg_dump` + copy of `/data`.
 
Never write state outside `GITPIT_DATA_DIR` and Postgres. The system must be fully restorable from those two volumes alone.
 
---
 
## 5. Configuration (env vars only)
 
| Var | Default | Meaning |
|---|---|---|
| `GITPIT_DATA_DIR` | `/data` | State root |
| `GITPIT_DATABASE_URL` | (required) | e.g. `postgres://gitpit:pass@db:5432/gitpit?sslmode=disable` |
| `GITPIT_DB_MAX_CONNS` | `10` | pgx pool size |
| `GITPIT_HTTP_ADDR` | `:3000` | Web + git HTTP |
| `GITPIT_SSH_ADDR` | `:2222` | Git SSH; empty = off |
| `GITPIT_BASE_URL` | `http://localhost:3000` | Used in clone URLs, invite links |
| `GITPIT_SSH_HOST` | host of base URL | Shown in SSH clone URL |
| `GITPIT_SSH_PORT_PUBLIC` | `2222` | Shown in SSH clone URL |
| `GITPIT_SECRET` | generated + stored in DB on first run | Cookie/token signing |
| `GITPIT_BUILTIN_RUNNER` | `docker` | `docker`, `vm`, `docker,vm`, or `off` |
| `GITPIT_RUNNER_CONCURRENCY` | `2` | Parallel jobs for built-in runner |
| `GITPIT_DOCKER_HOST` | `unix:///var/run/docker.sock` | Docker endpoint |
| `GITPIT_VM_ENABLED` | `false` | Needs `/dev/kvm` |
| `GITPIT_PAGES_DOMAIN` | *(empty)* | Pages host mode: with `pages.example.com`, published sites are also served at `https://<owner>.pages.example.com/<repo>/`. Needs wildcard DNS + TLS; must differ from the `GITPIT_BASE_URL` host. Empty = path mode only (`/pages/<owner>/<repo>/`). See `docs/PAGES.md` |
| `GITPIT_IMPORT_ALLOW_PRIVATE` | `false` | `true` lets repo import from URL reach private/loopback/link-local hosts and any port (self-hosting on a LAN). Default blocks them (SSRF) |
| `GITPIT_LOG_LEVEL` | `info` | |
| `GITPIT_TRUSTED_PROXIES` | empty | Comma-separated CIDRs/IPs of reverse proxies. Only from these TCP peers are `X-Forwarded-For` (right-most untrusted hop) / `X-Real-IP` used as client IP for rate limits, anonymous-MR per-IP limits and session IPs; IPv6 is keyed by /64 |
 
---
 
## 6. Docker deliverables
 
**Dockerfile** (multi-stage):
1. Build stage: `golang:alpine`, build `gitpit` and `gitpit-runner` (CGO only if tree-sitter needs it; then use `musl` static build).
2. Runtime stage: `alpine`, packages: `git`, `git-daemon` (for `git-http-backend`), `ca-certificates`, `tini`. Non-root user `gitpit` (uid 1000), but document group-add for docker socket.
3. Separate tag/target `gitpit:vm` that adds `qemu-system-x86_64`, `qemu-img`, `cdrkit` (for cloud-init ISO). Base image stays small.
4. `VOLUME /data`, `EXPOSE 3000 2222`, `ENTRYPOINT ["tini","--","gitpit"]`, `HEALTHCHECK` on `/healthz`.
**docker-compose.yml** example:
 
```yaml
services:
  gitpit:
    image: gitpit:latest
    restart: unless-stopped
    ports: ["3000:3000", "2222:2222"]
    depends_on:
      db: { condition: service_healthy }
    environment:
      GITPIT_BASE_URL: https://git.example.com
      GITPIT_DATABASE_URL: postgres://gitpit:${PG_PASSWORD:?set PG_PASSWORD}@db:5432/gitpit?sslmode=disable
      GITPIT_BUILTIN_RUNNER: docker
    volumes:
      - gitpit-data:/data
      - /var/run/docker.sock:/var/run/docker.sock   # optional: enables docker runner
    group_add: ["${DOCKER_GID:-999}"]                 # docker socket group
    # for vm runner: use image gitpit:vm, add devices: ["/dev/kvm:/dev/kvm"], GITPIT_VM_ENABLED: "true"
 
  db:
    image: postgres:17-alpine
    restart: unless-stopped
    environment:
      POSTGRES_USER: gitpit
      POSTGRES_PASSWORD: ${PG_PASSWORD}
      POSTGRES_DB: gitpit
    # low-resource tuning; fine for small teams
    command: >
      postgres -c shared_buffers=64MB -c max_connections=30
               -c work_mem=4MB -c maintenance_work_mem=32MB
               -c effective_cache_size=192MB
    volumes:
      - gitpit-pg:/var/lib/postgresql/data
    healthcheck:
      test: ["CMD", "pg_isready", "-U", "gitpit"]
      interval: 5s
      retries: 10
 
volumes:
  gitpit-data:
  gitpit-pg:
```
 
Do not publish the Postgres port. Gitpit must also work with an external Postgres (just point `GITPIT_DATABASE_URL` at it). Required extensions: `pg_trgm` (created by migration 0001).
 
If the socket is not mounted and the docker executor is enabled, log one clear warning and mark the executor unavailable. Do not crash.
 
---
 
## 7. Users and auth (invite-only)
 
- **Bootstrap**: on first start with zero users, print a one-time setup URL to the log (`/setup?token=...`). That creates the first admin. Token expires in 1 h, regenerated on restart if still no users.
- **No public signup.** Registration page only works with a valid invite token.
- **Invites**: admin (or any user, if admin enables `allow_user_invites` setting) creates invite → link `/invite/<token>`, optional email pre-fill, expiry (default 7 days), single use. Admin can list/revoke.
- **Roles**: `admin`, `user`. Admin can disable/delete users, reset password (generates reset link), promote/demote.
- **Login**: username or email + password. Session cookie: `HttpOnly`, `Secure` when base URL is https, `SameSite=Lax`, 30-day sliding. Sessions stored in DB (so they can be revoked).
- **CSRF**: token per session, checked on all non-GET forms; htmx sends it as header.
- **Git auth**:
  - HTTPS: Basic auth with username + personal access token (PAT), or username/email + account password (full access, per-IP rate limited; decision: owner wants plain `git push` prompts to work with login credentials). PATs remain the scoped option and are recommended for CI/automation.
  - SSH: user-uploaded public keys; key fingerprint → user.
- **PATs**: scopes `repo:read`, `repo:write`, `ci`, `admin`. Store only SHA-256 hash. Show once.
- **Rate limit** login + invite endpoints (in-memory token bucket per IP).
 
---
 
## 8. Repos and permissions
 
- Repo belongs to a user: `/<owner>/<repo>`. Visibility: `public` (any logged-in user… and anonymous if instance setting `allow_anonymous_read`), `private`.
- Collaborators with level `read` | `write` | `admin`. Owner = admin.
- Create: empty, or with README/.gitignore; import from URL (`git clone --mirror`, one-shot, background job).
- Default branch configurable. Branch protection (v2): block force-push, require MR, require passing pipeline.
- Rename, transfer to other user, archive (read-only), delete (with typed confirmation).
- Fork (v2): `git clone --bare --shared`? No — use plain `--bare` clone to keep repos independent.
One permission function: `repo.Can(user, repo, action) bool`. Every handler goes through it. No inline permission checks. `user` may be nil (anonymous).
 
### 8.1 Merge requests
 
- Repo setting `merge_requests_enabled`, **default `true`** for every new repo. Repo admin can turn it off in settings.
- When off: MR tab and "Create MR" buttons hidden, MR routes return 404, MR pushes (`refs/for/*`) rejected with a clear message. Existing MRs are kept (read-only, visible to repo admins) so turning it back on loses nothing.
- Ways to open an MR:
  1. Web: pick source branch → target branch (same repo).
  2. Git push (AGit flow, like Gerrit/Gitea): `git push origin HEAD:refs/for/<target-branch>` with push options `-o topic=<name>` `-o title=...` `-o description=...`. Pushing again with the same topic updates that MR. Works for logged-in users over HTTPS and SSH.
- Implementation of push flow: git `proc-receive` hook (git ≥ 2.29, set `receive.procReceiveRefs=refs/for`). Hook runs `gitpit hook proc-receive`, which creates/updates the MR and stores the head at `refs/merge-requests/<iid>/head`. Nothing is written under `refs/heads/*`.
- MR page: conversation (markdown comments), commits, files changed with inline line comments, pipeline status, approve, merge (merge commit / squash / rebase, setting per repo), close/reopen, delete source branch option.
- Pipelines for MRs run with `CI_PIPELINE_SOURCE=merge_request_event`.
### 8.2 Anonymous merge requests
 
Lets people with no account send a change with only git. Off by default.
 
- Two switches, both needed:
  - Instance setting (admin): `allow_anonymous_merge_requests` (default off).
  - Repo setting (repo admin): `anonymous_merge_requests` (default off; only shown when instance switch is on). Only for **public** repos with MRs enabled.
- Flow, HTTPS only (SSH needs a key, so no):
```
git push https://git.example.com/alice/tool.git HEAD:refs/for/main \
  -o title="Fix typo" -o description="..." -o email=bob@example.com -o name="Bob"
```
  - Unauthenticated `git-receive-pack` is allowed **only** when both switches are on, and the hook rejects every ref except `refs/for/<existing-branch>`.
  - `email` push option required (shown only to repo admins). `name` optional.
  - Server reply (via hook stdout) prints the MR URL plus a secret **edit token**. Pushing again with `-o token=<edit-token>` updates the same MR. Without the token a new MR is created.
  - Web: anonymous author can comment on their own MR via a link carrying the edit token. No other UI access.
- Abuse limits (instance settings, sane defaults): max push size 10 MB, max 5 anonymous MRs per IP per hour, max 20 open anonymous MRs per repo. Over limit → push rejected with reason.
- Optional moderation (repo setting, default on): anonymous MRs land as `pending_review`, hidden from everyone but repo write+ users until one approves them.
- CI: pipelines for anonymous MRs **never start automatically**. A user with write access clicks "Run pipeline". Protected/masked variables are never exposed to them.
- MR heads under `refs/merge-requests/*` (including `pending_review` ones) are fetchable by anyone with read access, by design, so changes can be inspected with plain git; the MR page shows the fetch command.
- Shown with an "anonymous" badge and the given name. Repo admin can bulk-close/delete and ban an email or IP for that repo.
---
 
## 9. Web UI (pages)
 
Style: clean, GitHub-like layout, light + dark (Primer `data-color-mode="auto"`, follows `prefers-color-scheme`). Primer CSS + Octicons vendored (no node/npm at runtime), small `app.css` for Gitpit-specific rules, conventions in docs/UI.md.
 
| Route | Page |
|---|---|
| `/` | Logged in → **your profile**: avatar, name, bio, repo list (search, sort by updated/name, filter visibility), recent activity. Logged out → login. |
| `/<user>` | Same profile view for any user (only repos you can see) |
| `/<user>/<repo>` | Repo home: file tree of default branch, README rendered (goldmark, sanitized), clone URLs, last commit, latest pipeline badge |
| `/<user>/<repo>/tree/<ref>/<path>` | Directory |
| `/<user>/<repo>/blob/<ref>/<path>` | File view: highlighted, line numbers, line anchors `#L10-L20`, raw/blame links, **code nav** |
| `/<user>/<repo>/raw/<ref>/<path>` | Raw |
| `/<user>/<repo>/blame/<ref>/<path>` | Blame |
| `/<user>/<repo>/commits/<ref>` | Paged log |
| `/<user>/<repo>/commit/<sha>` | Commit + diff (split/unified) |
| `/<user>/<repo>/branches`, `/tags` | Refs |
| `/<user>/<repo>/compare/<a>...<b>` | Compare |
| `/<user>/<repo>/issues[/<n>]` | Issues (title, markdown body, comments, labels, open/closed, assignee) |
| `/<user>/<repo>/merge_requests[/<n>]` | MRs (see §8.1). Hidden when MRs are off. |
| `/<user>/<repo>/releases[/tag/<tag>]` | Releases (git tag + notes + uploaded files, draft/pre-release, `/releases/latest`, `/releases/new`, `/releases/edit/<tag>`, `/releases/download/<tag>/<file>`); `POST /releases/tag/<tag>/assets` also takes Basic auth (PAT `repo:write` or password) for CI uploads. See docs/RELEASES.md |
| `/v2/...` | OCI/Docker registry API (Basic auth: PAT or password; CI job token for its own repo). Image `host/<owner>/<repo>[/<sub>]:<tag>` belongs to that repo; permissions via `repo.Can` (pull = Read, push/delete = Write on a non-archived repo). `v2` is a reserved username. Instance setting `registry_quota_mb` (§5 table in docs/SETTINGS.md). See docs/REGISTRY.md |
| `/<user>/<repo>/packages[/<image>]` | Packages tab: images, tags, pull commands; delete tag/image for writers (`_` = the repo's default image) |
| `/<user>/<repo>/archive/<ref>.zip` `.tar.gz` | Source archive (`git archive`, streamed, Read) |
| `/<user>/<repo>/pipelines[/<id>]` | Pipelines list, pipeline graph by stage, job list |
| `/<user>/<repo>/jobs/<id>` | Live log (SSE), retry, cancel, artifacts download |
| `/search?q=&type=&repo=&page=` | Global search (header box, `/` focuses): repos, code, symbols, issues, MRs, users; qualifiers `repo:o/n user: type: is:`; every repo-bound row filtered in SQL like `repo.Can(Read)`; anonymous rate-limited per IP, blocked unless `allow_anonymous_read`. `search` is a reserved username |
| `/<user>/<repo>/search?q=` | Code search (Postgres full-text + trigram) + symbol search |
| `/pages/<owner>/<repo>/<path>` | **Pages** (instance switch `pages_enabled` + repo opt-in): static files served live from the configured branch/folder, public, no login/cookies, own security headers (§13). Host mode `<owner>.<GITPIT_PAGES_DOMAIN>/<repo>/<path>`. `pages` is a reserved top-level name. Settings: `/<user>/<repo>/settings/pages` (repo admin). Docs: `docs/PAGES.md` |
| `/<user>/<repo>/settings` | General, collaborators, CI variables (masked/protected), runners, danger zone |
| `/settings/*` | Profile, password, SSH keys, PATs, sessions |
| `/admin/*` | Users, invites, runners, instance settings, system stats |
 
Large files (> 1 MB) and binaries: no highlight, show "view raw". Diffs: cap at 3000 lines per file, collapse rest.
 
---
 
**Repo About sidebar (decision):** the repo home (and `/tree/<ref>` root) has a right column like GitHub's: About (description, `website`, `topics`, Readme/licence/Activity rows), Releases, Packages, Contributors, Languages. No stars/watchers/forks. Git-derived data is streamed, bounded and cached per commit SHA (§12); languages come from blob sizes only (no content reads), skipped above 100k files.

## 10. Code navigation (defs + references)
 
GitHub's feature is "code navigation" (jump to definition / find all references). Build the **search-based** version.
 
**Indexer**
- Trigger: after push to the **default branch** (and on demand for other branches when first viewed, cached by commit SHA). Runs in a background worker with low priority (`nice`, 1 worker).
- For each file in tree with a supported language: parse with tree-sitter, run the language's `tags.scm` query (same queries GitHub's tree-sitter grammars ship) → captures `@definition.*` and `@reference.*`.
- Store rows: `symbols(repo_id, commit_sha, name, kind, path, line, col, is_def)`.
- Incremental: on new push, diff old→new commit; re-index only changed files; copy the rest by reference (store per-blob-SHA results, map path→blob per commit). Key index by **blob SHA** so identical files are never parsed twice.
- Languages v1: Go, Python, JavaScript, TypeScript, Rust, C, C++, Java, C#, Ruby, PHP, Bash. Adding a language = add grammar + tags query, nothing else.
- Skip: vendored dirs (`vendor/`, `node_modules/`, `third_party/`), files > 512 KB, generated files (first-line marker).
**UI**
- In blob view, identifiers that exist in the symbol table are clickable (render-time: tokenize via chroma, wrap tokens whose text matches a known symbol name in this repo+commit).
- Click → side panel (htmx fetch `/<u>/<r>/codenav?ref=&name=&path=&line=`):
  - **Definitions**: all defs with that name; rank same-file > same-dir > same-language > rest.
  - **References**: all refs with that name, grouped by file, with line snippet; paged.
- Fallback when language unsupported: plain trigram word search with "search-based, may be imprecise" note.
- Budget: lookup < 50 ms for repos ≤ 50k files.
---
 
## 11. CI/CD
 
### 11.1 Pipeline file: `.gitpit-ci.yml` (GitLab-compatible subset)
 
Support exactly these keywords in v1, with GitLab semantics:
 
Top level: `stages`, `variables`, `default` (`image`, `before_script`, `after_script`, `tags`), `workflow: rules`, `include: local` (files in same repo only).
 
Job level: `stage`, `image`, `script`, `before_script`, `after_script`, `variables`, `tags`, `needs` (DAG), `rules` (`if`, `changes`, `when`), `when` (`on_success`, `on_failure`, `always`, `manual`), `allow_failure`, `timeout`, `retry` (int), `artifacts` (`paths`, `expire_in`, `when`), `cache` (`key`, `paths`), `services` (docker executor only), `parallel` (int), `environment` (name only, shown in UI), `executor` (**Gitpit extension**: `docker` | `vm`; default `docker`). Hidden jobs (`.name`) + `extends`.
 
Example:
 
```yaml
stages: [build, test, deploy]
 
variables:
  GO_VERSION: "1.23"
 
default:
  image: golang:${GO_VERSION}-alpine
 
build:
  stage: build
  script:
    - go build -o app ./...
  artifacts:
    paths: [app]
    expire_in: 1 week
 
test:
  stage: test
  script: go test ./...
  cache:
    key: go-mod
    paths: [/go/pkg/mod]
 
integration:
  stage: test
  executor: vm
  image: ubuntu-24.04          # name of a base image in /data/vm/images
  script:
    - ./scripts/integration.sh
 
deploy:
  stage: deploy
  script: ./deploy.sh
  rules:
    - if: '$CI_COMMIT_BRANCH == $CI_DEFAULT_BRANCH'
      when: manual
  environment: production
```
 
Unknown keywords → pipeline fails at creation with a clear error that names the key and line. Add a "CI lint" page at `/<u>/<r>/ci/lint`.
 
**Predefined variables** (GitLab names, so users can copy configs): `CI`, `CI_PIPELINE_ID`, `CI_PIPELINE_SOURCE` (`push`, `merge_request_event`, `web`, `schedule`), `CI_JOB_ID`, `CI_JOB_NAME`, `CI_JOB_STAGE`, `CI_COMMIT_SHA`, `CI_COMMIT_SHORT_SHA`, `CI_COMMIT_BRANCH`, `CI_COMMIT_TAG`, `CI_COMMIT_REF_NAME`, `CI_COMMIT_MESSAGE`, `CI_DEFAULT_BRANCH`, `CI_PROJECT_NAME`, `CI_PROJECT_PATH`, `CI_PROJECT_DIR`, `CI_REPOSITORY_URL` (with job token), `CI_JOB_TOKEN`, `CI_SERVER_URL`, `CI_MERGE_REQUEST_IID`, `CI_MERGE_REQUEST_SOURCE_BRANCH_NAME`, `CI_MERGE_REQUEST_TARGET_BRANCH_NAME`, `CI_REGISTRY` (host of `GITPIT_BASE_URL`), `CI_REGISTRY_IMAGE` (`host/owner/repo`, lowercase), `CI_REGISTRY_USER` (`gitpit-ci-token`), `CI_REGISTRY_PASSWORD` (= the job token, masked). The job token may pull/push its own repo's images while the job runs (never for untrusted/anonymous-MR pipelines; `git push` stays refused).

**Gitpit extension `registry_push`** (job level): `registry_push: {artifact: image.tar, image: [sub/path][:tag]}` or a list. After the job succeeded the server imports the `docker save` / OCI-layout tar from the job's artifact zip into the repo's registry (default tag `$CI_COMMIT_SHORT_SHA`); the outcome or failure is appended to the job log. Requires `artifacts:paths`. Untrusted pipelines never publish. **`docker_in_docker`** (repo column, instance admins only, Settings → CI) adds the privileged `docker:dind` service to a repo's jobs (never untrusted ones) so `docker build/push` works.
 
**Rules `if` expressions**: implement a tiny expression parser: `$VAR`, string literals, `==`, `!=`, `=~ /regex/`, `!~`, `&&`, `||`, parentheses, bare `$VAR` (truthy). Nothing else.
 
**Repo CI variables**: set in settings, flags `masked` (redacted from logs) and `protected` (only on default branch / protected branches). Stored encrypted (AES-GCM with key derived from `GITPIT_SECRET`).
 
**Triggers**: push, tag, MR open/update (not for anonymous MRs, see §8.2), manual "Run pipeline" button (with optional variables), schedules (cron, v2).
 
### 11.2 Scheduler (server side)
 
- Pipeline created → jobs inserted with status `created`. Scheduler marks `pending` when deps done (`stage` order or `needs`).
- Statuses: `created`, `pending`, `running`, `success`, `failed`, `canceled`, `skipped`, `manual`.
- Job queue in Postgres. Runner claims a job with `SELECT ... WHERE status='pending' ... FOR UPDATE SKIP LOCKED LIMIT 1` then `UPDATE`, in one transaction. Match on runner `tags` and `executor`. New pending jobs `NOTIFY gitpit_jobs` so waiting long-polls wake at once instead of polling the DB.
- Timeout watchdog: jobs with no heartbeat for 2 min → failed (`runner_lost`). Retry if `retry` set.
- Cancel: set flag; runner sees it on next heartbeat and kills the job.
### 11.3 Runner protocol (HTTP, JSON, polling)
 
Same code for built-in runner (in-process, but still goes through the same interface) and `gitpit-runner` (remote).
 
```
POST /api/v1/runners/register      {registration_token, name, tags, executors} → {runner_token}
POST /api/v1/jobs/request           (long-poll ≤ 30 s) → 204 | job payload
PATCH /api/v1/jobs/{id}             {status, exit_code}        (also heartbeat)
PATCH /api/v1/jobs/{id}/trace       body = log chunk, header Content-Range
POST /api/v1/jobs/{id}/artifacts    multipart zip
GET  /api/v1/jobs/{id}/artifacts/{dep_job}   download dependency artifacts
```
 
Auth: `Authorization: Bearer <runner_token>`. Job payload contains: resolved script, image, services, variables (with secrets), git clone URL with short-lived `CI_JOB_TOKEN`, artifact/cache spec, timeout. Runner never gets DB access.
 
Registration tokens: instance-wide (admin) or per-repo (repo admin). Runners shown in admin page with last-seen, version, executors.
 
### 11.4 Executor interface
 
```go
type Executor interface {
    Name() string                      // "docker" | "vm"
    Available(ctx context.Context) error
    Run(ctx context.Context, job *Job, log io.Writer) (exitCode int, err error)
}
```
 
**Docker executor**
- Per job: create network `gitpit-job-<id>`, start `services` containers on it (alias = image name or `alias`), start job container from `image`, workdir `/builds/<owner>/<repo>`.
- Clone: a helper step inside the job container if it has git; otherwise use a small helper image (`alpine/git`) into a shared volume `gitpit-job-<id>-src`. Shallow clone depth 20.
- Script: join `before_script` + `script` into one shell script, run with `sh -e` (or `bash` if present), `after_script` runs in a separate exec always.
- Cache: tar to/from `/data/ci/cache/...` via volume mount or `docker cp`.
- Cleanup always: remove containers, network, volumes (defer, even on panic/cancel).
- Pull policy: `if-not-present`.
- Resource limits per job (instance settings): memory, CPUs. Default 2 GB, 2 CPUs.
- Security note in docs: mounting the docker socket = root on host. Jobs are **not** given the socket unless repo admin enables `docker_in_docker` per repo (privileged `docker:dind` service pattern, like GitLab).
**VM executor**
- Base images: qcow2 files in `/data/vm/images/<name>.qcow2` with cloud-init support. Admin page lists them; ship docs on how to download Ubuntu/Debian cloud images. Do not bundle images.
- Per job: `qemu-img create -f qcow2 -b base.qcow2 -F qcow2 overlay.qcow2`, build cloud-init seed ISO with a per-job SSH key, start `qemu-system-x86_64 -enable-kvm -m <mem> -smp <cpus> -nographic -netdev user,hostfwd=tcp:127.0.0.1:<port>-:22`.
- Wait for SSH (timeout 120 s), upload a script, run, stream output, then `poweroff` + kill + delete overlay.
- Use `golang.org/x/crypto/ssh` client. No libvirt.
- Without `/dev/kvm`: `Available()` returns error; do not fall back to TCG silently (too slow) — allow only if admin sets `vm_allow_tcg`.
### 11.5 Logs
 
- Append chunks to `/data/ci/logs/<job_id>.log`. Mask secret values before writing.
- Live view: SSE endpoint tails the file. Support ANSI colors (convert to spans server-side) and collapsible sections (`section_start`/`section_end` markers, GitLab format).
- Retention setting: delete logs/artifacts older than N days (default 90) in a daily cleanup task.
---
 
## 12. Resource budget rules
 
- One process. Background work via goroutine worker pools with fixed sizes, not unbounded goroutines.
- Stream git output; never load a whole repo, pack, or log into memory. Use `io.Reader` pipelines.
- Postgres: pool max `GITPIT_DB_MAX_CONNS` (10). Every query has a context timeout. Index every foreign key and every column used in a list filter. No N+1 queries in list pages (check with a query counter in tests).
- Postgres container tuned small (see compose). Target Postgres RSS < 150 MB for small instances.
- Cache hot git reads (tree listings, last-commit-per-path) in a small LRU keyed by commit SHA (immutable → no invalidation).
- Code nav indexing runs one file at a time per worker, 1 worker by default.
- Measure: add `/admin/stats` with goroutines, heap, DB size, queue length. Keep idle RSS < 100 MB in CI benchmark test.
---
 
## 13. Security checklist (must hold in every change)
 
- All user input in templates via `html/template` auto-escape. Markdown rendered with goldmark + bluemonday sanitizer.
- Path params for git (refs, paths) validated; never pass user input to shell. Call `exec.Command` with arg slices only; prefix refs with `--end-of-options` where git supports it.
- Repo names: `^[A-Za-z0-9._-]{1,100}$`, not `.`/`..`, not ending `.git`.
- `CI_JOB_TOKEN` valid only while job runs, read-only to its own repo (plus repos the owner allows).
- Secrets never in logs, URLs, or error messages.
- Anonymous git push: only through the `refs/for/*` hook path, only when both switches are on (§8.2). Any other ref → reject. Edit tokens stored hashed.
- All SQL uses `$1` placeholders. Never build SQL with string concat from input.
- Security headers: CSP (self + inline styles from chroma only), `X-Content-Type-Options`, `Referrer-Policy`, frame-deny.
- **Pages** (`internal/pages`) serve user-controlled HTML/JS and are mounted OUTSIDE the session/CSRF/app-header stack: no cookie is read or set. Path mode (same origin as the app) sends `Content-Security-Policy: sandbox allow-scripts ...` WITHOUT `allow-same-origin` (opaque origin: cannot read the session or call the app as the viewer); host mode relies on a separate origin. Session cookies are host-only (no `Domain`). Pages hosts never reach app routes. Only the configured folder is reachable; symlinks/submodules, dotfiles (except `.well-known/`) and `..` are refused. Residual risk of path mode and the host-mode recommendation: `docs/PAGES.md`.
- Raw file endpoint served with `Content-Type: text/plain` for non-images and `Content-Disposition` for HTML/SVG to prevent XSS.
---
 
## 14. Build order (milestones)
 
Finish and test each before the next. Each milestone must leave a working Docker image.
 
1. **Skeleton**: config, Postgres pool + migrations, HTTP server, healthz, Dockerfile, compose, `make dev`.
2. **Auth**: bootstrap admin, login/logout, sessions, CSRF, invites, admin user list.
3. **Repos core**: create/delete, bare repo on disk, git smart HTTP with PAT auth, push/clone works.
4. **Browse**: profile home page, repo home, tree, blob (highlight), raw, commits, commit diff, branches, tags, README.
5. **SSH**: SSH keys page, built-in SSH server.
6. **CI parser + scheduler**: `.gitpit-ci.yml` parse/validate, lint page, pipeline creation on push, job states, UI.
7. **Docker executor + built-in runner**: run jobs via host socket, live logs, artifacts, cache, cancel/retry.
8. **Remote runner**: `gitpit-runner` binary + registration + its own Docker image.
9. **VM executor**.
10. **Issues + merge requests**: issues, MRs (web + `refs/for` push), on/off repo setting (default on), diff, comments, merge strategies, pipeline status on MR.
10b. **Anonymous MRs**: instance + repo switches, unauthenticated `refs/for` push, edit token, limits, moderation queue.
11. **Code nav**: tree-sitter indexer, symbol table, click-to-references panel, code search.
12. **Polish**: blame, compare, collaborators, branch protection, repo import, retention cleanup, dark mode.
---
 
## 15. Testing
 
- Unit tests next to code (`_test.go`). Table-driven.
- DB tests use a real Postgres from `GITPIT_TEST_DATABASE_URL` (`make test` starts one with docker). Each test gets its own schema, dropped after. No DB mocks.
- Must-have tests: CI YAML parser (valid + every error), `rules:if` expression parser, permission function (full matrix incl. anonymous), invite flow, git HTTP push/clone end-to-end (uses real `git` against `httptest` server), MR via `refs/for` push (create, update by topic, rejected when MRs off), anonymous MR (both switches, ref whitelist, edit token, rate limits, no auto CI), job claim under concurrency (no double claim), code nav indexer on a fixture repo per language.
- Docker executor integration test behind build tag `docker`; VM behind tag `vm`. CI for this repo runs the `docker` tag.
- `go vet`, `staticcheck`, `go test -race ./...` must pass.
---
 
## 16. Rules for agents
 
- Smallest change that fully solves the task. No speculative abstractions, no config knobs nobody asked for.
- Stick to the stack in §2. Ask before adding a dependency, a service, or a new top-level package.
- Each milestone ends with: tests passing, `docker build` succeeds, a short note in `docs/CHANGELOG.md`.
- DB changes = new numbered migration file. Never edit an applied migration.
- Handlers: parse input → `repo.Can` / auth check → call package function → render. No business logic in templates or handlers.
- Errors: wrap with context (`fmt.Errorf("open repo %s: %w", name, err)`). Users see a friendly page; logs get detail. Log with `log/slog`, structured.
- When the spec here is unclear or conflicts with reality, stop and write the question in `docs/QUESTIONS.md` instead of guessing on anything hard to undo (data layout, URLs, protocol, migrations).
- Keep this file current: if you change a decision, update the matching section in the same commit.
 
