// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0

package antigravity

import (
	"testing"

	"github.com/qtopie/antigravity-sdk-go/proto"
)

func uint32p(v uint32) *uint32    { return &v }
func int32p(v int32) *int32       { return &v }
func int64p(v int64) *int64       { return &v }
func float64p(v float64) *float64 { return &v }

func TestMcpServersToProto(t *testing.T) {
	srvs, err := toProtoMcpServers([]McpServerConfig{
		McpStdioServer{
			Name:               "fs",
			Command:            "npx",
			Args:               []string{"-y", "server-fs"},
			Env:                map[string]string{"ROOT": "/tmp"},
			EnabledTools:       []string{"read_file"},
			TimeoutSeconds:     int32p(15),
			ForceAllToolsEager: true,
		},
		McpStreamableHttpServer{
			Name:          "remote",
			URL:           "https://mcp.example.com/sse",
			Headers:       map[string]string{"Authorization": "Bearer x"},
			DisabledTools: []string{"delete"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(srvs) != 2 {
		t.Fatalf("len = %d", len(srvs))
	}
	if srvs[0].GetName() != "fs" || srvs[0].GetStdio().GetCommand() != "npx" ||
		srvs[0].GetTimeoutSeconds() != 15 || !srvs[0].GetForceAllToolsEager() ||
		len(srvs[0].GetEnabledTools()) != 1 {
		t.Errorf("stdio wrong: %+v", srvs[0])
	}
	if srvs[1].GetName() != "remote" || srvs[1].GetHttp().GetUrl() != "https://mcp.example.com/sse" ||
		len(srvs[1].GetDisabledTools()) != 1 {
		t.Errorf("http wrong: %+v", srvs[1])
	}

	// Mutually exclusive enabled_tools and disabled_tools must fail.
	if _, err := toProtoMcpServers([]McpServerConfig{
		McpStdioServer{Name: "bad", Command: "x", EnabledTools: []string{"a"}, DisabledTools: []string{"b"}},
	}); err == nil {
		t.Error("expected error when both enabled_tools and disabled_tools are set")
	}

	// Unsupported SSE server must fail clearly.
	if _, err := toProtoMcpServers([]McpServerConfig{McpSseServer{Name: "sse", URL: "http://x"}}); err == nil {
		t.Error("expected error for unsupported McpSseServer")
	}
}

func TestRetryBudgetCompactionTruncationBehavior(t *testing.T) {
	if buildRetryConfigProto(nil) != nil || buildRetryConfigProto(&RetryConfig{}) != nil {
		t.Error("empty retry config must return nil")
	}
	rc := buildRetryConfigProto(&RetryConfig{
		APIRetry: &ModelAPIRetryConfig{
			MaxRetries:             uint32p(5),
			InitialSleepDurationMs: uint32p(200),
			ExponentialMultiplier:  float64p(2.0),
			JitterRange:            float64p(0.5),
		},
		ModelOutputRetry: &ModelOutputRetryConfig{MaxRetries: uint32p(3)},
	})
	if rc.GetApiRetry().GetMaxRetries() != 5 || rc.GetModelOutputRetry().GetMaxRetries() != 3 {
		t.Errorf("retry config wrong: %+v", rc)
	}

	if buildBudgetConfigProto(nil) != nil || buildBudgetConfigProto(&BudgetConfig{Scope: BudgetScopeLifetime}) != nil {
		t.Error("budget without limits must return nil")
	}
	bc := buildBudgetConfigProto(&BudgetConfig{
		MaxModelCalls:  int32p(10),
		MaxTotalTokens: int64p(50000),
		Scope:          BudgetScopeForwardLooking,
	})
	if bc.GetMaxModelCalls() != 10 || bc.GetMaxTotalTokens() != 50000 || bc.GetScope() != proto.BudgetConfig_BUDGET_SCOPE_FORWARD_LOOKING {
		t.Errorf("budget wrong: %+v", bc)
	}

	if cp, leg := buildCompactionConfigProto(nil, CapabilitiesConfig{}); cp != nil || leg != 0 {
		t.Error("empty compaction must return nil")
	}
	cp, leg := buildCompactionConfigProto(nil, CapabilitiesConfig{CompactionThreshold: intp(4096)})
	if cp.GetTokenThreshold() != 4096 || leg != 4096 {
		t.Errorf("legacy compaction fallback wrong: %+v %d", cp, leg)
	}
	cp2, leg2 := buildCompactionConfigProto(&CompactionConfig{
		TokenThreshold:             uint32p(8192),
		CheckpointIntervalTokens:   uint32p(1024),
		MaxContextTokens:           uint32p(32768),
		SummaryPromptOverride:      str("summarize"),
		UseModelReportedTokenCount: func() *bool { b := true; return &b }(),
	}, CapabilitiesConfig{CompactionThreshold: intp(4096)})
	if cp2.GetTokenThreshold() != 8192 || leg2 != 8192 || cp2.GetSummaryPromptOverride() != "summarize" || !cp2.GetUseModelReportedTokenCount() {
		t.Errorf("explicit compaction wrong: %+v %d", cp2, leg2)
	}

	tr := buildToolOutputTruncationProto(&ToolOutputTruncationConfig{MaxTokens: 2048})
	if tr.GetTruncate().GetMaxTokens() != 2048 {
		t.Errorf("truncation wrong: %+v", tr)
	}

	if toProtoAgentBehavior("") != proto.AgentBehavior_AGENT_BEHAVIOR_AUTONOMOUS ||
		toProtoAgentBehavior(AgentBehaviorInteractive) != proto.AgentBehavior_AGENT_BEHAVIOR_INTERACTIVE ||
		toProtoAgentBehavior(AgentBehaviorMinimal) != proto.AgentBehavior_AGENT_BEHAVIOR_MINIMAL {
		t.Error("agent behavior mapping wrong")
	}

	schema := `{"type":"object"}`
	s := NewLocalConnectionStrategy(AgentConfig{ResponseSchema: &schema})
	if s.capabilities.FinishToolSchemaJSON == nil || *s.capabilities.FinishToolSchemaJSON != schema {
		t.Error("ResponseSchema not propagated to FinishToolSchemaJSON")
	}
}
