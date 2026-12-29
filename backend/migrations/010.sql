CREATE TABLE support_tickets (
    id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id),
    request_key text NOT NULL,
    subject text NOT NULL CHECK (char_length(subject) BETWEEN 1 AND 120),
    category text NOT NULL CHECK (category IN ('technical', 'billing', 'feature', 'other')),
    service text NOT NULL CHECK (service IN ('account', 'ai', 'apps', 'billing', 'other')),
    priority text NOT NULL CHECK (priority IN ('low', 'normal', 'urgent')),
    description text NOT NULL CHECK (char_length(description) BETWEEN 1 AND 3000),
    status text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'in_progress', 'resolved')),
    status_note text NOT NULL DEFAULT '' CHECK (char_length(status_note) <= 1000),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (user_id, request_key)
);

CREATE INDEX support_tickets_user_created ON support_tickets(user_id, created_at DESC, id DESC);
