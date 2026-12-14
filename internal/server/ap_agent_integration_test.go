package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/runtimes"
	"github.com/goccy/go-yaml"
)

func apConfigForTest(endpoint string, instances ...runtimes.APInstance) []byte {
	budget := float64(100)
	for i := range instances {
		instances[i].Budget = &budget
	}
	body, err := yaml.Marshal(runtimes.APConfig{AgentPlatform: runtimes.APSettings{
		Endpoint: endpoint, APIKey: "${AGENT_PLATFORM_API_KEY}", SQLite: "/tmp/ap.db", Instances: instances,
	}})
	if err != nil {
		panic(err)
	}
	return body
}

type apTestInstance struct {
	Type, RuntimeID, Status string
	Enabled                 bool
	ConfigRevision          int64
}

func TestAgentPlatformConfigAPI(t *testing.T) {
	a := newTestApp(t, true)
	owner := a.signup(t, "ap-config-owner@example.org").AccessToken
	other := a.signup(t, "ap-config-other@example.org").AccessToken
	dev := a.enroll(t, owner)
	path := "/connectors/" + dev.id + "/agent-platform"
	importConfig := func(raw []byte) testResponse {
		return a.send("POST", path+"/config/import", "Bearer "+owner, "application/yaml", raw)
	}
	config := apConfigForTest("http://localhost:8000",
		runtimes.APInstance{Type: runtimes.APResearcher, Enabled: true},
		runtimes.APInstance{Type: runtimes.APAcceptor, Enabled: true})
	var initial, repeated struct{ RuntimeInstances []apTestInstance }
	importConfig(config).expect(t, 200, &initial)
	importConfig(config).expect(t, 200, &repeated)
	if len(initial.RuntimeInstances) != 2 || len(repeated.RuntimeInstances) != 2 ||
		initial.RuntimeInstances[0] != repeated.RuntimeInstances[0] {
		t.Fatalf("repeated import changed instance identities or revisions: %+v / %+v", initial, repeated)
	}
	importConfig([]byte("agent_platform: {}")).expect(t, 422, nil)
	a.json("GET", path+"/config/export", other, nil).expect(t, 404, nil)
	a.json("GET", path+"/health", owner, nil).expect(t, 503, nil)
	export := a.json("GET", path+"/config/export", owner, nil)
	export.expect(t, 200, nil)
	if !bytes.Equal(export.body, config) {
		t.Fatal("YAML export did not round trip")
	}
	changed := apConfigForTest("http://localhost:8123", runtimes.APInstance{Type: runtimes.APResearcher, Enabled: true})
	var applied struct{ RuntimeInstances []apTestInstance }
	importConfig(changed).expect(t, 200, &applied)
	if len(applied.RuntimeInstances) != 2 || applied.RuntimeInstances[0].Enabled ||
		applied.RuntimeInstances[1].ConfigRevision != 2 || applied.RuntimeInstances[1].RuntimeID != initial.RuntimeInstances[1].RuntimeID {
		t.Fatalf("changed or omitted entries were not reconciled: %+v", applied)
	}
}

