// Package runtimes defines control-plane contracts for integrated runtime providers.
package runtimes

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/goccy/go-yaml"
)

const (
	APResearcher = "ap-researcher"
	APArchitect  = "ap-architect"
	APDeveloper  = "ap-developer"
	APReviewer   = "ap-reviewer"
	APAcceptor   = "ap-acceptor"
)

var (
	apRoles = map[string]string{
		APResearcher: "Researcher", APArchitect: "Architect", APDeveloper: "Developer",
		APReviewer: "Reviewer", APAcceptor: "Acceptor",
	}
	keyReference = regexp.MustCompile("^[\\$][{][A-Z_][A-Z0-9_]*[}]$")
)

// APDisplayName returns the provider name for an Agent Platform runtime type.
func APDisplayName(runtimeType string) (string, bool) {
	role, ok := apRoles[runtimeType]
	return "Agent Platform · " + role, ok
}

// APConfig is the portable, connector-scoped instance declaration.
type APConfig struct {
	AgentPlatform APSettings `yaml:"agent_platform"`
}

// APSettings contains settings shared by the Connector's role instances.
type APSettings struct {
	Endpoint  string       `yaml:"endpoint"`
	APIKey    string       `yaml:"api_key"`
	SQLite    string       `yaml:"sqlite_path"`
	Instances []APInstance `yaml:"runtime_instances"`
}

// APInstance configures one complete workflow entry point.
type APInstance struct {
	Type     string   `yaml:"type"`
	Enabled  bool     `yaml:"enabled"`
	Budget   *float64 `yaml:"budget_per_request,omitempty"`
	Profile  string   `yaml:"profile,omitempty"`
	Scenario string   `yaml:"scenario,omitempty"`
	WSLPaths bool     `yaml:"wsl_paths,omitempty"`
}

// DecodeAPConfig validates a single YAML document without resolving credentials.
func DecodeAPConfig(input io.Reader) (APConfig, error) {
	var config APConfig
	decoder := yaml.NewDecoder(input, yaml.Strict())
	if err := decoder.Decode(&config); err != nil {
		return config, errors.New("invalid Agent Platform YAML or unknown field")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return config, errors.New("expected one Agent Platform YAML document")
	}
	p := &config.AgentPlatform
	endpoint, err := url.Parse(p.Endpoint)
	if err != nil || endpoint.Hostname() == "" ||
		(endpoint.Scheme != "http" && endpoint.Scheme != "https") ||
		endpoint.User != nil || endpoint.ForceQuery || endpoint.RawQuery != "" ||
		strings.Contains(p.Endpoint, "#") || len(p.Endpoint) > 2048 ||
		strings.IndexFunc(p.Endpoint, unicode.IsSpace) >= 0 {
		return config, errors.New("endpoint must be an HTTP(S) URL without credentials, query or fragment")
	}
	if !keyReference.MatchString(p.APIKey) || len(p.APIKey) > 128 {
		return config, errors.New("api_key must reference a Connector environment variable")
	}
	if strings.TrimSpace(p.SQLite) == "" || len(p.SQLite) > 4096 ||
		strings.IndexFunc(p.SQLite, unicode.IsControl) >= 0 {
		return config, errors.New("sqlite_path is required")
	}
	if len(p.Instances) == 0 || len(p.Instances) > len(apRoles) {
		return config, errors.New("runtime_instances must contain one to five roles")
	}
	seen := make(map[string]bool, len(p.Instances))
	for _, instance := range p.Instances {
		if _, ok := apRoles[instance.Type]; !ok || seen[instance.Type] {
			return config, errors.New("runtime_instances must contain unique Agent Platform types")
		}
		seen[instance.Type] = true
		if instance.Budget != nil && (math.IsNaN(*instance.Budget) ||
			*instance.Budget <= 0 || *instance.Budget > 1_000_000) {
			return config, fmt.Errorf("%s budget_per_request must be between 0 and 1000000 USD", instance.Type)
		}
		switch instance.Profile {
		case "", "fake", "mixed", "real":
		default:
			return config, fmt.Errorf("%s uses an unknown profile", instance.Type)
		}
		if len(instance.Scenario) > 128 || strings.IndexFunc(instance.Scenario, unicode.IsControl) >= 0 {
			return config, fmt.Errorf("%s has an invalid scenario", instance.Type)
		}
	}
	return config, nil
}

// ConnectorConfig prepares an instance configuration without reading the secret.
func (p APSettings) ConnectorConfig(instance APInstance) map[string]any {
	profile, scenario := instance.Profile, instance.Scenario
	if profile == "" {
		profile = "mixed"
	}
	if scenario == "" {
		scenario = "happy"
	}
	values := map[string]any{
		"endpoint": strings.TrimRight(p.Endpoint, "/"), "api_key": p.APIKey,
		"profile": profile, "scenario": scenario, "wsl_paths": instance.WSLPaths,
	}
	if instance.Budget != nil {
		values["budget_per_request"] = *instance.Budget
	}
	return values
}
