-- Pages: a repo admin publishes a branch/folder (served live from git) to a public URL (internal/pages).
CREATE TABLE repo_pages (
    repo_id        bigint PRIMARY KEY REFERENCES repos(id) ON DELETE CASCADE,
    enabled        boolean NOT NULL DEFAULT false,
    branch         text NOT NULL,
    folder         text NOT NULL DEFAULT '/',
    index_file     text NOT NULL DEFAULT 'index.html',
    not_found_file text NOT NULL DEFAULT '404.html',
    https_ack      boolean NOT NULL DEFAULT false, -- admin confirmed that a private repo's files become public
    updated_at     timestamptz NOT NULL DEFAULT now(),
    updated_by     bigint REFERENCES users(id) ON DELETE SET NULL
);
