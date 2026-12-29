ALTER TABLE users ADD COLUMN balance_subcredits integer NOT NULL DEFAULT 0
    CHECK (balance_subcredits >= 0 AND balance_subcredits < 10000000);

ALTER TABLE ledger ADD COLUMN delta_subcredits bigint;
ALTER TABLE ledger DROP CONSTRAINT ledger_delta_check;
ALTER TABLE ledger ADD CONSTRAINT ledger_delta_check
    CHECK (delta <> 0 OR (delta_subcredits IS NOT NULL AND delta_subcredits < 0));

ALTER TABLE ai_requests
    ADD COLUMN reserved_subcredits bigint,
    ADD COLUMN request_key text,
    ADD COLUMN request_fingerprint text,
    ADD COLUMN model text,
    ADD COLUMN input_rate integer,
    ADD COLUMN output_rate integer,
    ADD COLUMN input_tokens integer,
    ADD COLUMN output_tokens integer,
    ADD COLUMN response_text text;

CREATE UNIQUE INDEX ai_request_retry_key ON ai_requests(user_id,request_key) WHERE request_key IS NOT NULL;
