-- OCI image registry (internal/registry). Blob bytes live on disk (DataDir/registry/blobs), shared across
-- repos; access is per repo through registry_repo_blobs.
CREATE TABLE registry_blobs (
    digest     text PRIMARY KEY,
    size       bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE registry_repo_blobs (
    repo_id    bigint NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    digest     text NOT NULL REFERENCES registry_blobs(digest) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (repo_id, digest)
);
CREATE INDEX registry_repo_blobs_digest_idx ON registry_repo_blobs (digest);
CREATE TABLE registry_manifests (
    id         bigserial PRIMARY KEY,
    repo_id    bigint NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    image_path text NOT NULL DEFAULT '',
    digest     text NOT NULL,
    media_type text NOT NULL,
    size       bigint NOT NULL,
    body       bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (repo_id, image_path, digest)
);
CREATE TABLE registry_tags (
    repo_id     bigint NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    image_path  text NOT NULL DEFAULT '',
    tag         text NOT NULL,
    manifest_id bigint NOT NULL REFERENCES registry_manifests(id) ON DELETE CASCADE,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (repo_id, image_path, tag)
);
CREATE INDEX registry_tags_manifest_idx ON registry_tags (manifest_id);
-- Upload sessions; the bytes received so far are the size of DataDir/registry/uploads/<uuid>.
CREATE TABLE registry_uploads (
    uuid       text PRIMARY KEY,
    repo_id    bigint NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    started_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX registry_uploads_repo_idx ON registry_uploads (repo_id);
CREATE INDEX registry_uploads_started_idx ON registry_uploads (started_at);
-- Per-repo switch for the privileged docker:dind job service (runner protocol `docker_in_docker`); instance admins only.
ALTER TABLE repos ADD COLUMN docker_in_docker boolean NOT NULL DEFAULT false;
