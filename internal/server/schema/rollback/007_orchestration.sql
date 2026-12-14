DROP TABLE IF EXISTS tool_grants;
DROP TABLE IF EXISTS team_steps;
DROP TABLE IF EXISTS team_runs;
DROP TABLE IF EXISTS team_templates;
DELETE FROM schema_migrations WHERE version = '007_orchestration.sql';
