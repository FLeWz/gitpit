-- Global search (/search): substring matching on repo name+description and usernames.
CREATE INDEX repos_search_trgm_idx ON repos USING gin ((name || ' ' || description) gin_trgm_ops);
CREATE INDEX users_username_trgm_idx ON users USING gin (username gin_trgm_ops);
