# Deploying Gitpit

```sh
make image                                     # gitpit:latest (server, ~65 MB incl. git)
docker build -f docker/Dockerfile --target runner -t gitpit-runner:latest .   # remote runner
docker build -f docker/Dockerfile --target vm -t gitpit:vm .                  # server + qemu (vm executor)
export PG_PASSWORD=...  GITPIT_BASE_URL=https://git.example.com DOCKER_GID=$(stat -c %g /var/run/docker.sock)
docker compose -f docker/docker-compose.yml up -d
docker compose -f docker/docker-compose.yml logs gitpit | grep setup   # one-time URL to create the first admin
```

A plain `docker build` yields the server image (`runtime` is the last stage).

## Docker socket (built-in runner)
The compose file mounts `/var/run/docker.sock` and adds the host's docker group (`group_add: [$DOCKER_GID]`) so the
non-root `gitpit` user (uid 1000) can use it. **Mounting the socket is root on the host**; CI jobs do not get it.
Without the socket the docker executor logs one warning and is unavailable; set `GITPIT_BUILTIN_RUNNER=off` to silence it.
Wrong `DOCKER_GID` (default 999) = "permission denied" on the socket.

## `GITPIT_BASE_URL` must be reachable from job containers
Jobs clone `GITPIT_BASE_URL/<owner>/<repo>.git` from inside their own container, so `http://localhost:3000` or
`http://127.0.0.1:...` **does not work** (it is the job container's own loopback; the clone fails with
"Failed to connect"). Use a name/IP the containers can route to: the public URL, the host LAN IP, or the
docker bridge gateway (`172.17.0.1`) with the port published on it (`"172.17.0.1:3000:3000"`).

## Git over HTTP with anonymous merge requests
git sends credentials only after a 401. When a repo allows anonymous MRs, a plain `git push` to a non-`refs/for`
ref therefore gets a 401 and retries with credentials (works for pushes under http.postBuffer, 1 MB). For larger
pushes use `git -c http.proactiveAuth=basic push` (git >= 2.46) or SSH.

## Container registry behind Nginx Proxy Manager
Gitpit serves a Docker/OCI registry at `/v2/` on the same port (docs/REGISTRY.md). Pushes stream multi-GB layers, so in the NPM proxy host (*Advanced* box) set:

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
Terminate TLS at the proxy (docker only allows plain http for 127.0.0.0/8) and set `GITPIT_TRUSTED_PROXIES`. Image bytes live in `/data/registry`; the optional per-repo quota is the admin setting `registry_quota_mb`.

## Pages behind Nginx Proxy Manager (optional host mode)
Pages work out of the box in path mode (`<BASE_URL>/pages/<owner>/<repo>/`) once an admin ticks *Instance settings → Pages*. For the safer host mode set `GITPIT_PAGES_DOMAIN=pages.example.com`; sites are then at `https://<owner>.pages.example.com/<repo>/`. In your infrastructure:
1. DNS: a wildcard record `*.pages.example.com` pointing at the proxy.
2. TLS: a wildcard certificate for `*.pages.example.com` (DNS challenge in NPM).
3. NPM: one more proxy host with domain `*.pages.example.com`, forwarding to the same `http://<gitpit>:3000`, SSL with the wildcard cert, Host header preserved (NPM default). Gitpit tells pages hosts apart by `Host` on the same listener. Keep `GITPIT_TRUSTED_PROXIES` set (pages rate limits are per client IP).
Details and the security model: [PAGES.md](PAGES.md).

## Isolated trial run
`docker compose -p gitpit-e2e -f docker/docker-compose.yml -f override.yml up -d` with an override that remaps
`ports` to `127.0.0.1:13000:3000` / `127.0.0.1:12222:2222` keeps it apart from anything else on the host.
Tear down with `docker compose -p gitpit-e2e down -v`; job leftovers are named `gitpit-job-*`.

## Importing from internal hosts
Repo import from a URL refuses hosts that resolve to private, loopback, link-local or CGNAT addresses and ports other than 80/443/9418 (SSRF guard). To import from your own LAN (e.g. an internal Gitea) set `GITPIT_IMPORT_ALLOW_PRIVATE=true`; every logged-in user who may import can then make the server reach internal hosts. Do not set `http_proxy`/`https_proxy` for the gitpit process: the proxy would resolve names itself and bypass the pinning.

## Behind a reverse proxy (client IP)

Rate limits (login/invite/setup/reset, anonymous MR page and pushes) are per client IP. Behind Nginx Proxy Manager
every request comes from the proxy, so set the proxy's network as trusted, otherwise all clients share one bucket:

```yaml
environment:
  GITPIT_TRUSTED_PROXIES: "172.16.0.0/12,192.168.0.0/16"   # docker bridge ranges; or the proxy's exact IP
```

Headers are ignored for peers outside this list (a direct client cannot spoof them). The proxy must set
`X-Forwarded-For` (NPM does); the right-most address not in the list is the client. SSH is direct and uses the peer.

