CREATE TABLE ai_payment_orders (
    id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id),
    provider text NOT NULL CHECK (provider <> ''),
    merchant text NOT NULL CHECK (merchant <> ''),
    environment text NOT NULL CHECK (environment IN ('sandbox','live')),
    amount_minor bigint NOT NULL CHECK (amount_minor > 0),
    currency text NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    credit_cents integer NOT NULL CHECK (credit_cents > 0),
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','failed','paid')),
    receipt text CHECK (receipt <> ''),
    created_at timestamptz NOT NULL DEFAULT now(),
    paid_at timestamptz,
    CHECK ((status = 'paid' AND receipt IS NOT NULL AND paid_at IS NOT NULL)
        OR (status IN ('pending','failed') AND receipt IS NULL AND paid_at IS NULL)),
    UNIQUE (provider, merchant, environment, receipt)
);

ALTER TABLE ledger DROP CONSTRAINT ledger_kind_check;
ALTER TABLE ledger ADD CONSTRAINT ledger_kind_check
    CHECK (kind IN ('topup','ai_charge','ai_refund','ai_payment','ai_payment_sandbox'));
