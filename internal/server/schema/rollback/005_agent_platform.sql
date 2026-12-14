-- Apply offline after backing up the database and before deploying the 004 build.
UPDATE runtime_instances
SET active=FALSE, status='stopped', phase=NULL, status_error=NULL
WHERE runtime_type IN ('ap-researcher','ap-architect','ap-developer','ap-reviewer','ap-acceptor');

DROP TABLE IF EXISTS agent_platform_archive;
DROP TABLE IF EXISTS agent_platform_session_states;
DROP TABLE IF EXISTS agent_platform_runtimes;
DELETE FROM schema_migrations WHERE version = '005_agent_platform.sql';
