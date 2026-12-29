CREATE TABLE users (
    id text PRIMARY KEY,
    email text NOT NULL UNIQUE,
    password_hash bytea NOT NULL,
    balance bigint NOT NULL DEFAULT 0 CHECK (balance >= 0)
);
CREATE TABLE topups (
    id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id),
    amount integer NOT NULL CHECK (amount IN (10,25,50)),
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','confirmed'))
);
CREATE TABLE ai_requests (
    id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id),
    status text NOT NULL CHECK (status IN ('reserved','completed','refunded')), created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE ledger (
    id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id),
    kind text NOT NULL CHECK (kind IN ('topup','ai_charge','ai_refund')),
    reference_id text NOT NULL,
    delta integer NOT NULL CHECK (delta <> 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (kind,reference_id)
);
CREATE INDEX ledger_user ON ledger(user_id,created_at DESC,id);
CREATE TABLE deployments (
    id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id),
    name text NOT NULL,
    status text NOT NULL CHECK (status IN ('starting','running','stopping','stopped','failed')),
    created_at timestamptz NOT NULL DEFAULT now(),
    error text NOT NULL DEFAULT ''
);
CREATE INDEX deployments_user ON deployments(user_id,created_at DESC,id);
