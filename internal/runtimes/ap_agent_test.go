package runtimes

import (
	"os"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
)

func TestAgentPlatformYAML(t *testing.T) {
	raw, err := os.ReadFile("../../configs/agent-platform.yaml")
	if err != nil {
		t.Fatal(err)
	}
	config, err := DecodeAPConfig(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if len(config.AgentPlatform.Instances) != 5 {
		t.Fatalf("expected five roles, got %d", len(config.AgentPlatform.Instances))
	}
	for _, instance := range config.AgentPlatform.Instances {
		name, ok := APDisplayName(instance.Type)
		values := config.AgentPlatform.ConnectorConfig(instance)
		if !ok || name == "" || values["budget_per_request"] != float64(100) ||
			values["profile"] != "mixed" || values["scenario"] != "happy" || values["wsl_paths"] != true {
			t.Fatalf("invalid runtime declaration for %s", instance.Type)
		}
	}
	exported, err := yaml.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeAPConfig(strings.NewReader(string(exported))); err != nil {
		t.Fatal(err)
	}
	base := string(raw)
	for name, malformed := range map[string]string{
		"unknown key":        strings.Replace(base, "sqlite_path:", "sqlite:", 1),
		"duplicate key":      strings.Replace(base, "enabled: true", "enabled: true\n      enabled: false", 1),
		"extra document":     base + "\n---\nsecond: true\n",
		"credentials in URL": strings.Replace(base, "http://localhost", "http://user:pass@localhost", 1),
		"literal credential": strings.Replace(base, "${AGENT_PLATFORM_API_KEY}", "literal", 1),
		"empty sqlite path":  strings.Replace(base, `'D:\agent-platform\data\ap.db'`, "''", 1),
		"no runtimes":        strings.Split(base, "  runtime_instances:")[0],
		"unknown role":       strings.Replace(base, "ap-researcher", "ap-gate", 1),
		"repeated role":      strings.Replace(base, "ap-researcher", "ap-architect", 1),
		"invalid budget":     strings.Replace(base, "budget_per_request: 100", "budget_per_request: -1", 1),
		"invalid profile":    strings.Replace(base, "enabled: true", "enabled: true\n      profile: invalid", 1),
		"invalid scenario":   strings.Replace(base, "enabled: true", "enabled: true\n      scenario: \""+strings.Repeat("a", 130)+"\"", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeAPConfig(strings.NewReader(malformed)); err == nil {
				t.Fatal("configuration was accepted")
			}
		})
	}
}
