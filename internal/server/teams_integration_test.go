package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/quick"
	"time"

	"github.com/gin-gonic/gin"
)

func TestTeamGraphProperties(t *testing.T) {
	if err := quick.Check(func(length uint8) bool {
		p := teamPlan{Name: "demo", Parallel: 3}
		for i := 0; i < int(length%15)+2; i++ {
			n := teamNode{ID: fmt.Sprint(i), Name: "role", Connector: "d", Project: "p", Runtime: "r"}
			if i > 0 {
				n.Depends = []string{fmt.Sprint(i - 1)}
			}
			p.Nodes = append([]teamNode{n}, p.Nodes...)
		}
		order, err := teamOrder(p.Nodes)
		if err != nil || len(order) != len(p.Nodes) || validatePlan(p) != nil {
			return false
		}
		for i, n := range order {
			if n.ID != fmt.Sprint(i) {
				return false
			}
		}
		p.Nodes[len(p.Nodes)-1].Depends = []string{p.Nodes[0].ID}
		if validatePlan(p) == nil {
			return false
		}
		p.Nodes[len(p.Nodes)-1].Depends = []string{"missing"}
		return validatePlan(p) != nil
	}, nil); err != nil {
		t.Fatal(err)
	}
}
func teamDevice(t *testing.T, a testApp, owner string) (enrolledDevice, teamNode) {
	t.Helper()
	dev := a.enroll(t, owner)
	a.ingest(t, dev, inputNotice("session.meta.upsert", sessionInput("seed-"+dev.id, "codex", "codex", "/work")))
	var p project
	if err := a.db.Take(&p, "connector_id = ?", dev.id).Error; err != nil {
		t.Fatal(err)
	}
	if err := a.db.Create(&runtimeInstance{ConnectorID: dev.id, RuntimeID: "codex", RuntimeType: "codex", Name: "Codex", Active: true, Status: "running"}).Error; err != nil {
		t.Fatal(err)
	}
	return dev, teamNode{ID: "a", Name: "writer", Runtime: "codex", Project: p.ID, Connector: dev.id}
}
func TestMySQLTeamDispatch(t *testing.T) {
	a := newTestApp(t, true)
	owner := a.signup(t, "team@example.org").AccessToken
	other := a.signup(t, "other@example.org").AccessToken
	d1, left := teamDevice(t, a, owner)
	d2, right := teamDevice(t, a, owner)
	right.ID, right.Name = "b", "reviewer"
	merge := left
	merge.ID = "c"
	merge.Depends = []string{"a", "b"}
	left.Model, left.Permission = "astra-high", "ask"
	right.Model, right.Permission = "other-low", "auto"
	ready := make(chan struct{}, 2)
	sent := make(chan connectorRequest, 10)
	stopped := make(chan connectorRequest, 10)
	for _, dev := range []enrolledDevice{d1, d2} {
		startWorkflowConnector(t, a, dev, func(req connectorRequest) any {
			switch req.Method {
			case "connector.deviceSettings.apply":
				ready <- struct{}{}
			case "session.create":
				sent <- req
				return gin.H{"turnId": "initial", "externalSessionId": "native-" + jsonText(req.Params["sessionId"])}
			case "session.capabilities":
				v := workflowCapabilities("session.interrupt", "session.commands")
				objectValue(v["capabilitySet"])["metadata"] = gin.H{"control": gin.H{"turnId": "initial"}}
				return v
			case "session.commands":
				return gin.H{"commands": []any{gin.H{"id": "compact", "enabled": true}, gin.H{"id": "disabled", "enabled": false}}}
			case "session.command.execute":
				if req.Params["command"] != "compact" {
					t.Error("invalid command")
				}
				return gin.H{"ok": true, "command": "compact"}
			case "session.interrupt":
				stopped <- req
			}
			return gin.H{}
		})
	}
	waitWorkflow(t, func() bool { return a.hub.Online(d1.id) && a.hub.Online(d2.id) })
	for range 2 {
		select {
		case <-ready:
		case <-time.After(time.Second * 5):
			t.Fatal("attach timeout")
		}
	}
	if err := a.db.Model(&runtimeInstance{}).Where("connector_id IN ?", []string{d1.id, d2.id}).UpdateColumn("status", "running").Error; err != nil {
		t.Fatal(err)
	}
	req := teamRequest{Plan: teamPlan{Name: "team", Parallel: 2, Nodes: []teamNode{merge, right, left}}, Goal: "test", RequestID: "once"}
	a.json("POST", "/teams/templates", owner, req.Plan).expect(t, 200, nil)
	a.json("POST", "/teams/templates", other, req.Plan).expect(t, 404, nil)
	mismatched := left
	mismatched.Project = right.Project
	a.json("POST", "/teams/templates", owner, teamPlan{Name: "swapped", Parallel: 1, Nodes: []teamNode{mismatched}}).expect(t, 404, nil)
	var run, replay teamRun
	a.json("POST", "/teams/runs", owner, req).expect(t, 202, &run)
	a.json("POST", "/teams/runs", owner, req).expect(t, 202, &replay)
	if replay.ID != run.ID || len(run.Steps) != 3 {
		t.Fatal("replayed run", run)
	}
	a.json("GET", "/teams/runs/"+run.ID, other, nil).expect(t, 404, nil)
	var summary []teamRun
	a.json("GET", "/teams/runs?summary=1", owner, nil).expect(t, 200, &summary)
	if len(summary) != 1 || summary[0].ID != run.ID || strings.Contains(string(summary[0].Plan), "nodes") || !strings.Contains(string(summary[0].Plan), "team") {
		t.Fatal("wrong run summary")
	}
	var full []teamRun
	a.json("GET", "/teams/runs", owner, nil).expect(t, 200, &full)
	if len(full) != 1 || !strings.Contains(string(full[0].Plan), "nodes") {
		t.Fatal("legacy list lost plan")
	}
	req.Goal = "modified"
	a.json("POST", "/teams/runs", owner, req).expect(t, 409, nil)
	take := func(ch chan connectorRequest) connectorRequest {
		t.Helper()
		select {
		case r := <-ch:
			return r
		case <-time.After(6 * time.Second):
			var latest teamRun
			a.json("GET", "/teams/runs/"+run.ID, owner, nil).expect(t, 200, &latest)
			t.Fatalf("missing request %+v", latest.Steps)
		}
		return connectorRequest{}
	}
	first, second := take(sent), take(sent)
	for _, r := range []connectorRequest{first, second} {
		sel := objectValue(r.Params["selections"])
		want := left
		if strings.Contains(jsonText(r.Params["content"]), "· "+right.Name) {
			want = right
		}
		if sel["model"] != want.Model || sel["permission"] != want.Permission {
			t.Fatalf("incorrect child selections: %v", sel)
		}
	}
	end := func(r connectorRequest, text, outcome string) {
		sid := jsonText(r.Params["sessionId"])
		var row session
		if err := a.db.Take(&row, "id = ?", sid).Error; err != nil {
			t.Fatal(err)
		}
		d := d1
		if row.ConnectorID == d2.id {
			d = d2
		}
		a.ingest(t, d, withItem(sid, itemInput(sid, "msg", text, 1, 1)), inputNotice("session.turnEnded", gin.H{"sessionId": sid, "turnId": "initial", "outcome": outcome}))
	}
	path := "/sessions/" + jsonText(first.Params["sessionId"]) + "/runtime/commands"
	for _, cmd := range []string{"disabled", "unknown", "kill-chatgpt"} {
		a.json("POST", path, owner, gin.H{"command": cmd}).expect(t, 409, nil)
	}
	a.json("POST", path, owner, gin.H{"command": "compact", "raw": "/other"}).expect(t, 422, nil)
	a.json("POST", path, owner, gin.H{"command": "compact", "raw": "/compact"}).expect(t, 200, nil)
	end(first, "left-secret-result", "completed")
	select {
	case <-sent:
		t.Fatal("premature merge")
	case <-time.After(1150 * time.Millisecond):
	}
	end(second, "right-secret-result", "completed")
	third := take(sent)
	if third.Params["selections"] != nil {
		t.Fatal("default child inherited sibling settings")
	}
	for _, value := range []string{"left-secret-result", "right-secret-result"} {
		if !strings.Contains(jsonText(third.Params["content"]), value) {
			t.Fatalf("missing result: %v", third.Params)
		}
	}
	a.json("POST", "/teams/runs/"+run.ID+"/stop", owner, nil).expect(t, 202, nil)
	if r := take(stopped); r.Params["expectedTurnId"] != "initial" || r.Params["sessionId"] != third.Params["sessionId"] {
		t.Fatal("wrong stop")
	}
	end(third, "cancelled", "interrupted")
	waitWorkflow(t, func() bool {
		var result teamRun
		a.json("GET", "/teams/runs/"+run.ID, owner, nil).expect(t, 200, &result)
		return result.Status == "stopped"
	})
	if len(sent) != 0 {
		t.Fatal("duplicate submission")
	}
}
func TestMySQLToolGrants(t *testing.T) {
	a := newTestApp(t, true)
	owner := a.signup(t, "tools@example.org").AccessToken
	d, n := teamDevice(t, a, owner)
	other, _ := teamDevice(t, a, owner)
	var grant struct {
		Token string
		Grant toolGrant
	}
	a.json("POST", "/teams/grants", owner, gin.H{"devices": []string{d.id}}).expect(t, 201, &grant)
	rpc := func(name string, args gin.H) testResponse {
		return a.json("POST", "/mcp", grant.Token, gin.H{"id": 1, "jsonrpc": "2.0", "method": "tools/call", "params": gin.H{"name": name, "arguments": args}})
	}
	res := rpc("list_devices", nil)
	res.expect(t, 200, nil)
	if !strings.Contains(string(res.body), d.id) || strings.Contains(string(res.body), other.id) {
		t.Fatalf("scope %s", res.body)
	}
	res = rpc("stop_session", gin.H{"session_id": "seed-" + d.id})
	if !strings.Contains(string(res.body), "unauthorized") {
		t.Fatal("write allowed")
	}
	res = rpc("read_session", gin.H{"session_id": "seed-" + other.id})
	if !strings.Contains(string(res.body), "outside") {
		t.Fatal("cross-device leak")
	}
	res = rpc("list_projects", gin.H{"device_id": d.id})
	if !strings.Contains(string(res.body), n.Project) {
		t.Fatal("missing project")
	}
	a.json("DELETE", "/teams/grants/"+grant.Grant.ID, owner, nil).expect(t, 200, nil)
	rpc("list_devices", nil).expect(t, 401, nil)
	a.json("POST", "/teams/grants", owner, gin.H{"devices": []string{d.id}, "writable": true}).expect(t, 201, &grant)
	var result map[string]any
	n.Permission = "full_access"
	res = rpc("start_team", gin.H{"nodes": []teamNode{n}, "request_id": "team-denied", "goal": "permission guard"})
	if json.Unmarshal(res.body, &result) != nil || objectValue(result["result"])["isError"] != true {
		t.Fatal("MCP changed permission profile")
	}
	res = rpc("create_session", gin.H{"device_id": d.id, "agent": "codex", "cwd": "/work", "prompt": "test", "request_id": "create1"})
	if json.Unmarshal(res.body, &result) != nil || objectValue(result["result"])["isError"] != true || !strings.Contains(string(res.body), "offline") {
		t.Fatalf("creation guard %s", res.body)
	}
}

