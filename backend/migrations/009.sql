ALTER TABLE ai_api_keys
    ADD COLUMN budget_subcredits bigint CHECK (budget_subcredits > 0 AND budget_subcredits <= 9007199254740991),
    ADD COLUMN allowed_models text[] NOT NULL DEFAULT '{}';

ALTER TABLE ai_requests ADD COLUMN api_key_id text REFERENCES ai_api_keys(id);
CREATE INDEX ai_requests_api_key ON ai_requests(api_key_id) WHERE api_key_id IS NOT NULL;
