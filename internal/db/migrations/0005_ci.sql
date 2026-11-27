-- CI: pipelines, jobs, runners, variables. Status values are shared by pipelines and jobs.
CREATE TABLE pipelines (
    id            bigserial PRIMARY KEY,
    repo_id       bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    ref           text NOT NULL,
    sha           text NOT NULL,
    source        text NOT NULL,
    status        text NOT NULL DEFAULT 'created'
        CHECK (status IN ('created','pending','running','success','failed','canceled','skipped','manual')),
    error         text NOT NULL DEFAULT '',
    created_by    bigint REFERENCES users ON DELETE SET NULL,
    -- secret exposure, fixed at creation: untrusted (anonymous MR) pipelines get no masked/protected
    -- variables; protected variables need a protected ref (the default branch).
    untrusted     boolean NOT NULL DEFAULT false,
    protected_ref boolean NOT NULL DEFAULT false,
    created_at    timestamptz NOT NULL DEFAULT now(),
    started_at    timestamptz,
    finished_at   timestamptz
);
CREATE INDEX pipelines_repo_id_idx ON pipelines (repo_id, id DESC);
CREATE INDEX pipelines_repo_ref_idx ON pipelines (repo_id, ref, id DESC);
CREATE INDEX pipelines_created_by_idx ON pipelines (created_by);
CREATE INDEX pipelines_active_idx ON pipelines (id) WHERE status IN ('created','pending','running');

CREATE TABLE runner_registration_tokens (
    id         bigserial PRIMARY KEY,
    token_hash text NOT NULL UNIQUE,
    repo_id    bigint REFERENCES repos ON DELETE CASCADE, -- NULL = instance-wide
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX runner_registration_tokens_repo_id_idx ON runner_registration_tokens (repo_id);

CREATE TABLE runners (
    id         bigserial PRIMARY KEY,
    name       text NOT NULL,
    token_hash text NOT NULL UNIQUE,
    tags       text[] NOT NULL DEFAULT '{}',
    executors  text[] NOT NULL DEFAULT '{}',
    version    text NOT NULL DEFAULT '',
    scope      text NOT NULL CHECK (scope IN ('instance','repo')),
    repo_id    bigint REFERENCES repos ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_seen  timestamptz
);
CREATE INDEX runners_repo_id_idx ON runners (repo_id);

CREATE TABLE jobs (
    id               bigserial PRIMARY KEY,
    pipeline_id      bigint NOT NULL REFERENCES pipelines ON DELETE CASCADE,
    repo_id          bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    name             text NOT NULL,
    stage            text NOT NULL,
    stage_idx        int NOT NULL,
    status           text NOT NULL DEFAULT 'created'
        CHECK (status IN ('created','pending','running','success','failed','canceled','skipped','manual')),
    "when"           text NOT NULL DEFAULT 'on_success',
    needs            text[], -- NULL = stage order
    tags             text[] NOT NULL DEFAULT '{}',
    executor         text NOT NULL DEFAULT 'docker',
    image            text NOT NULL DEFAULT '',
    payload          jsonb NOT NULL DEFAULT '{}', -- scripts, variables (no secrets), services, cache, artifacts
    allow_failure    boolean NOT NULL DEFAULT false,
    timeout_seconds  int NOT NULL DEFAULT 3600,
    retry_max        int NOT NULL DEFAULT 0,
    retry_count      int NOT NULL DEFAULT 0,
    runner_id        bigint REFERENCES runners ON DELETE SET NULL,
    cancel_requested boolean NOT NULL DEFAULT false,
    exit_code        int,
    failure_reason   text NOT NULL DEFAULT '',
    heartbeat_at     timestamptz,
    token_hash       text, -- CI_JOB_TOKEN, valid only while status='running'
    trace_bytes      bigint NOT NULL DEFAULT 0, -- bytes received from the runner (log file may be shorter after masking)
    has_artifacts    boolean NOT NULL DEFAULT false,
    created_at       timestamptz NOT NULL DEFAULT now(),
    started_at       timestamptz,
    finished_at      timestamptz
);
CREATE INDEX jobs_pipeline_id_idx ON jobs (pipeline_id);
CREATE INDEX jobs_repo_id_idx ON jobs (repo_id);
CREATE INDEX jobs_runner_id_idx ON jobs (runner_id);
CREATE INDEX jobs_pending_idx ON jobs (id) WHERE status = 'pending';
CREATE INDEX jobs_running_heartbeat_idx ON jobs (heartbeat_at) WHERE status = 'running';
CREATE UNIQUE INDEX jobs_token_hash_key ON jobs (token_hash) WHERE token_hash IS NOT NULL;
CREATE INDEX jobs_finished_at_idx ON jobs (finished_at);

CREATE TABLE ci_variables (
    id          bigserial PRIMARY KEY,
    repo_id     bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    key         text NOT NULL,
    value_enc   bytea NOT NULL, -- nonce || AES-GCM ciphertext, key derived from GITPIT_SECRET
    masked      boolean NOT NULL DEFAULT false,
    protected   boolean NOT NULL DEFAULT false,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (repo_id, key)
);

-- Written by the post-receive hook (separate short process), consumed by the server.
CREATE TABLE pipeline_triggers (
    id         bigserial PRIMARY KEY,
    repo_id    bigint NOT NULL REFERENCES repos ON DELETE CASCADE,
    ref        text NOT NULL,
    old_sha    text NOT NULL,
    new_sha    text NOT NULL,
    user_id    bigint REFERENCES users ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX pipeline_triggers_repo_id_idx ON pipeline_triggers (repo_id);
CREATE INDEX pipeline_triggers_user_id_idx ON pipeline_triggers (user_id);