func TestMySQLTeamRestartAndGate(t *testing.T) {
	a := newTestApp(t, true)
	auth := a.signup(t, "team-restart@example.org")
	dev, first := teamDevice(t, a, auth.AccessToken)
	next := first
	next.ID = "b"
	next.Depends = []string{"a"}
	plan := teamPlan{Name: "restart", Parallel: 1, Nodes: []teamNode{first, next}}
	run, err := a.submitTeam(t.Context(), auth.UserID, teamRequest{plan, "gate", "restart"})
	if err != nil {
		t.Fatal(err)
	}
	a.Server.Close()
	sid := "sess_team_restart"
	child, err := a.createPlatformSession(a.db, dev.id, "ap-researcher", "ap-researcher", auth.UserID, first.Project, sid, "AP", "native")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.db.Model(&teamStep{}).Where("run_id=? AND node_id=?", run.ID, "a").Updates(map[string]any{"status": "running", "session_id": sid}).Error; err != nil {
		t.Fatal(err)
	}
	state := agentPlatformSessionState{SessionID: sid, RunID: "native", SourceVersion: 1, Stage: "AWAITING_HUMAN"}
	if err := a.db.Create(&state).Error; err != nil {
		t.Fatal(err)
	}
	if err := recordTeamEnd(a.db, child, "completed"); err != nil {
		t.Fatal(err)
	}
	restart, err := New(t.Context(), a.db, a.config, a.log)
	if err != nil {
		t.Fatal(err)
	}
	defer restart.Close()
	if err := restart.advanceTeam(t.Context(), run.ID, make(chan struct{}, 1)); err != nil {
		t.Fatal(err)
	}
	var step teamStep
	if err := a.db.Take(&step, "session_id=?", sid).Error; err != nil || step.Outcome != "" || step.Status != "running" {
		t.Fatalf("human checkpoint treated as completion: %+v %v", step, err)
	}
	if err := a.db.Model(&state).Update("stage", "ABORTED").Error; err != nil {
		t.Fatal(err)
	}
	if err := recordTeamEnd(a.db, child, "interrupted"); err != nil {
		t.Fatal(err)
	}
	if err := recordTeamEnd(a.db, child, "completed"); err != nil {
		t.Fatal(err)
	}
	waitWorkflow(t, func() bool {
		saved, err := restart.getTeam(t.Context(), auth.UserID, run.ID)
		if err != nil || saved.Status != "failed" {
			return false
		}
		for _, st := range saved.Steps {
			if st.NodeID == "b" && (st.Status != "skipped" || st.SessionID != nil) {
				t.Fatal("failed branch dispatched")
			}
		}
		return true
	})
}

