-- Per-repo number sequences, one row per (repo, kind); merge requests reuse it with kind='mr'.
-- Allocation is INSERT .. ON CONFLICT DO UPDATE .. RETURNING inside the creating tx: the row lock serialises concurrent creators.
CREATE TABLE repo_counters (
    repo_id bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    kind    text   NOT NULL,
    next    bigint NOT NULL DEFAULT 1,
    PRIMARY KEY (repo_id, kind)
);

CREATE TABLE issues (
    id          bigserial PRIMARY KEY,
    repo_id     bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    number      bigint NOT NULL,
    author_id   bigint NOT NULL REFERENCES users ON DELETE CASCADE,
    title       text NOT NULL,
    body        text NOT NULL DEFAULT '',
    state       text NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'closed')),
    assignee_id bigint REFERENCES users ON DELETE SET NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    closed_at   timestamptz,
    search      tsvector GENERATED ALWAYS AS (to_tsvector('english', title || ' ' || body)) STORED,
    UNIQUE (repo_id, number)
);
CREATE INDEX issues_repo_state_idx ON issues (repo_id, state, number DESC);
CREATE INDEX issues_author_idx ON issues (author_id);
CREATE INDEX issues_assignee_idx ON issues (assignee_id) WHERE assignee_id IS NOT NULL;
CREATE INDEX issues_search_idx ON issues USING gin (search);

CREATE TABLE issue_comments (
    id         bigserial PRIMARY KEY,
    issue_id   bigint NOT NULL REFERENCES issues ON DELETE CASCADE,
    author_id  bigint NOT NULL REFERENCES users ON DELETE CASCADE,
    body       text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX issue_comments_issue_idx ON issue_comments (issue_id, id);
CREATE INDEX issue_comments_author_idx ON issue_comments (author_id);

CREATE TABLE labels (
    id      bigserial PRIMARY KEY,
    repo_id bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    name    text NOT NULL,
    color   text NOT NULL DEFAULT '#6e7781',
    UNIQUE (repo_id, name)
);

CREATE TABLE issue_labels (
    issue_id bigint NOT NULL REFERENCES issues ON DELETE CASCADE,
    label_id bigint NOT NULL REFERENCES labels ON DELETE CASCADE,
    PRIMARY KEY (issue_id, label_id)
);
CREATE INDEX issue_labels_label_idx ON issue_labels (label_id);