func TestAgentPlatformEndToEnd100(t *testing.T) {
	python, endpoint, repo := os.Getenv("AA_TEST_CONNECTOR_PYTHON"), os.Getenv("AA_TEST_AP_URL"), os.Getenv("AA_TEST_AP_REPO")
	if python == "" || endpoint == "" || repo == "" || os.Getenv("AGENT_PLATFORM_API_KEY") == "" {
		t.Skip("set AA_TEST_CONNECTOR_PYTHON, AA_TEST_AP_URL, AA_TEST_AP_REPO and AGENT_PLATFORM_API_KEY")
	}
	a := newTestApp(t, false)
	owner := a.signup(t, "ap-e2e@example.org").AccessToken
	var enrolled struct {
		Connector      deviceView
		ConnectorToken string
	}
	a.json("POST", "/connectors", owner, map[string]any{"name": "Agent Platform integration"}).expect(t, 200, &enrolled)
	id := enrolled.Connector.ID
	path := "/connectors/" + id + "/agent-platform"
	var p struct{ Project struct{ ID string } }
	a.json("POST", "/projects", owner, map[string]any{
		"name": "Agent Platform", "connectorId": id, "workspacePath": repo,
	}).expect(t, 200, &p)
	roles := []string{runtimes.APResearcher, runtimes.APArchitect, runtimes.APDeveloper, runtimes.APReviewer, runtimes.APAcceptor}
	instances := make([]runtimes.APInstance, 0, len(roles))
	for _, role := range roles {
		instances = append(instances, runtimes.APInstance{Type: role, Enabled: true, Profile: "fake"})
	}
	importConfig := func() {
		t.Helper()
		a.send("POST", path+"/config/import", "Bearer "+owner, "application/yaml", apConfigForTest(endpoint, instances...)).
			expect(t, 200, nil)
	}
	importConfig() // Reconcile an offline declaration when the Connector connects.
	cmd := startAPTestConnector(t, python, a.http.URL, id, enrolled.ConnectorToken)
	ready := func() []apTestInstance {
		t.Helper()
		var health struct{ RuntimeInstances []apTestInstance }
		deadline := time.Now().Add(35 * time.Second)
		for time.Now().Before(deadline) {
			reply := a.json("GET", path+"/health", owner, nil)
			if reply.status == 200 {
				reply.expect(t, 200, &health)
				return health.RuntimeInstances
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("Agent Platform instances did not become ready: %s", a.json("GET", path+"/health", owner, nil).body)
		return nil
	}
	runtimesByRole := ready()
	create := func(role apTestInstance, operation, content string) testResponse {
		payload := jsonBytes(map[string]any{
			"connectorId": id, "projectId": p.Project.ID, "runtime": role.Type,
			"runtimeId": role.RuntimeID, "content": content, "clientMessageId": operation,
		})
		return a.sendAPCreation(owner, payload)
	}
	type runSession struct {
		Session struct{ ID, ExternalSessionID string }
	}
	count := 100
	if testing.Short() {
		count = 5
	}
	replies := make(chan testResponse, count)
	for i := range count {
		go func() {
			replies <- create(runtimesByRole[i%len(runtimesByRole)], fmt.Sprintf("ap-stress-%d", i), "Build the sample")
		}()
	}
	seen := make(map[string]bool)
	var first string
	for range count {
		var result runSession
		(<-replies).expect(t, 200, &result)
		if result.Session.ID == "" || result.Session.ExternalSessionID == "" || seen[result.Session.ExternalSessionID] {
			t.Fatalf("empty or duplicate run binding: %+v", result.Session)
		}
		seen[result.Session.ExternalSessionID] = true
		if first == "" {
			first = result.Session.ID
		}
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		var done int64
		if err := a.db.Model(&agentPlatformSessionState{}).Where("stage = 'DONE'").Count(&done).Error; err != nil {
			t.Fatal(err)
		}
		if done == int64(count) {
			break
		}
		if time.Now().After(deadline) {
			health := a.json("GET", path+"/health", owner, nil)
			var timelineCount int64
			_ = a.db.Model(&timelineItem{}).Count(&timelineCount).Error
			t.Fatalf("only %d/%d runs reached DONE in MySQL, with %d timeline items: %s", done, count, timelineCount, health.body)
		}
		time.Sleep(50 * time.Millisecond)
	}
	var items struct {
		Items []struct {
			Content struct{ AgentPlatform struct{ Target string } }
		}
	}
	a.json("GET", "/sessions/"+first+"/timeline", owner, nil).expect(t, 200, &items)
	var stages []string
	for _, item := range items.Items {
		if target := item.Content.AgentPlatform.Target; target != "" {
			stages = append(stages, target)
		}
	}
	if strings.Join(stages, ",") != "ARCHITECTING,DEVELOPING,GATING,REVIEWING,ACCEPTING,DONE" {
		t.Fatalf("incorrect transition order: %v", stages)
	}
	instances[0].Scenario = "claude_budget_exceeded"
	importConfig()
	var researcher apTestInstance
	for _, role := range ready() {
		if role.Type == runtimes.APResearcher {
			researcher = role
		}
	}
	var paused runSession
	create(researcher, "hitl-start", "Pause for clarification").expect(t, 200, &paused)
	sessionPath := "/sessions/" + paused.Session.ID
	waitAPStage(t, a, owner, sessionPath, "AWAITING_HUMAN")
	verifyAPSSEResume(t, a, owner, sessionPath)
	create(researcher, "hitl-approval", "Wait for a runtime notice response").expect(t, 200, &paused)
	sessionPath = "/sessions/" + paused.Session.ID
	waitAPStage(t, a, owner, sessionPath, "AWAITING_HUMAN")
	var notices struct{ Notices []struct{ NoticeID string } }
	a.json("GET", sessionPath+"/runtime/notices", owner, nil).expect(t, 200, &notices)
	if len(notices.Notices) != 1 {
		t.Fatalf("expected one approval notice, got %+v", notices)
	}
	response := a.json("POST", sessionPath+"/runtime/notices/"+notices.Notices[0].NoticeID+"/respond", owner,
		map[string]any{"actionId": "resume", "input": map[string]any{"note": "Proceed"}})
	var approval struct{ OK bool }
	response.expect(t, 200, &approval)
	if !approval.OK {
		t.Fatalf("runtime rejected the approval: %s", response.body)
	}
	waitAPStage(t, a, owner, sessionPath, "DONE")
	create(researcher, "hitl-abort", "Wait before interrupting").expect(t, 200, &paused)
	sessionPath = "/sessions/" + paused.Session.ID
	waitAPStage(t, a, owner, sessionPath, "AWAITING_HUMAN")
	a.json("POST", sessionPath+"/runtime/interrupt", owner, map[string]any{}).expect(t, 200, nil)
	waitAPStage(t, a, owner, sessionPath, "ABORTED")
	_ = cmd.Process.Kill()
	waitAPStage(t, a, owner, "/sessions/"+first, "DONE")
	verifyAPSSERecovery(t, a, owner, first)
	t.Logf("%d concurrent runs completed across %d role instances", count, len(roles))
}

func verifyAPSSERecovery(t *testing.T, a testApp, owner, id string) {
	t.Helper()
	path := a.http.URL + apiPrefix + "/sessions/" + id + "/events?after=seq:0"
	request := func(path, lastID string) *http.Response {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		t.Cleanup(cancel)
		req, err := http.NewRequestWithContext(ctx, "GET", path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+owner)
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Last-Event-ID", lastID)
		reply, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { reply.Body.Close() })
		return reply
	}
	if status := request(path, "invalid").StatusCode; status != 422 {
		t.Fatalf("invalid event cursor returned HTTP %d", status)
	}
	missing := a.http.URL + apiPrefix + "/sessions/missing/events"
	if status := request(missing, "").StatusCode; status != 404 {
		t.Fatalf("unknown session returned HTTP %d", status)
	}
	response := request(path, "seq:9000")
	scanner := bufio.NewScanner(response.Body)
	scanner.Scan() // A durable cursor precedes the event type.
	scanner.Scan()
	if scanner.Text() != "event: session.refetch_required" {
		t.Fatalf("expected refetch after a future Last-Event-ID, got %q", scanner.Text())
	}
	a.streams.close()
	if status := request(path, "").StatusCode; status != 503 {
		t.Fatalf("closed stream hub returned HTTP %d", status)
	}
}

func startAPTestConnector(t *testing.T, python, baseURL, id, token string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(python, "-c", `
import asyncio
from connector.core.config import ConnectorConfig
from connector.runtimes.ap_agent import ROLES, AgentPlatformProvider
from connector.runtimes.custom_agents import local_agents
from connector.server.client import BackendRpcClient
config = ConnectorConfig.from_env()
config.proxy = "direct"
asyncio.run(BackendRpcClient(config, agent_runtime_providers=tuple(AgentPlatformProvider(role) for role in ROLES) + tuple(local_agents())).run_forever())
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
			lines := string(raw)
			t.Logf("Connector logged %d state notifications, %d ingest retries and %d AP delivery retries",
				strings.Count(lines, "method=session.state.updated"),
				strings.Count(lines, "ingest batch failed"), strings.Count(lines, "Agent Platform event delivery"))
			for _, line := range strings.Split(lines, "\n") {
				if strings.Contains(line, "Agent Platform event delivery") || strings.Contains(line, " | ERROR ") || strings.Contains(line, "ingest batch failed") {
					t.Log(line)
				}
			}
			t.Logf("Connector log tail:\n%s", raw[max(0, len(raw)-9000):])
		}
	})
	return cmd
}

func verifyAPSSEResume(t *testing.T, a testApp, owner, sessionPath string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, "GET", a.http.URL+apiPrefix+sessionPath+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+owner)
	request.Header.Set("Accept", "text/event-stream")
	stream, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	if stream.StatusCode != 200 || !strings.HasPrefix(stream.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected SSE response, got %d", stream.StatusCode)
	}
	a.json("POST", sessionPath+"/runtime/messages", owner, map[string]any{
		"content": "Resume after clarification", "clientMessageId": "hitl-clarify", "queue": "never",
	}).expect(t, 200, nil)
	scanner := bufio.NewScanner(stream.Body)
	durable, live := false, false
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			durable = durable || strings.Contains(line, "timeline.item_created") && strings.Contains(line, "Resume after clarification")
			live = live || strings.Contains(line, "runtime.state.updated") && strings.Contains(line, "\"ap_state\":\"DONE\"")
		}
		if durable && live {
			return
		}
	}
	t.Fatalf("SSE did not forward timeline and WebSocket state: %v/%v (%v)", durable, live, scanner.Err())
}

func (a testApp) sendAPCreation(owner string, payload []byte) testResponse {
	client := http.Client{Timeout: 60 * time.Second}
	request, err := http.NewRequest("POST", a.http.URL+apiPrefix+"/sessions/create-and-start", bytes.NewReader(payload))
	if err != nil {
		return testResponse{err: err}
	}
	request.Header.Set("Authorization", "Bearer "+owner)
	request.Header.Set("Content-Type", "application/json")
	reply, err := client.Do(request)
	if err != nil {
		return testResponse{err: err}
	}
	defer reply.Body.Close()
	body, err := io.ReadAll(reply.Body)
	return testResponse{status: reply.StatusCode, body: body, err: err}
}

func waitAPStage(t *testing.T, a testApp, owner, path, stage string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var result struct{ State struct{ StatusReason string } }
		response := a.json("GET", path+"/runtime/state", owner, nil)
		if response.status == 200 && json.Unmarshal(response.body, &result) == nil && result.State.StatusReason == stage {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s did not reach %s", path, stage)
}
