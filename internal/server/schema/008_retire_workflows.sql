-- Preserve instance IDs, sealed settings, sessions, timelines and legacy archives.
UPDATE runtime_instances
SET active=FALSE, status='stopped', phase=NULL, status_error=NULL
WHERE runtime_type IN ('ap-researcher','ap-architect','ap-developer','ap-reviewer','ap-acceptor');

DELETE FROM runtime_types
WHERE runtime_type IN ('ap-researcher','ap-architect','ap-developer','ap-reviewer','ap-acceptor');

UPDATE sessions
SET takeover=FALSE, source_availability='unavailable', source_availability_reason='runtime_retired',
    source_availability_updated_at=UTC_TIMESTAMP(6), updated_at=UTC_TIMESTAMP(6)
WHERE runtime_type IN ('ap-researcher','ap-architect','ap-developer','ap-reviewer','ap-acceptor')
  AND source_availability='available';

-- A pending node can lack a session. Match by both device and instance from
-- the saved plan. A dispatched workflow may still be running outside RunWeft.
UPDATE team_steps s
JOIN team_runs t ON t.id=s.run_id
JOIN JSON_TABLE(t.plan, '$.nodes[*]' COLUMNS (
    node_id VARCHAR(48) COLLATE utf8mb4_0900_bin PATH '$.id',
    connector_id VARCHAR(48) COLLATE utf8mb4_0900_bin PATH '$.connectorId',
    runtime_id VARCHAR(128) COLLATE utf8mb4_0900_bin PATH '$.runtimeId'
)) n ON n.node_id=s.node_id
JOIN runtime_instances r ON r.connector_id=n.connector_id AND r.runtime_id=n.runtime_id
SET s.status=IF(s.status='pending','failed','unconfirmed'),
    s.detail='旧流程已停用，请核对原任务后重新选择 Agent', s.updated_at=UTC_TIMESTAMP(6)
WHERE t.status IN ('running','stopping') AND s.outcome=''
  AND s.status IN ('pending','dispatching','running','unknown','interrupting')
  AND r.runtime_type IN ('ap-researcher','ap-architect','ap-developer','ap-reviewer','ap-acceptor');
