-- Code navigation + code search. Everything blob-level is keyed by (repo_id, blob_sha) so an
-- identical file is parsed/stored once per repo; commit_files maps path -> blob per commit.

CREATE TABLE indexed_blobs (
    repo_id  bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    blob_sha text   NOT NULL,
    is_text  boolean NOT NULL, -- false: binary/generated, never listed in commit_files
    PRIMARY KEY (repo_id, blob_sha)
);

CREATE TABLE blob_symbols (
    repo_id  bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    blob_sha text   NOT NULL,
    name     text   NOT NULL,
    kind     text   NOT NULL,
    line     int    NOT NULL,
    col      int    NOT NULL,
    is_def   boolean NOT NULL
);
CREATE INDEX blob_symbols_lookup_idx ON blob_symbols (repo_id, name, is_def, blob_sha);
CREATE INDEX blob_symbols_blob_idx ON blob_symbols (repo_id, blob_sha);
CREATE INDEX blob_symbols_name_trgm_idx ON blob_symbols USING gin (name gin_trgm_ops);

CREATE TABLE commit_files (
    repo_id    bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    commit_sha text   NOT NULL,
    path       text   NOT NULL,
    blob_sha   text   NOT NULL,
    PRIMARY KEY (repo_id, commit_sha, path)
);
CREATE INDEX commit_files_blob_idx ON commit_files (repo_id, commit_sha, blob_sha);
CREATE INDEX commit_files_gc_idx ON commit_files (repo_id, blob_sha);

-- Text of indexable files (<= 256 KB: tsvector values are limited to 1 MB).
CREATE TABLE file_content_search (
    repo_id  bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    blob_sha text   NOT NULL,
    content  text   NOT NULL,
    tsv      tsvector GENERATED ALWAYS AS (to_tsvector('simple', content)) STORED,
    PRIMARY KEY (repo_id, blob_sha)
);
CREATE INDEX file_content_tsv_idx ON file_content_search USING gin (tsv);
CREATE INDEX file_content_trgm_idx ON file_content_search USING gin (content gin_trgm_ops);

-- queued | indexing | done | error. Also the work queue (status='queued').
CREATE TABLE index_state (
    repo_id     bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    commit_sha  text   NOT NULL,
    status      text   NOT NULL DEFAULT 'queued',
    error       text   NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz,
    PRIMARY KEY (repo_id, commit_sha)
);
CREATE INDEX index_state_queue_idx ON index_state (created_at) WHERE status = 'queued';

-- Written by the post-receive hook, consumed by the indexer (NOTIFY gitpit_index).
CREATE TABLE index_triggers (
    id         bigserial PRIMARY KEY,
    repo_id    bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    ref        text NOT NULL,
    new_sha    text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX index_triggers_repo_id_idx ON index_triggers (repo_id);
