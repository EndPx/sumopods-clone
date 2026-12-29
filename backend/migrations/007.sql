CREATE TABLE ai_api_keys (
    id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id),
    name text NOT NULL,
    digest bytea NOT NULL UNIQUE CHECK (octet_length(digest) = 32),
    suffix text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz
);
CREATE INDEX ai_api_keys_user ON ai_api_keys(user_id, created_at DESC);

ALTER TABLE ai_requests ADD COLUMN source text NOT NULL DEFAULT 'legacy'
    CHECK (source IN ('legacy', 'api', 'playground'));
ALTER TABLE ai_requests ADD COLUMN finish_reason text NOT NULL DEFAULT 'stop'
    CHECK (finish_reason IN ('stop', 'length'));
CREATE INDEX ai_completed_usage ON ai_requests(user_id, created_at DESC, id DESC)
    WHERE status = 'completed';