func TestMySQLTeamWatchOffline(t *testing.T) {
	a := newTestApp(t, true)
	user := a.signup(t, "watch@example.org")
	other := a.signup(t, "watch-other@example.org")
	_, node := teamDevice(t, a, user.AccessToken)
	plan := teamPlan{Name: "offline", Nodes: []teamNode{node}, Parallel: 1}
	run, err := a.submitTeam(t.Context(), user.UserID, teamRequest{plan, "offline", "request1"})
	if err != nil {
		t.Fatal(err)
	}
	path := "/teams/runs/" + run.ID
	var current teamRun
	waitWorkflow(t, func() bool {
		a.json("GET", path, user.AccessToken, nil).expect(t, 200, &current)
		return current.Version != "" && len(current.Steps) == 1 && current.Steps[0].Detail == "等待设备上线"
	})
	if err := a.advanceTeam(t.Context(), run.ID, make(chan struct{}, 1)); err != nil {
		t.Fatal(err)
	}
	var unchanged teamRun
	a.json("GET", path, user.AccessToken, nil).expect(t, 200, &unchanged)
	if !unchanged.UpdatedAt.Equal(current.UpdatedAt) || unchanged.Version != current.Version {
		t.Fatal("idle sweep rewrote run")
	}
	watch := path + "?after=" + current.Version
	a.json("GET", watch, other.AccessToken, nil).expect(t, 404, nil)
	before := a.streams.subscriptionCount()
	response := make(chan testResponse, 1)
	go func() { response <- a.json("GET", watch, user.AccessToken, nil) }()
	waitWorkflow(t, func() bool { return a.streams.subscriptionCount() > before })
	a.json("POST", path+"/stop", user.AccessToken, nil).expect(t, 202, nil)
	var changed teamRun
	select {
	case result := <-response:
		result.expect(t, 200, &changed)
		if changed.Status == "running" || changed.Version == current.Version {
			t.Fatal("watch missed stop")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stop did not wake reader")
	}
	waitWorkflow(t, func() bool { return a.streams.subscriptionCount() == before })
}
