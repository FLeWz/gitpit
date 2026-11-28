-- Repo "About" sidebar: website URL and topics (validated in internal/repo/about.go).
ALTER TABLE repos ADD COLUMN website text NOT NULL DEFAULT '', ADD COLUMN topics text[] NOT NULL DEFAULT '{}';
CREATE INDEX repos_topics_idx ON repos USING gin (topics);
