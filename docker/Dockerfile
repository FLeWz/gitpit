FROM golang:alpine AS build
RUN apk add --no-cache build-base
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ENV CGO_ENABLED=1
RUN go build -trimpath -ldflags='-s -w -linkmode external -extldflags "-static"' -o /out/gitpit ./cmd/gitpit

RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/gitpit-runner ./cmd/gitpit-runner

FROM alpine:3 AS runner
RUN apk add --no-cache git ca-certificates tini \
 && adduser -D -u 1000 gitpit \
 && mkdir /data && chown gitpit /data
COPY --from=build /out/gitpit-runner /usr/local/bin/gitpit-runner
USER gitpit
ENV GITPIT_RUNNER_DIR=/data
VOLUME /data
ENTRYPOINT ["tini", "--", "gitpit-runner"]
# Needs GITPIT_URL, GITPIT_REGISTRATION_TOKEN (first start) and docker socket access (group_add) for the docker executor.

FROM alpine:3 AS base
RUN apk add --no-cache git git-daemon ca-certificates tini \
 && adduser -D -u 1000 gitpit \
 && mkdir /data && chown gitpit /data
COPY --from=build /out/gitpit /usr/local/bin/gitpit
USER gitpit
ENV GITPIT_DATA_DIR=/data
VOLUME /data
EXPOSE 3000 2222
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["gitpit", "-healthcheck"]
ENTRYPOINT ["tini", "--", "gitpit"]
# Docker socket access: run with group_add of the host docker group (see docker-compose.yml).

# `--target vm` adds qemu for the vm executor (needs /dev/kvm). xorriso builds the cloud-init ISO.
FROM base AS vm
USER root
RUN apk add --no-cache qemu-system-x86_64 qemu-img xorriso
USER gitpit

# Last stage = default target of a plain `docker build`: the small server image.
FROM base AS runtime
