-- migrate:up
CREATE TABLE setup_codes (
  id INTEGER PRIMARY KEY,
  code_digest TEXT NOT NULL,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- migrate:down
DROP TABLE setup_codes;
