ALTER TABLE repos
    ADD COLUMN import_status text NOT NULL DEFAULT 'none' CHECK (import_status IN ('none','pending','running','done','failed')),
    ADD COLUMN import_error  text NOT NULL DEFAULT '';
