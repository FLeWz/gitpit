-- Merge requests. author_id is NULL only for anonymous MRs (milestone 10b: anon_name/anon_email/edit_token_hash).
-- Push-flow MRs have no source branch (source_branch = ''): their head lives at refs/merge-requests/<iid>/head.
CREATE TABLE merge_requests (
    id              bigserial PRIMARY KEY,
    repo_id         bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    iid             bigint NOT NULL,
    author_id       bigint REFERENCES users ON DELETE CASCADE,
    anon_name       text NOT NULL DEFAULT '',
    anon_email      text NOT NULL DEFAULT '',
    edit_token_hash text,
    title           text NOT NULL,
    description     text NOT NULL DEFAULT '',
    source_branch   text NOT NULL DEFAULT '',
    target_branch   text NOT NULL,
    topic           text NOT NULL DEFAULT '',
    head_sha        text NOT NULL,
    base_sha        text NOT NULL DEFAULT '',
    state           text NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'closed', 'merged', 'pending_review')),
    source          text NOT NULL DEFAULT 'web' CHECK (source IN ('web', 'push', 'anonymous')),
    merged_by       bigint REFERENCES users ON DELETE SET NULL,
    merged_at       timestamptz,
    merge_sha       text NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    search          tsvector GENERATED ALWAYS AS (to_tsvector('english', title || ' ' || description)) STORED,
    UNIQUE (repo_id, iid),
    CHECK (author_id IS NOT NULL OR source = 'anonymous')
);
CREATE INDEX merge_requests_repo_state_idx ON merge_requests (repo_id, state, iid DESC);
CREATE INDEX merge_requests_repo_topic_idx ON merge_requests (repo_id, topic) WHERE topic <> '';
CREATE INDEX merge_requests_repo_source_idx ON merge_requests (repo_id, source_branch) WHERE source_branch <> '';
CREATE INDEX merge_requests_author_idx ON merge_requests (author_id);
CREATE INDEX merge_requests_merged_by_idx ON merge_requests (merged_by) WHERE merged_by IS NOT NULL;
CREATE INDEX merge_requests_search_idx ON merge_requests USING gin (search);

-- kind 'comment' is a user comment (inline when path <> ''); other kinds are timeline events (body = detail).
CREATE TABLE mr_comments (
    id         bigserial PRIMARY KEY,
    mr_id      bigint NOT NULL REFERENCES merge_requests ON DELETE CASCADE,
    author_id  bigint REFERENCES users ON DELETE CASCADE,
    anon_name  text NOT NULL DEFAULT '',
    kind       text NOT NULL DEFAULT 'comment' CHECK (kind IN ('comment', 'closed', 'reopened', 'merged', 'updated')),
    body       text NOT NULL DEFAULT '',
    path       text NOT NULL DEFAULT '',
    line       integer NOT NULL DEFAULT 0,
    side       text NOT NULL DEFAULT '' CHECK (side IN ('', 'old', 'new')),
    commit_sha text NOT NULL DEFAULT '',
    parent     bigint REFERENCES mr_comments ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX mr_comments_mr_idx ON mr_comments (mr_id, id);
CREATE INDEX mr_comments_author_idx ON mr_comments (author_id) WHERE author_id IS NOT NULL;
CREATE INDEX mr_comments_parent_idx ON mr_comments (parent) WHERE parent IS NOT NULL;

CREATE TABLE mr_approvals (
    mr_id      bigint NOT NULL REFERENCES merge_requests ON DELETE CASCADE,
    user_id    bigint NOT NULL REFERENCES users ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (mr_id, user_id)
);
CREATE INDEX mr_approvals_user_idx ON mr_approvals (user_id);

-- MR pipeline triggers (written by the proc-receive hook or the web server; consumed like push triggers).
ALTER TABLE pipeline_triggers ADD COLUMN mr_id bigint REFERENCES merge_requests ON DELETE CASCADE;
CREATE INDEX pipeline_triggers_mr_id_idx ON pipeline_triggers (mr_id) WHERE mr_id IS NOT NULL;
