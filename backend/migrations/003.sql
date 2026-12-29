ALTER TABLE ai_requests ADD COLUMN prepaid boolean NOT NULL DEFAULT true;
ALTER TABLE ai_requests ALTER COLUMN prepaid SET DEFAULT false;
CREATE INDEX ai_requests_reservations ON ai_requests (user_id) WHERE status='reserved';
CREATE TABLE ai_provider_quota (
    starts_at timestamptz NOT NULL,
    period text NOT NULL CHECK (period IN ('minute', 'day')),
    requests integer NOT NULL,
    PRIMARY KEY (starts_at, period)
);
