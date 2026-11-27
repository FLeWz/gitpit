# Runner protocol (v1)

Client: `internal/runnerclient`, binary `cmd/gitpit-runner`. Server side: `internal/api` (handlers), `internal/ci` (queue, scheduler, storage). JSON everywhere except trace (raw text) and artifacts (zip). All paths under `/api/v1`.

## Tokens
- **Registration token**: instance-wide (admin) or per-repo (repo admin). Used only in `POST /runners/register` body. Never sent as header.
- **Runner token**: returned by register, shown once, stored server-side hashed. Sent on every other call: `Authorization: Bearer <runner_token>`. The runner stores it (0600) in `<state-dir>/runner-token` and registers only if that file is missing.
- Job-scoped `CI_JOB_TOKEN` lives inside `clone_url` (and variables); valid only while the job is `running`.
- Tokens must never appear in logs, URLs or error bodies. Bad/unknown token → `401`; valid token without right to the resource → `403`/`404`.

## Endpoints

### `POST /runners/register` (no auth header)
Request: `{"registration_token":"…","name":"box1","tags":["linux"],"executors":["docker","vm"]}`
Response `201`/`200`: `{"runner_token":"…"}`. Bad registration token → `403`. `executors` lists only executors that passed `Available()` at start.

### `POST /jobs/request` (long-poll)
Body `{}`. Server holds up to **30 s** (wake on `NOTIFY gitpit_jobs`); client timeout is 45 s.
- `204` no content: no job; client immediately asks again.
- `200` job payload (below). Server atomically moved the job `pending → running` and assigned it to this runner (match: job `tags` ⊆ runner tags, job `executor` ∈ runner executors).

```json
{
  "id": 123,
  "executor": "docker",            // "docker" | "vm"
  "tags": ["linux"],
  "image": "golang:1.26",          // docker image or vm base image name
  "services": [{"image":"postgres:16","alias":"db"}],
  "before_script": ["…"], "script": ["go test ./..."], "after_script": ["…"],
  "variables": {"CI_COMMIT_SHA":"…","CI_JOB_TOKEN":"…","MY_VAR":"…"},   // already resolved, secrets included
  "secret_values": ["plain values to mask in the log"],
  "clone_url": "https://gitpit-ci-token:<job token>@host/owner/repo.git",
  "ref": "refs/heads/main", "sha": "…", "project_path": "owner/repo",
  "timeout_seconds": 3600, "memory_bytes": 2147483648, "cpus": 2,
  "cache": {"key":"go-mod","paths":["vendor/"]},
  "artifact_paths": ["bin/"],
  "dependencies": [120, 121],      // job ids whose artifacts must be fetched before running
  "docker_in_docker": false
}
```
`before_script` and `script` are concatenated by the runner. Omitted fields = zero values.

### `PATCH /jobs/{id}` — status + heartbeat
Request: `{"status":"running"}` or `{"status":"success","exit_code":0}`.
Response `200`: `{"cancel": false}`.
- Statuses: `created`, `pending`, `running`, `success`, `failed`, `canceled` (server also knows `skipped`, `manual`). Runner only sends `running`, `success`, `failed`, `canceled`.
- `running` is sent immediately after job pickup and then **every 20 s** as heartbeat. Server records last-seen; no heartbeat for 2 min → job `failed` (`runner_lost`).
- Final status is accepted only once, from the owning runner; later updates → `409`.
- **Cancel flag**: server sets it when a user cancels the job. Every heartbeat response carries `"cancel": true` from then on; the runner kills the job (context cancel; executor cleans up) and reports `canceled`. Server may already have set `canceled`; the final PATCH is then accepted idempotently or answered `409`.
- `409` (or `404`) on a heartbeat = job no longer belongs to this runner (e.g. marked lost): runner kills the job and stops reporting.

### `PATCH /jobs/{id}/trace`
Body: raw log chunk (already secret-masked by the runner; server may mask again). Header `Content-Range: bytes <start>-<end>/*`. Runner sends chunks in order, flushed about every 1 s, max 1 MiB each.
Response `202`. If `<start>` ≠ current stored length the server should answer `416` with header `Range: 0-<stored length-1>`; the current client treats it as an error and retries the same chunk (limitation: no resync). Idempotent retries of an already-stored identical range may be answered `202`.

### `POST /jobs/{id}/artifacts`
`multipart/form-data`, field `file` = zip. Sent once after a successful job that has `artifact_paths`. Response `201`.

### `GET /jobs/{id}/artifacts/{dep_job}`
Runner (owning `{id}`, running) downloads the zip artifacts of `{dep_job}`, which must be in `{id}`'s pipeline dependencies. `200` zip body; `404` if the dependency has no artifacts (runner skips it).

## Retry and backoff
- Job request errors (network, 5xx, 4xx): exponential backoff 1 s, 2 s, … capped at 60 s; reset after any successful answer.
- Registration, final status, final trace flush, artifact upload: retried with the same backoff while the error is transient (network, 5xx, 408, 429), for up to 2 min; other 4xx are permanent and not retried.
- Periodic trace flush and heartbeat are not retried inside a tick; the unsent buffer stays and the next tick resends the same offset.

## Runner behaviour
- Concurrency N = N worker goroutines, each: request → run → report. A worker holds no more than one job.
- Executor chosen by `executor`; unavailable executor → job reported `failed` with a log line.
- SIGTERM/SIGINT: stop requesting jobs, let running jobs finish; second signal exits immediately.
- Non-zero exit or executor error → `failed` (`exit_code` -1 on executor error).
