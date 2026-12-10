package main

import (
	"testing"
)

func boolPtr(b bool) *bool { return &b }

func TestSDKRunner_LocalOpenAISchemaAndBudget_SPEC_COGNITOR_016(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	schema := `{"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"]}`
	specData := []byte(`---
name: local-reviewer
description: Local OpenAI reviewer
local_openai: true
base_url: http://127.0.0.1:8080/v1
response_schema: '{"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"]}'
max_model_calls: 5
max_tool_calls: 10
max_total_tokens: 4096
---
Review code locally.`)

	spec, err := ParseAgentSpec(specData)
	if err != nil {
		t.Fatalf("ParseAgentSpec: %v", err)
	}
	if spec.LocalOpenAI == nil || !*spec.LocalOpenAI || spec.BaseURL != "http://127.0.0.1:8080/v1" {
		t.Fatalf("unexpected local_openai spec fields: %+v", spec)
	}

	defaults := pluginConfig{LocalOpenAI: true, BaseURL: "http://127.0.0.1:8080/v1"}
	agentCfg, err := buildAgentConfigWithDefaults(spec, defaults, nil)
	if err != nil {
		t.Fatalf("buildAgentConfigWithDefaults: %v", err)
	}
	if agentCfg.BaseURL != "http://127.0.0.1:8080/v1" {
		t.Fatalf("expected BaseURL set, got %q", agentCfg.BaseURL)
	}
	if agentCfg.ResponseSchema == nil || *agentCfg.ResponseSchema != schema {
		t.Fatalf("expected ResponseSchema mapped, got %v", agentCfg.ResponseSchema)
	}
	if agentCfg.BudgetConfig == nil || agentCfg.BudgetConfig.MaxModelCalls == nil || *agentCfg.BudgetConfig.MaxModelCalls != 5 ||
		agentCfg.BudgetConfig.MaxToolCalls == nil || *agentCfg.BudgetConfig.MaxToolCalls != 10 ||
		agentCfg.BudgetConfig.MaxTotalTokens == nil || *agentCfg.BudgetConfig.MaxTotalTokens != 4096 {
		t.Fatalf("unexpected BudgetConfig: %+v", agentCfg.BudgetConfig)
	}

	// LocalOpenAI strategy must construct cleanly WITHOUT any GEMINI_API_KEY.
	strat, err := buildConnectionStrategy(spec, defaults, agentCfg)
	if err != nil {
		t.Fatalf("buildConnectionStrategy without API key must succeed for local_openai: %v", err)
	}
	if strat == nil {
		t.Fatal("expected non-nil LocalOpenAIConnectionStrategy")
	}

	// Validation errors: missing base_url when local_openai=true.
	if _, err := buildAgentConfigWithDefaults(AgentSpec{Name: "x", LocalOpenAI: boolPtr(true)}, pluginConfig{}, nil); err == nil {
		t.Fatal("expected error when local_openai=true and base_url is empty")
	}

	// Validation errors: invalid response_schema JSON.
	if _, err := ParseAgentSpec([]byte("---\nname: bad\ndescription: d\nresponse_schema: '{not-json'\n---\nhi")); err == nil {
		t.Fatal("expected error for invalid response_schema")
	}

	// Validation errors: non-object response_schema JSON.
	if _, err := ParseAgentSpec([]byte("---\nname: bad\ndescription: d\nresponse_schema: '[]'\n---\nhi")); err == nil {
		t.Fatal("expected error for array response_schema")
	}

	// Validation errors: negative budget.
	if _, err := ParseAgentSpec([]byte("---\nname: bad\ndescription: d\nmax_tool_calls: -1\n---\nhi")); err == nil {
		t.Fatal("expected error for negative max_tool_calls")
	}
}
