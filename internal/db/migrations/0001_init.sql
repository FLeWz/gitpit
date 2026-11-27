CREATE EXTENSION IF NOT EXISTS pg_trgm;

-- Instance-wide key/value settings (secret, feature switches, ...).
CREATE TABLE settings (
    key   text PRIMARY KEY,
    value text NOT NULL
);
