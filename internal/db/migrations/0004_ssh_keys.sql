CREATE TABLE ssh_keys (
    id           bigserial PRIMARY KEY,
    user_id      bigint NOT NULL REFERENCES users ON DELETE CASCADE,
    title        text NOT NULL,
    fingerprint  text NOT NULL UNIQUE, -- SHA256:...
    public_key   text NOT NULL,
    key_type     text NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz
);
CREATE INDEX ssh_keys_user_idx ON ssh_keys (user_id);
