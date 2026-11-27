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

## Isolated trial run
`docker compose -p gitpit-e2e -f docker/docker-compose.yml -f override.yml up -d` with an override that remaps
`ports` to `127.0.0.1:13000:3000` / `127.0.0.1:12222:2222` keeps it apart from anything else on the host.
Tear down with `docker compose -p gitpit-e2e down -v`; job leftovers are named `gitpit-job-*`.
