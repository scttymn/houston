-- migrate:up
CREATE TABLE auth_identities (
  provider text NOT NULL,
  subject text NOT NULL,
  user_id bigint NOT NULL REFERENCES users (id) ON DELETE CASCADE,
  email_address text NOT NULL DEFAULT '',
  password_digest text NOT NULL DEFAULT '',
  verified_at bigint NOT NULL DEFAULT 0,
  PRIMARY KEY (provider, subject),
  UNIQUE (provider, user_id),
  CHECK (provider <> 'email' OR subject = email_address),
  CHECK (provider = 'email' OR password_digest = '')
);
INSERT INTO auth_identities (provider, subject, user_id, email_address, password_digest, verified_at)
SELECT 'email', email_address, id, email_address, COALESCE(password_digest, ''), unixepoch() FROM users
WHERE email_address <> 'no-email-' || id;
ALTER TABLE users ALTER COLUMN email_address DROP NOT NULL;
ALTER TABLE users ALTER COLUMN password_digest DROP NOT NULL;
CREATE TRIGGER users_email_added_by_old_version AFTER INSERT ON users WHEN NEW.email_address IS NOT NULL
BEGIN
  INSERT INTO auth_identities (provider, subject, user_id, email_address, password_digest, verified_at)
  VALUES ('email', NEW.email_address, NEW.id, NEW.email_address, COALESCE(NEW.password_digest, ''), unixepoch());
END;
CREATE TRIGGER users_email_changed_by_old_version AFTER UPDATE OF email_address, password_digest ON users WHEN NEW.email_address IS NOT NULL
BEGIN
  UPDATE auth_identities SET
    subject = CASE WHEN NEW.email_address IS NOT OLD.email_address THEN NEW.email_address ELSE subject END,
    email_address = CASE WHEN NEW.email_address IS NOT OLD.email_address THEN NEW.email_address ELSE email_address END,
    password_digest = CASE WHEN NEW.password_digest IS NOT OLD.password_digest THEN COALESCE(NEW.password_digest, '') ELSE password_digest END
  WHERE provider = 'email' AND user_id = NEW.id;
END;

-- migrate:down
DROP TRIGGER users_email_changed_by_old_version;
DROP TRIGGER users_email_added_by_old_version;
CREATE TABLE kept_users AS
SELECT u.id, COALESCE(i.email_address, 'no-email-' || u.id) AS email_address, COALESCE(i.password_digest, '') AS password_digest, u.created_at, u.updated_at
FROM users u LEFT JOIN auth_identities i ON i.provider = 'email' AND i.user_id = u.id;
CREATE TABLE kept_sessions AS SELECT * FROM sessions;
DROP TABLE auth_identities;
DELETE FROM sessions;
DROP TABLE users;
CREATE TABLE users (
  id INTEGER PRIMARY KEY,
  email_address TEXT NOT NULL UNIQUE,
  password_digest TEXT NOT NULL,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
INSERT INTO users SELECT * FROM kept_users;
INSERT INTO sessions SELECT * FROM kept_sessions;
DROP TABLE kept_sessions;
DROP TABLE kept_users;
