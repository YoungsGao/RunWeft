package server

import (
	"os"
	"strings"
	"testing"
)

func TestMySQLRetireWorkflows(t *testing.T) {
	a := newTestApp(t, true)
	auth := a.signup(t, "retirement@example.org")
	dev, normal := teamDevice(t, a, auth.AccessToken)
	if a.db.Migrator().HasTable("agent_platform_archive") {
		t.Fatal("fresh installation created obsolete tables")
	}
	// Reconstruct a 007 database with an archived result and a mixed team.
	down, err := os.ReadFile("schema/rollback/008_retire_workflows.sql")
	if err != nil {
		t.Fatal(err)
	}
	for statement := range strings.SplitSeq(string(down), ";") {
		if strings.TrimSpace(statement) != "" {
			if err := a.db.Exec(statement).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := a.db.Exec("INSERT INTO agent_platform_archive VALUES ('local','r1','DONE',1,1,'{}',NOW())").Error; err != nil {
		t.Fatal(err)
	}
	const kind, id, sid = "ap-architect", "rti_abcdefghijklmnoq", "ss-legacy"
	if err := a.db.Create(&runtimeTypeRecord{ConnectorID: dev.id, RuntimeType: kind, Descriptor: []byte("{}"), Present: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := a.db.Create(&runtimeInstance{ConnectorID: dev.id, RuntimeID: id, RuntimeType: kind, Name: "Architect", Active: true, Status: "running"}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := a.createPlatformSession(a.db, dev.id, kind, id, auth.UserID, normal.Project, sid, "Legacy", ""); err != nil {
		t.Fatal(err)
	}
	first, second := normal, normal
	first.ID, first.Runtime = "first", id
	second.ID, second.Runtime = "second", id
	plan := teamPlan{Name: "legacy", Parallel: 1, Nodes: []teamNode{first, second, normal}}
	run, err := a.submitTeam(t.Context(), auth.UserID, teamRequest{plan, "upgrade", "mixed"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.db.Model(&teamStep{}).Where("run_id=? AND node_id=?", run.ID, first.ID).Updates(map[string]any{"status": "running", "session_id": sid}).Error; err != nil {
		t.Fatal(err)
	}

	pool, err := a.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := migrate(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := a.db.Table("agent_platform_archive").Where("run_id='r1'").Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("archive count %d: %v", count, err)
	}
	var history struct {
		Session struct {
			SourceAvailability, Title string
			Takeover                  bool
		}
	}
	a.json("GET", "/sessions/"+sid+"/snapshot", auth.AccessToken, nil).expect(t, 200, &history)
	if history.Session.Title != "Legacy" || history.Session.SourceAvailability != "unavailable" || history.Session.Takeover {
		t.Fatalf("history not preserved as read-only: %+v", history)
	}
	// A stale connector must not release a downstream node with a late event.
	if _, err := resolveSession(a.db, dev.id, sessionIdentity{SessionID: sid}, false); err != errSessionBinding {
		t.Fatalf("retired binding still accepts updates: %v", err)
	}
	var steps []teamStep
	if err := a.db.Find(&steps, "run_id=?", run.ID).Error; err != nil || len(steps) != 3 {
		t.Fatalf("steps: %v %v", steps, err)
	}
	want := map[string]string{first.ID: "unconfirmed", second.ID: "failed", normal.ID: "pending"}
	for _, step := range steps {
		if step.Status != want[step.NodeID] {
			t.Fatalf("unexpected migrated step: %+v", step)
		}
	}
	var devices struct{ Runtimes []struct{ RuntimeID string } }
	a.json("GET", "/connectors/"+dev.id+"/runtimes", auth.AccessToken, nil).expect(t, 200, &devices)
	if len(devices.Runtimes) != 1 || devices.Runtimes[0].RuntimeID != normal.Runtime {
		t.Fatalf("inventory: %+v", devices)
	}
	var health struct {
		EnabledRuntimes, ReadyRuntimes int
		Codex                          string
	}
	a.json("GET", "/connector/health", dev.token, nil).expect(t, 200, &health)
	if health.ReadyRuntimes != 1 || health.EnabledRuntimes != 1 || health.Codex != "running" {
		t.Fatalf("health: %+v", health)
	}
	a.json("GET", "/connectors/"+dev.id+"/agent-platform/health", auth.AccessToken, nil).expect(t, 404, nil)
	if err := checkTargets(a.db, auth.UserID, plan); err == nil {
		t.Fatal("retired instance can still be selected")
	}
	normal.LegacySimulation = true
	plan.Nodes = []teamNode{normal}
	a.json("POST", "/teams/runs", auth.AccessToken, teamRequest{plan, "no real call", "simulate"}).expect(t, 422, nil)
}
