# Container image registry

Gitpit serves the OCI Distribution / Docker Registry HTTP API v2 at `/v2/` on the same port as the web UI.
Every repository has its own images: **there is no separate "registry project"**, the repository is the namespace.

```
<host>/<owner>/<repo>[/<sub/path>]:<tag>        e.g.  git.example.com/alice/app:1.0
                                                      git.example.com/alice/app/worker:1.0
```

`<host>` is the host (and port) of `GITPIT_BASE_URL`. The first two path components are the Gitpit owner and
repository (they must exist); an optional sub-path lets one repo hold several images.

## Naming rules
- Image names are **lowercase** (the OCI rule: `[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*` per path component, 255 chars max). Owner and repo are matched case-insensitively, so `Alice/MyApp` is `alice/myapp`.
- A Gitpit repo name that cannot be written in that form (for example one ending in `-` or `_`) cannot hold images.
- Tags: `[A-Za-z0-9_][A-Za-z0-9._-]{0,127}`. Digests: `sha256:<64 hex>` only.

## Login, push, pull
```sh
docker login git.example.com            # user name + personal access token (scope repo:write to push), or your account password
docker build -t git.example.com/alice/app:1.0 .
docker push git.example.com/alice/app:1.0
docker pull git.example.com/alice/app:1.0
```
- **Pull** needs read access to the repo (anonymous pull only when the repo is public **and** the instance setting *allow anonymous read* is on, same as `git clone`). A token with `repo:read` or `repo:write` works.
- **Push / delete** needs write access to a non-archived repo and a `repo:write` token or your account password.
- Wrong or missing rights on a private repo: `401` with a login challenge for anonymous callers, `404 NAME_UNKNOWN` for logged-in users without read access (a private repo is never confirmed to exist), `403 DENIED` when you can read but not write.
- `GET /v2/` always answers `401` to callers without credentials (this makes docker send credentials on push); anonymous pulls of public repos still work afterwards.
- Password logins share the per-IP failed-attempt limiter used by git over HTTPS (`429 TOOMANYREQUESTS`); successful logins are not counted.
- The **Packages** tab of a repo lists images, tags, digests, size, platform, the `docker pull` command and (for writers) delete buttons.

## CI
Predefined variables in every job: `CI_REGISTRY` (host, no scheme), `CI_REGISTRY_IMAGE` (`host/owner/repo`, lowercase), `CI_REGISTRY_USER` (`gitpit-ci-token`), `CI_REGISTRY_PASSWORD` (the job token, masked in logs).
The job token may **pull and push the images of its own repository while the job is running**; it can do nothing else with the registry, and `git push` with it is still refused. Pipelines created for anonymous merge requests cannot push.

### 1. Docker-in-docker (standard)
An **instance admin** switches on *Docker-in-docker* for the repo (Settings → CI). Every job of that repo then gets a privileged `docker:dind` service (alias `docker`) and `DOCKER_HOST=tcp://docker:2375`; privileged means root on the runner host, so it is never given to anonymous merge requests. The runner must be able to start privileged containers.
```yaml
build-image:
  image: docker:27
  script:
    - echo "$CI_REGISTRY_PASSWORD" | docker login -u "$CI_REGISTRY_USER" --password-stdin "$CI_REGISTRY"
    - docker build -t "$CI_REGISTRY_IMAGE:$CI_COMMIT_SHORT_SHA" .
    - docker push "$CI_REGISTRY_IMAGE:$CI_COMMIT_SHORT_SHA"
```
The job container must be able to reach `GITPIT_BASE_URL`, and the registry needs TLS (the dind daemon refuses plain http except for loopback addresses; without TLS use the artifact flow below).

### 2. Artifact flow: `registry_push` (Gitpit extension)
Build the image tar however you like (`docker save`, `skopeo copy ... oci-archive:`, `buildah push ... oci-archive:`, kaniko `--tar-path`), collect it as an artifact and let the server publish it **after the job succeeded**, without `docker login` or a docker daemon being reachable from the registry:
```yaml
build:
  script:
    - docker build -t app .
    - docker save -o image.tar app
  artifacts:
    paths: [image.tar]
  registry_push:
    artifact: image.tar          # path inside the job's artifacts
    image: worker:$CI_COMMIT_REF_NAME   # optional: [sub/path][:tag]; default is the repo's own image, tag $CI_COMMIT_SHORT_SHA
```
`registry_push` may also be a list of `{artifact, image}`. The tar is a `docker save` tar or an OCI layout tar (single platform). Layers are gzip-compressed on import (docker-save) or kept as is (OCI), every digest and diff_id is verified, and an OCI image manifest is written. The result (or the reason it failed) is appended to the job log as a `[gitpit]` line; a failed publish does not change the job status. Pipelines of anonymous merge requests never publish. Needs `artifacts:paths` (CI lint error otherwise).

## Reverse proxy (Nginx Proxy Manager)
Layers are large and streamed; the proxy must not buffer or limit them. In the proxy host's *Advanced* box:
```
client_max_body_size 0;
proxy_request_buffering off;
proxy_buffering off;
proxy_connect_timeout 60s;
proxy_send_timeout 3600s;
proxy_read_timeout 3600s;
send_timeout 3600s;
chunked_transfer_encoding on;
```
Use TLS at the proxy: docker only accepts plain http for `127.0.0.0/8` (no `insecure-registries` entry is needed with TLS). Set `GITPIT_TRUSTED_PROXIES` so the failed-login limiter sees the real client IP. Gitpit returns relative `Location` headers, so it needs no `X-Forwarded-*` handling for the registry.

## Storage, quota, cleanup
- Bytes: `<data>/registry/blobs/sha256/<ab>/<hex>` (content-addressed, shared across repos on disk), uploads in `<data>/registry/uploads/`. Back it up with the rest of `/data`.
- Access is per repo: a `registry_repo_blobs` row links a blob to each repo that uploaded (or mounted) it. A blob can only be read or referenced through a repo it is linked to, so guessing a digest reveals nothing; uploading the bytes (verified sha256) or a cross-repo `mount` from a repo you can read creates the link.
- Limits: one blob up to 20 GiB. Instance setting `registry_quota_mb` (Admin → Settings, 0 = unlimited) caps the blob bytes linked to one repo; a push beyond it fails with `403 DENIED`.
- A daily task removes upload sessions older than 24 h, repo links of blobs no manifest of that repo uses (older than 1 h), and blob files no repo links (older than 1 h). Deleting a tag/manifest therefore frees disk within a day. There is no GC UI.

## Not supported
Image scanning, signing, webhooks, pull-through cache / mirroring, Docker schema 1 manifests, content negotiation by `Accept`, multi-platform imports via `registry_push` (push multi-arch indexes with docker/buildx/crane instead; they are stored as is), `Referrers` API.
