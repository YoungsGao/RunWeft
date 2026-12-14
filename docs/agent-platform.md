# Agent Platform integration

Go Server exposes five independently configured entry points for the full Agent Platform workflow. The Python engine runs the specialist stages in order, including its internal gate. The selected role identifies the runtime instance in configuration and monitoring.

Before configuring the Connector, apply the [companion patch](../integrations/agents-anywhere/README.md#4-可选的-agent-platform-五阶段流程) to the separate Agent Platform checkout. The [custom team scheduler](team-orchestration.md) can also run without this service.

## Configure a Connector

1. Set the same `AGENT_PLATFORM_API_KEY` in the Agent Platform and Connector processes. In the Agent Platform checkout, run `ap serve --port 8000`. The machine API uses bearer authentication. The dashboard uses its existing credential.
2. Configure the endpoint as seen from the Connector. The sample assumes a Windows Connector reaching the Platform in WSL through localhost. Set `wsl_paths: true` to translate a project path such as `D:\work\project` to `/mnt/d/work/project`. An absolute Linux workspace path can also be used.
3. Import [configs/agent-platform.yaml](../configs/agent-platform.yaml) on the connector owner account. The document stores environment references for API keys and can be exported and reimported. The Go Server reconciles offline declarations when the Connector connects. Omitted previously declared types are disabled. The import returns `saved` once the database write succeeds. Check health to confirm the instances started.

| Method | Connector-scoped path |
| --- | --- |
| POST | `/api/v2/connectors/{connectorId}/agent-platform/config/import` |
| GET | `/api/v2/connectors/{connectorId}/agent-platform/config/export` |
| GET | `/api/v2/connectors/{connectorId}/agent-platform/health` |

Send the YAML as `Content-Type: application/yaml`. The health response includes connector availability, instance lifecycle statuses and mirrored run counts by stage. It returns HTTP 503 when the Connector is offline or an enabled instance is unready. The local `GET /api/control/health` uses the machine key and reports SQLite run counts by stage.

Use `profile: fake` with `scenario: happy` for a deterministic smoke test. The default `mixed` uses the Platform's mixed provider routing. The `real` profile enables the real acceptance backend as well. Both profiles need a Git project and the configured provider environments. `budget_per_request` sets the run's Claude USD budget, subject to the existing per-invocation limit.

## Create and follow a run

Create a project with the workflow workspace and call `POST /api/v2/sessions/create-and-start`. Use the `runtimeId` returned by import or the runtime inventory.

~~~json
{
  "connectorId": "connector-id",
  "projectId": "project-id",
  "runtime": "ap-researcher",
  "runtimeId": "rti_instance_id",
  "clientMessageId": "request-001",
  "content": "Implement the sample workflow"
}
~~~

The response binds the Go session to the Agent Platform run ID in `externalSessionId`. Poll `GET /api/v2/sessions/{sessionId}/runtime/state` or stream `GET /api/v2/sessions/{sessionId}/events` with `Accept: text/event-stream`. Use `Last-Event-ID` to recover the durable timeline. If the stream emits `session.refetch_required`, obtain a fresh `/snapshot` and continue from its `eventCursor`.

| Agent Platform stage | Runtime Protocol status |
| --- | --- |
| RESEARCHING, ARCHITECTING, DEVELOPING, GATING, REVIEWING, ACCEPTING | running |
| AWAITING_HUMAN | waiting_approval |
| DONE, ABORTED | idle |

`metadata.ap_state` retains the exact stage and `metadata.ap_version` identifies the transition version. Workspace prompts and agent messages are timeline items. A text clarification submitted to `POST /api/v2/sessions/{sessionId}/runtime/messages` resumes a workflow waiting for input. Runtime notices also expose resume and abort actions for that checkpoint. `POST /api/v2/sessions/{sessionId}/runtime/interrupt` cancels the worker and transitions the run to ABORTED. Create a fresh session for each new workflow request.

## Storage and rollback

The Engine commits execution state and source events to SQLite. The Connector reads SSE and publishes live Runtime Protocol v1.1 updates over its WebSocket. An acknowledged ingest mirrors the timeline and latest stage to MySQL before the Connector advances its SSE cursor. Replays use stable event IDs. The control plane reads mirrored state and history while the Connector is offline.

The Platform stores its database at `$AP_HOME/ap.db`. The YAML `sqlite_path` records the source path for historical migration. Pass the actual path to the sync script. Repeated imports update `agent_platform_archive` with newer snapshots. The script uses a read-only SQLite connection and a MySQL 8 client.

~~~bash
python scripts/sync_agent_platform.py --sqlite /path/to/ap.db \
  --source local-platform --database agents_anywhere \
  --mysql-defaults /path/to/mysql-client.cnf
~~~

The server applies schema 007 at startup. See [team orchestration](team-orchestration.md) for the new scheduler and the 007 rollback procedure. After returning to 006, to return to 005, back up the database, stop the server and apply [the delivery rollback](../internal/server/schema/rollback/006_message_deliveries.sql). This removes delivery tracking data. For rollback, stop the integrated Connector and Go Server, back up MySQL, apply [the down migration](../internal/server/schema/rollback/005_agent_platform.sql), and deploy the build that expects schema 004. The down migration deactivates the Agent Platform instances and removes the new configuration, state projection and archive tables. Shared session and timeline records are retained.

## Regression coverage

The [regression matrix](regression-properties.md) links past failures to generated tests. See the [Windows workstation guide](runweft-workstation.md) for the shared client source files and companion patches.

## Verification

Run `uv run pytest -q tests/test_ap_agent.py` in the Connector checkout and `pytest -q tests/integration/test_control_api.py` in the Agent Platform checkout. For Go integration, start an isolated Platform instance and MySQL 8 database. Set `AA_TEST_AP_URL`, `AA_TEST_AP_REPO`, `AA_TEST_CONNECTOR_PYTHON`, `AGENT_PLATFORM_API_KEY` and `AA_TEST_MYSQL_DSN`. Use the Python executable from the Connector environment and a repository path reachable by the Platform. The integration launches the real Python Connector and submits 100 concurrent sessions to the fake engine adapters.

For the tested Windows-to-WSL setup, connect Go directly to the WSL MySQL address or run both services in the same network namespace. Benchmarking through Windows localhost forwarding added a delay to MySQL prepared statements. Use the default DSN parameter handling for the Server's JSON writes.

~~~bash
go test -count=1 ./internal/runtimes ./internal/server -run '^TestAgentPlatform'
~~~
