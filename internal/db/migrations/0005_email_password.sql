-- Readers can also create an account with an email address and password.
ALTER TABLE users ADD COLUMN password_hash text;
-- One account per email address (any letter case), whichever way it signs in.
CREATE UNIQUE INDEX users_email_idx ON users (lower(email));
