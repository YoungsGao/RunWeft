package server

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// Launch the regular Connector twice and exercise a real stdio ACP handshake.
// Only the model provider is a fixture. The two devices use separate stores.
func TestTeamACPDevices(t *testing.T) {
	python := os.Getenv("AA_TEST_CONNECTOR_PYTHON")
	if python == "" {
		t.Skip("set AA_TEST_CONNECTOR_PYTHON to an absolute Connector Python path")
	}
	web := os.Getenv("AA_TEST_TEAM_WEB")
	a := newTestAppConfigured(t, true, func(c *Config) { c.WebDir = web })
	owner := a.signup(t, "teams-acp@example.org").AccessToken
	root := t.TempDir()
	script := filepath.Join(root, "agent.py")
	if err := os.WriteFile(script, []byte(`import json, sys, uuid
sid = str(uuid.uuid4())
def option(key, category, *choices):
    return dict(id=key, name=key, category=category, type="select", currentValue=choices[0],
                options=[dict(name=v.title(), value=v) for v in choices])
options = [option("engine", "model", "fast", "deep"), option("level", "thought_level", "low", "high")]

def send(**params):
    print(json.dumps(dict(jsonrpc="2.0", **params)), flush=True)
for line in sys.stdin:
    rpc = json.loads(line)
    method = rpc.get("method")
    if method == "session/cancel":
        send(id=pending,result={"stopReason":"cancelled"})
        continue
    if "id" not in rpc: continue
    if method == "initialize": result = {"protocolVersion": 1, "agentCapabilities": {}}
    elif method == "session/new": result = {"sessionId": sid, "configOptions": options}
    elif method == "session/set_config_option":
        params = rpc["params"]
        item = next(i for i in options if i["id"] == params["configId"])
        assert params["value"] in [v["value"] for v in item["options"]]
        item["currentValue"] = params["value"]
        result = {"configOptions": options}
    elif method == "session/prompt":
        text = str(rpc["params"]["prompt"])
        output = "merged-proof" if "branch-proof" in text else "branch-proof"
        if "verify user workflow" in text and "branch-proof" not in text and "JSON" not in text:
            assert [item["currentValue"] for item in options] == ["deep", "high"]
        if "JSON" in text:
            output = json.dumps([dict(name="Explore",instructions="look",depends=[]),dict(name="Review",instructions="check",depends=[1])])
        send(method="session/update",params={"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":output}}})
        if "wait-for-stop" in text:
            pending = rpc["id"]
            continue
        result = {"stopReason":"end_turn"}
    else: result = {}
    send(id=rpc["id"],result=result)
`), 0600); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(root, "agents.json")
	if err := os.WriteFile(manifest, jsonBytes([]gin.H{{"agent_id": "fixture", "name": "Fixture", "enabled": true, "command": python, "args": []string{"-u", script}}}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUNWEFT_AGENTS_FILE", manifest)
	plan := teamPlan{Name: "real devices", Parallel: 2}
	for _, id := range []string{"one", "two"} {
		var enrolled struct {
			Connector      deviceView
			ConnectorToken string
		}
		a.json("POST", "/connectors", owner, gin.H{"name": id}).expect(t, 200, &enrolled)
		dev := enrolled.Connector.ID
		startTeamConnector(t, python, a.http.URL, dev, enrolled.ConnectorToken)
		waitWorkflow(t, func() bool {
			return a.db.Take(&runtimeTypeRecord{}, "connector_id = ? AND runtime_type = ?", dev, "custom-fixture").Error == nil
		})
		var r struct{ RuntimeID string }
		a.json("POST", "/connectors/"+dev+"/runtimes", owner, gin.H{"name": "ACP", "runtimeType": "custom-fixture", "config": gin.H{}, "active": true}).expect(t, 201, &r)
		var p struct{ Project struct{ ID string } }
		a.json("POST", "/projects", owner, gin.H{"connectorId": dev, "workspacePath": root, "name": id}).expect(t, 200, &p)
		plan.Nodes = append(plan.Nodes, teamNode{ID: id, Name: id, Project: p.Project.ID, Runtime: r.RuntimeID, Connector: dev})
	}
	if web != "" {
		cmd := exec.Command("node", "../../tests/team-workbench.cjs")
		cmd.Env = append(cmd.Environ(), "QA_URL="+a.http.URL)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("workbench: %v %s", err, output)
		}
		t.Log(string(output))
	}
	plan.Nodes[1].Depends = []string{"one"}
	var grant struct{ Token string }
	a.json("POST", "/teams/grants", owner, gin.H{"devices": []string{plan.Nodes[0].Connector, plan.Nodes[1].Connector}, "writable": true, "workspace": true}).expect(t, 201, &grant)
	call := func(name string, args gin.H) map[string]any {
		t.Helper()
		var response struct {
			Result struct {
				Content []struct{ Text string }
				IsError bool
			}
		}
		a.json("POST", "/mcp", grant.Token, gin.H{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": gin.H{"name": name, "arguments": args}}).expect(t, 200, &response)
		if response.Result.IsError || len(response.Result.Content) != 1 {
			t.Fatalf("tool %s: %+v", name, response)
		}
		value, err := decodeObject([]byte(response.Result.Content[0].Text))
		if err != nil {
			t.Fatalf("tool %s: %+v", name, response)
		}
		return value
	}
	node := plan.Nodes[0]
	search := call("search_files", gin.H{"device_id": node.Connector, "cwd": root, "query": "AGENT.PY", "max_results": 1})
	if !strings.Contains(string(jsonBytes(search["entries"])), "agent.py") {
		t.Fatal("search did not find fixture")
	}
	request := gin.H{"device_id": node.Connector, "agent": node.Runtime, "cwd": root, "prompt": "MCP test", "request_id": "test-mcp1"}
	created := call("create_session", request)
	sid := jsonText(objectValue(created["session"])["id"])
	if sid == "" || objectValue(call("create_session", request)["session"])["id"] != sid {
		t.Fatal("MCP replay")
	}
	wait := func(seq int64, proof string) int64 {
		result := call("wait_session", gin.H{"device_id": node.Connector, "session_id": sid, "after_turn_seq": seq, "timeout_seconds": 8})
		if result["timed_out"] != false || valueNumber(result["turn_seq"]) <= seq || !strings.Contains(string(jsonBytes(result["items"])), proof) {
			t.Fatalf("wait did not return the new turn: %+v", result)
		}
		return valueNumber(result["turn_seq"])
	}
	after := wait(0, "branch-proof")
	path := "/sessions/" + sid
	a.json("POST", path+"/takeover", owner, gin.H{}).expect(t, 200, nil)
	var caps struct {
		CapabilitySet struct {
			Capabilities []struct {
				CapabilityID                  string
				Supported, Available, Allowed bool
			}
		}
	}
	a.json("GET", path+"/runtime/capabilities", owner, nil).expect(t, 200, &caps)
	usable := false
	for _, c := range caps.CapabilitySet.Capabilities {
		if c.CapabilityID == "catalog.effort" && c.Supported && c.Available && c.Allowed {
			usable = true
		}
	}
	if !usable {
		t.Fatal("effort submenu is disabled on a writable ACP session")
	}
	var options struct {
		Catalog struct {
			Models []struct {
				ID             string
				ReasoningItems []struct{ ID, SelectionID string }
			}
		}
	}
	a.json("GET", path+"/runtime/catalogs/model", owner, nil).expect(t, 200, &options)
	var selected string
	for _, model := range options.Catalog.Models {
		for _, effort := range model.ReasoningItems {
			if model.ID == "deep" && effort.ID == "high" {
				selected = effort.SelectionID
			}
		}
	}
	if selected == "" {
		t.Fatal("missing ACP effort selection")
	}
	var changed struct {
		State struct{ Selections map[string]string }
	}
	a.json("PATCH", path+"/runtime/selections", owner, gin.H{"selections": gin.H{"model": selected}}).expect(t, 200, &changed)
	if changed.State.Selections["model"] != selected || changed.State.Selections["effort"] != "high" {
		t.Fatalf("ACP selection did not round trip: %+v", changed)
	}
	if call("wait_session", gin.H{"session_id": sid, "after_turn_seq": after, "timeout_ms": 10})["timed_out"] != true {
		t.Fatal("old idle satisfied a new wait")
	}
	call("send_message", gin.H{"device_id": node.Connector, "session_id": sid, "delivery": "auto", "text": "branch-proof", "request_id": "test-mcp2"})
	wait(after, "merged-proof")
	var run teamRun
	job := call("start_team", gin.H{"nodes": plan.Nodes, "goal": "check handoff", "request_id": "acp-proof"})
	if json.Unmarshal(jsonBytes(job), &run) != nil || run.ID == "" {
		t.Fatal("missing team")
	}
	if call("read_team", gin.H{"run_id": run.ID})["id"] != run.ID {
		t.Fatal("cannot recover team")
	}
	deadline := time.Now().Add(30 * time.Second)
	for run.Status == "running" && time.Now().Before(deadline) {
		time.Sleep(time.Second)
		a.json("GET", "/teams/runs/"+run.ID, owner, nil).expect(t, 200, &run)
	}
	if run.Status != "done" {
		t.Fatalf("unexpected final state: %s %+v", run.Status, run.Steps)
	}
	for _, step := range run.Steps {
		if step.NodeID == "two" && step.Output != "merged-proof" {
			t.Fatalf("missing handoff %+v", run.Steps)
		}
	}
}

func startTeamConnector(t *testing.T, python, baseURL, id, token string) {
	t.Helper()
	cmd := exec.Command(python, "-c", `
import asyncio
from connector.core.config import ConnectorConfig
from connector.runtimes.custom_agents import local_agents
from connector.server.client import BackendRpcClient
config = ConnectorConfig.from_env()
config.proxy = "direct"
asyncio.run(BackendRpcClient(config, agent_runtime_providers=tuple(local_agents())).run_forever())
`)
	cmd.Dir = "../../connector"
	cmd.Env = append(cmd.Environ(), "AGENT_SERVER_URL="+baseURL, "AGENT_CONNECTOR_ID="+id,
		"AGENT_CONNECTOR_TOKEN="+token, "AGENT_CONNECTOR_RECONNECT_SECONDS=0.2",
		"AGENT_CONNECTOR_STATE_FILE="+filepath.Join(t.TempDir(), "state.json"))
	log, err := os.Create(filepath.Join(t.TempDir(), "connector.log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		log.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		log.Close()
		if t.Failed() {
			raw, _ := os.ReadFile(log.Name())
			t.Logf("Connector log tail:\n%s", raw[max(0, len(raw)-9000):])
		}
	})
}
