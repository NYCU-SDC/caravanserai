-- Without the column a CI token would lose its limit, so none may remain.
DELETE FROM api_tokens WHERE kind = 'ci';
ALTER TABLE api_tokens DROP COLUMN IF EXISTS project_group;
