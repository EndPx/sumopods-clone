ALTER TABLE users ADD COLUMN firebase_uid text UNIQUE;
ALTER TABLE users DROP CONSTRAINT users_authentication_method;
ALTER TABLE users ADD CONSTRAINT users_authentication_method
    CHECK (password_hash IS NOT NULL OR google_subject IS NOT NULL OR firebase_uid IS NOT NULL);
