CREATE TABLE protected_branches (
    id                 bigserial PRIMARY KEY,
    repo_id            bigint NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    pattern            text NOT NULL CHECK (pattern <> ''),
    block_force_push   boolean NOT NULL DEFAULT true,
    require_mr         boolean NOT NULL DEFAULT false,
    require_pipeline   boolean NOT NULL DEFAULT false,
    UNIQUE (repo_id, pattern)
);
