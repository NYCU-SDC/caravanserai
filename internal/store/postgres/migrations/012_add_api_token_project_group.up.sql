-- 012_add_api_token_project_group.up.sql
--
-- The ProjectGroup a CI token is limited to (ADR-0038). Empty for Node and user
-- tokens. The name is not a foreign key: a token outlives its Group, and then
-- matches no Project.

ALTER TABLE api_tokens ADD COLUMN IF NOT EXISTS project_group TEXT NOT NULL DEFAULT '';
