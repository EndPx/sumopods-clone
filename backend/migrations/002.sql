ALTER TABLE users ALTER COLUMN password_hash DROP NOT NULL;
ALTER TABLE users ADD COLUMN google_subject text UNIQUE;
ALTER TABLE users ADD CONSTRAINT users_authentication_method
    CHECK (password_hash IS NOT NULL OR google_subject IS NOT NULL);
