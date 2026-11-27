-- Anonymous merge requests (milestone 10b, DESIGN §8.2).
ALTER TABLE repos ADD COLUMN anon_mr_moderation boolean NOT NULL DEFAULT true;

-- One row per anonymous MR created, for the per-IP hourly limit (old rows are pruned on insert).
CREATE TABLE anon_mr_events (
    id         bigserial PRIMARY KEY,
    repo_id    bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    ip         text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX anon_mr_events_ip_idx ON anon_mr_events (ip, created_at);
CREATE INDEX anon_mr_events_repo_idx ON anon_mr_events (repo_id);

-- Per-repo bans of an email (lowercased) or an IP.
CREATE TABLE repo_anon_bans (
    repo_id    bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    kind       text NOT NULL CHECK (kind IN ('email', 'ip')),
    value      text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (repo_id, kind, value)
);

CREATE INDEX merge_requests_edit_token_idx ON merge_requests (repo_id, edit_token_hash) WHERE edit_token_hash IS NOT NULL;
