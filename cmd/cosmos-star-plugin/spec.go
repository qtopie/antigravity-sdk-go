package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// [SPEC-AGENTS-PLUGIN-001] Agent declaration: YAML frontmatter + Markdown body.

const (
	SandboxReadonly       = "readonly"
	SandboxWorkspaceWrite = "workspace_write"

	defaultMaxTurns   = 20
	maxMaxTurns       = 100
	defaultTimeoutSec = 600
	maxTimeoutSec     = 3600
)

var agentNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// AgentSpec is a validated, immutable expert definition.
type AgentSpec struct {
	Name             string   `yaml:"name" json:"name"`
	Description      string   `yaml:"description" json:"description"`
	Model            string   `yaml:"model" json:"model,omitempty"`
	Tools            []string `yaml:"tools" json:"tools"`
	Workspace        string   `yaml:"workspace" json:"workspace,omitempty"`
	Sandbox          string   `yaml:"sandbox" json:"sandbox"`
	RequiresApproval bool     `yaml:"requires_approval" json:"requires_approval"`
	MaxTurns         int      `yaml:"max_turns" json:"max_turns"`
	TimeoutSeconds   int      `yaml:"timeout_seconds" json:"timeout_seconds"`
	LocalOpenAI      *bool    `yaml:"local_openai" json:"local_openai,omitempty"`
	BaseURL          string   `yaml:"base_url" json:"base_url,omitempty"`
	ResponseSchema   string   `yaml:"response_schema" json:"response_schema,omitempty"`
	MaxModelCalls    int32    `yaml:"max_model_calls" json:"max_model_calls,omitempty"`
	MaxToolCalls     int32    `yaml:"max_tool_calls" json:"max_tool_calls,omitempty"`
	MaxTotalTokens   int64    `yaml:"max_total_tokens" json:"max_total_tokens,omitempty"`
	Instructions     string   `yaml:"-" json:"-"`
}

// SkippedAgent records a declaration that failed validation.
type SkippedAgent struct {
	File   string `json:"file"`
	Reason string `json:"reason"`
}

// ParseAgentSpec parses and validates one declaration file.
func ParseAgentSpec(data []byte) (AgentSpec, error) {
	var spec AgentSpec
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	normalized := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(normalized, "---\n") {
		return spec, fmt.Errorf("missing YAML frontmatter")
	}
	rest := normalized[len("---\n"):]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return spec, fmt.Errorf("unterminated YAML frontmatter")
	}
	front := rest[:end]
	body := strings.TrimPrefix(rest[end+len("\n---"):], "\n")
	if err := yaml.Unmarshal([]byte(front), &spec); err != nil {
		return spec, fmt.Errorf("invalid frontmatter: %w", err)
	}
	spec.Instructions = strings.TrimSpace(body)

	if !agentNameRe.MatchString(spec.Name) {
		return spec, fmt.Errorf("invalid name %q (want [a-z0-9][a-z0-9-]{0,39})", spec.Name)
	}
	if strings.TrimSpace(spec.Description) == "" {
		return spec, fmt.Errorf("description is required")
	}
	switch spec.Sandbox {
	case "":
		spec.Sandbox = SandboxReadonly
	case SandboxReadonly, SandboxWorkspaceWrite:
	default:
		return spec, fmt.Errorf("invalid sandbox %q", spec.Sandbox)
	}
	if spec.MaxTurns == 0 {
		spec.MaxTurns = defaultMaxTurns
	}
	if spec.MaxTurns < 0 || spec.MaxTurns > maxMaxTurns {
		return spec, fmt.Errorf("max_turns out of range [1,%d]", maxMaxTurns)
	}
	if spec.TimeoutSeconds == 0 {
		spec.TimeoutSeconds = defaultTimeoutSec
	}
	if spec.TimeoutSeconds < 0 || spec.TimeoutSeconds > maxTimeoutSec {
		return spec, fmt.Errorf("timeout_seconds out of range [1,%d]", maxTimeoutSec)
	}
	for _, t := range spec.Tools {
		if strings.TrimSpace(t) == "" || !strings.Contains(t, ".") {
			return spec, fmt.Errorf("invalid tool name %q (must be namespaced, e.g. cosmos.agent_list)", t)
		}
	}
	if spec.Tools == nil {
		spec.Tools = []string{}
	}
	if spec.Workspace != "" {
		spec.Workspace = expandHome(spec.Workspace)
		if !filepath.IsAbs(spec.Workspace) {
			return spec, fmt.Errorf("workspace must be an absolute path")
		}
		spec.Workspace = filepath.Clean(spec.Workspace)
	}
	if err := validateResponseSchema(spec.ResponseSchema); err != nil {
		return spec, err
	}
	if err := validateBudgetValues(spec.MaxModelCalls, spec.MaxToolCalls, spec.MaxTotalTokens); err != nil {
		return spec, err
	}
	return spec, nil
}

func validateResponseSchema(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if !json.Valid([]byte(trimmed)) {
		return fmt.Errorf("invalid response_schema: must be valid JSON")
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return fmt.Errorf("invalid response_schema: must be a JSON object")
	}
	return nil
}

func validateBudgetValues(maxModelCalls, maxToolCalls int32, maxTotalTokens int64) error {
	if maxModelCalls < 0 {
		return fmt.Errorf("max_model_calls must be >= 0")
	}
	if maxToolCalls < 0 {
		return fmt.Errorf("max_tool_calls must be >= 0")
	}
	if maxTotalTokens < 0 {
		return fmt.Errorf("max_total_tokens must be >= 0")
	}
	return nil
}

// LoadAgents scans dir for *.md declarations. Invalid files are skipped (and
// logged) without affecting valid ones; duplicate names keep the first by file order.
func LoadAgents(dir string) (map[string]AgentSpec, []SkippedAgent) {
	agents := map[string]AgentSpec{}
	var skipped []SkippedAgent
	if dir == "" {
		return agents, skipped
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			skipped = append(skipped, SkippedAgent{File: dir, Reason: err.Error()})
		}
		return agents, skipped
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.EqualFold(filepath.Ext(e.Name()), ".md") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, fn := range names {
		data, err := os.ReadFile(filepath.Join(dir, fn))
		if err != nil {
			skipped = append(skipped, SkippedAgent{File: fn, Reason: err.Error()})
			continue
		}
		spec, err := ParseAgentSpec(data)
		if err == nil {
			if _, dup := agents[spec.Name]; dup {
				err = fmt.Errorf("duplicate agent name %q", spec.Name)
			}
		}
		if err != nil {
			slog.Warn("skip invalid agent declaration", "component", "agents", "file", fn, "reason", err.Error())
			skipped = append(skipped, SkippedAgent{File: fn, Reason: err.Error()})
			continue
		}
		agents[spec.Name] = spec
	}
	return agents, skipped
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}
