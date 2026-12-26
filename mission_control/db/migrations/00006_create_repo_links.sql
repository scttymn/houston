-- migrate:up
CREATE TABLE repo_links (
  id INTEGER PRIMARY KEY,
  repo_url TEXT NOT NULL,
  branch TEXT NOT NULL DEFAULT 'main',
  compose_path TEXT NOT NULL DEFAULT 'compose.yml',
  deploy_key_private TEXT NOT NULL,
  deploy_key_public TEXT NOT NULL,
  webhook_secret TEXT NOT NULL DEFAULT '',
  preview TEXT,
  preview_sha TEXT NOT NULL DEFAULT '',
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- migrate:down
DROP TABLE repo_links;
