CREATE TABLE beta_waitlist (
    user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    feature text NOT NULL,
    joined_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, feature)
);
