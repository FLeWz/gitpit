-- Releases: a git tag + title + markdown notes + uploaded files. Asset bytes live on disk at
-- <DataDir>/releases/<repo_id>/<release_id>/<asset_id>; only the display name is user text.
CREATE TABLE releases (
    id           bigserial PRIMARY KEY,
    repo_id      bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    tag_name     text NOT NULL,
    title        text NOT NULL,
    body         text NOT NULL DEFAULT '',
    draft        boolean NOT NULL DEFAULT false,
    prerelease   boolean NOT NULL DEFAULT false,
    author_id    bigint NOT NULL REFERENCES users ON DELETE CASCADE,
    created_at   timestamptz NOT NULL DEFAULT now(),
    published_at timestamptz,
    UNIQUE (repo_id, tag_name)
);
CREATE INDEX releases_repo_created_idx ON releases (repo_id, created_at DESC, id DESC);
CREATE INDEX releases_repo_published_idx ON releases (repo_id, published_at DESC, id DESC) WHERE NOT draft AND NOT prerelease;
CREATE INDEX releases_author_idx ON releases (author_id);

CREATE TABLE release_assets (
    id             bigserial PRIMARY KEY,
    release_id     bigint NOT NULL REFERENCES releases ON DELETE CASCADE,
    name           text NOT NULL,
    size           bigint NOT NULL,
    content_type   text NOT NULL DEFAULT 'application/octet-stream',
    sha256         text NOT NULL,
    download_count bigint NOT NULL DEFAULT 0,
    uploader_id    bigint NOT NULL REFERENCES users ON DELETE CASCADE,
    created_at     timestamptz NOT NULL DEFAULT now(),
    UNIQUE (release_id, name)
);
CREATE INDEX release_assets_uploader_idx ON release_assets (uploader_id);
