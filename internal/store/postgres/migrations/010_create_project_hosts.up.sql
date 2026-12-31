-- A hostname remains owned until the Project row is deleted, including while
-- termination waits for the Agent to remove its routes.
CREATE TABLE project_hosts (
    host TEXT PRIMARY KEY,
    project_uid TEXT NOT NULL REFERENCES resources(uid) ON DELETE CASCADE
);

CREATE INDEX idx_project_hosts_project_uid ON project_hosts(project_uid);
