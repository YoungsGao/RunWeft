package server

import (
	"net/http"
	"testing"
)

func TestMySQLCodeBuddyPreparation(t *testing.T) {
	const kind, name = "codebuddy", "CodeBuddy Code"
	const workspace = "/work/codebuddy-demo"
	a := newTestApp(t, false)
	owner := a.signup(t, "codebuddy-owner@example.test").AccessToken
	device := a.enroll(t, owner)
	startWorkflowConnector(t, a, device, func(req connectorRequest) any {
		switch req.Method {
		case "runtime.discover":
			return map[string]any{"runtimeTypes": []any{map[string]any{
				"runtimeType": kind, "displayName": name, "available": true,
				"implementationType": "acp-stdio", "instancePolicy": "multiple",
				"capabilities": map[string]bool{"workspacePreparation": true, "asyncCreation": true, "attachments": true},
				"configSchema": map[string]any{
					"revision": 1, "defaults": map[string]any{},
					"schema": map[string]any{"type": "object", "additionalProperties": false,
						"properties": map[string]any{"cliPath": map[string]any{"type": "string"}}},
				},
			}}}
		case "runtime.validateConfig":
			return map[string]any{"valid": req.Params["runtime"] == kind && req.Params["runtimeId"] != nil}
		case "runtime.start":
			return map[string]any{"status": "running", "runtimeId": req.Params["runtimeId"]}
		case "runtime.capabilities":
			return workflowCapabilities("runtime.workspace.prepare")
		case "workspace.prepare":
			if req.Params["runtime"] != kind || req.Params["cwd"] != workspace {
				t.Errorf("unexpected CodeBuddy preparation parameters: %+v", req.Params)
			}
			return map[string]any{"phase": "opening", "revision": 0, "preparationId": req.Params["preparationId"]}
		case "workspace.preparation.get":
			return map[string]any{"phase": "failed", "revision": 1, "preparationId": req.Params["preparationId"],
				"failure": map[string]string{"code": "agent_authentication_required", "message": "Sign in to CodeBuddy on the work device."}}
		default:
			return map[string]any{}
		}
	})
	waitWorkflow(t, func() bool { return a.hub.OnlinePeer(device.id) != nil })

	base := "/connectors/" + device.id
	var inventory struct{ RuntimeTypes []map[string]any }
	a.json("POST", base+"/runtime-types/discover", owner, nil).expect(t, http.StatusOK, &inventory)
	if len(inventory.RuntimeTypes) != 1 || inventory.RuntimeTypes[0]["runtimeType"] != kind {
		t.Fatalf("CodeBuddy missing from runtime discovery: %+v", inventory)
	}
	var runtime struct{ RuntimeID, RuntimeType, Status string }
	a.json("POST", base+"/runtimes", owner, map[string]any{
		"name": name, "runtimeType": kind, "active": true, "config": map[string]string{},
	}).expect(t, http.StatusCreated, &runtime)
	if runtime.RuntimeID == "" || runtime.RuntimeType != kind || runtime.Status != "running" {
		t.Fatalf("CodeBuddy runtime was not activated: %+v", runtime)
	}
	var projectResult struct{ Project struct{ ID string } }
	a.json("POST", "/projects", owner, map[string]string{
		"name": "CodeBuddy demo", "connectorId": device.id, "workspacePath": workspace,
	}).expect(t, http.StatusOK, &projectResult)
	var prepared struct {
		ID    string
		State map[string]any
	}
	a.json("POST", "/runtime-workflows/preparations", owner, map[string]string{
		"connectorId": device.id, "runtimeId": runtime.RuntimeID, "projectId": projectResult.Project.ID,
		"clientPreparationId": "codebuddy-prepare",
	}).expect(t, http.StatusAccepted, &prepared)
	if prepared.ID == "" || prepared.State["phase"] != "opening" {
		t.Fatalf("unexpected CodeBuddy preparation: %+v", prepared)
	}
	a.json("GET", "/runtime-workflows/preparation/"+prepared.ID, owner, nil).expect(t, http.StatusOK, &prepared)
	if prepared.State["phase"] != "failed" || objectValue(prepared.State["failure"])["code"] != "agent_authentication_required" {
		t.Fatalf("client did not receive the CodeBuddy sign-in requirement: %+v", prepared)
	}
}
