-- migrate:up
ALTER TABLE projects ADD COLUMN default_subdomain INTEGER NOT NULL DEFAULT 1;
ALTER TABLE projects ADD COLUMN cloudflare_auto_config INTEGER NOT NULL DEFAULT 1;
ALTER TABLE projects ADD COLUMN domain_lease_token TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN domain_lease_expires_at DATETIME;
ALTER TABLE projects ADD COLUMN dns_initialized INTEGER NOT NULL DEFAULT 0;
ALTER TABLE project_copies ADD COLUMN forced_default_subdomain INTEGER NOT NULL DEFAULT 0;
UPDATE projects SET dns_initialized = 1
WHERE EXISTS (SELECT 1 FROM deploys WHERE deploys.project_id = projects.id AND (deploys.status = 'go' OR deploys.switched_at IS NOT NULL));
WITH RECURSIVE copy_chain(from_project_id, project_id, to_name, host, last_id) AS (
  SELECT c.from_project_id, c.project_id, c.to_name, h.value, c.id
  FROM project_copies c
  JOIN json_each(c.handed_over) h
  WHERE c.from_project_id IS NOT NULL
    AND c.handed_over_at IS NOT NULL
    AND c.undone_at IS NULL
  UNION
  SELECT ch.from_project_id, next.project_id, next.to_name, ch.host, next.id
  FROM copy_chain ch
  JOIN project_copies next
    ON next.id > ch.last_id
    AND next.handed_over_at IS NOT NULL
    AND next.undone_at IS NULL
    AND (
      (ch.project_id IS NOT NULL AND next.from_project_id = ch.project_id)
      OR (ch.project_id IS NULL AND next.from_project_id IS NULL AND next.from_name = ch.to_name)
    )
  JOIN json_each(next.handed_over) nh ON nh.value = ch.host
),
copy_owned(from_project_id, host) AS (
  SELECT DISTINCT ch.from_project_id, ch.host
  FROM copy_chain ch
  JOIN projects cp ON cp.id = ch.project_id
  WHERE cp.id != ch.from_project_id
    AND (
      EXISTS (SELECT 1 FROM json_each(cp.domains) cd WHERE cd.value = ch.host)
      OR (
        cp.default_subdomain = 1
        AND EXISTS (
          SELECT 1 FROM installations i
          WHERE i.base_domain != '' AND (cp.name || '.' || i.base_domain) = ch.host
        )
      )
    )
)
UPDATE projects
SET domains = COALESCE(
  (
    SELECT json_group_array(d.value)
    FROM json_each(projects.domains) d
    WHERE NOT EXISTS (
      SELECT 1 FROM copy_owned o
      WHERE o.from_project_id = projects.id AND o.host = d.value
    )
  ),
  '[]'
),
domain_states = COALESCE(
  (
    SELECT json_group_object(s.key, CASE WHEN s.type IN ('object', 'array') THEN json(s.value) ELSE s.value END)
    FROM json_each(projects.domain_states) s
    WHERE NOT EXISTS (
      SELECT 1 FROM copy_owned o
      WHERE o.from_project_id = projects.id AND o.host = s.key
    )
  ),
  '{}'
)
WHERE EXISTS (
  SELECT 1 FROM copy_owned o WHERE o.from_project_id = projects.id
);

-- migrate:down
ALTER TABLE project_copies DROP COLUMN forced_default_subdomain;
ALTER TABLE projects DROP COLUMN dns_initialized;
ALTER TABLE projects DROP COLUMN domain_lease_expires_at;
ALTER TABLE projects DROP COLUMN domain_lease_token;
ALTER TABLE projects DROP COLUMN cloudflare_auto_config;
ALTER TABLE projects DROP COLUMN default_subdomain;
