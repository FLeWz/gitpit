CREATE TABLE repos (
    id                       bigserial PRIMARY KEY,
    owner_id                 bigint NOT NULL REFERENCES users ON DELETE CASCADE,
    name                     text NOT NULL,
    description              text NOT NULL DEFAULT '',
    visibility               text NOT NULL DEFAULT 'private' CHECK (visibility IN ('public', 'private')),
    default_branch           text NOT NULL DEFAULT 'main',
    archived                 boolean NOT NULL DEFAULT false,
    merge_requests_enabled   boolean NOT NULL DEFAULT true,
    issues_enabled           boolean NOT NULL DEFAULT true,
    anonymous_merge_requests boolean NOT NULL DEFAULT false,
    mr_merge_strategy        text NOT NULL DEFAULT 'merge' CHECK (mr_merge_strategy IN ('merge', 'squash', 'rebase')),
    created_at               timestamptz NOT NULL DEFAULT now(),
    updated_at               timestamptz NOT NULL DEFAULT now(),
    pushed_at                timestamptz
);
-- also serves owner_id lookups (leading column).
CREATE UNIQUE INDEX repos_owner_name_key ON repos (owner_id, lower(name));
CREATE INDEX repos_owner_visibility_idx ON repos (owner_id, visibility);
CREATE INDEX repos_owner_updated_idx ON repos (owner_id, updated_at DESC);

CREATE TABLE repo_collaborators (
    repo_id bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    user_id bigint NOT NULL REFERENCES users ON DELETE CASCADE,
    level   text NOT NULL CHECK (level IN ('read', 'write', 'admin')),
    PRIMARY KEY (repo_id, user_id)
);
CREATE INDEX repo_collaborators_user_id_idx ON repo_collaborators (user_id);
