-- +goose Up
ALTER TABLE projects ADD COLUMN default_subdomain INTEGER NOT NULL DEFAULT 1;
ALTER TABLE projects ADD COLUMN retiring_domains TEXT NOT NULL DEFAULT '{}';
ALTER TABLE deploys ADD COLUMN default_subdomain INTEGER;
ALTER TABLE deploys ADD COLUMN domains TEXT;

-- +goose Down
ALTER TABLE deploys DROP COLUMN domains;
ALTER TABLE deploys DROP COLUMN default_subdomain;
ALTER TABLE projects DROP COLUMN retiring_domains;
ALTER TABLE projects DROP COLUMN default_subdomain;
