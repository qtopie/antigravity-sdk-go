// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0
//
// Go port of P2 config converters in google.antigravity.connections.local
// (Copyright 2026 Google LLC, Apache-2.0).

package antigravity

import (
	"fmt"

	"github.com/qtopie/antigravity-sdk-go/proto"
	googleproto "google.golang.org/protobuf/proto"
)

func toProtoAgentBehavior(b AgentBehavior) proto.AgentBehavior {
	switch b {
	case AgentBehaviorInteractive:
		return proto.AgentBehavior_AGENT_BEHAVIOR_INTERACTIVE
	case AgentBehaviorMinimal:
		return proto.AgentBehavior_AGENT_BEHAVIOR_MINIMAL
	case AgentBehaviorAutonomous, "":
		return proto.AgentBehavior_AGENT_BEHAVIOR_AUTONOMOUS
	default:
		return proto.AgentBehavior_AGENT_BEHAVIOR_AUTONOMOUS
	}
}

func buildCompactionConfigProto(cfg *CompactionConfig, caps CapabilitiesConfig) (*proto.CompactionConfig, uint32) {
	effective := cfg
	if effective == nil && caps.CompactionThreshold != nil && *caps.CompactionThreshold > 0 {
		t := uint32(*caps.CompactionThreshold)
		effective = &CompactionConfig{TokenThreshold: &t}
	}
	if effective == nil {
		return nil, 0
	}

	b := proto.CompactionConfig_builder{}
	var legacy uint32
	if effective.TokenThreshold != nil {
		b.TokenThreshold = googleproto.Uint32(*effective.TokenThreshold)
		legacy = *effective.TokenThreshold
	}
	if effective.CheckpointIntervalTokens != nil {
		b.CheckpointIntervalTokens = googleproto.Uint32(*effective.CheckpointIntervalTokens)
	}
	if effective.MaxContextTokens != nil {
		b.MaxContextTokens = googleproto.Uint32(*effective.MaxContextTokens)
	}
	if effective.SummaryPromptOverride != nil {
		b.SummaryPromptOverride = googleproto.String(*effective.SummaryPromptOverride)
	}
	if effective.UseModelReportedTokenCount != nil {
		b.UseModelReportedTokenCount = googleproto.Bool(*effective.UseModelReportedTokenCount)
	}
	if effective.IncludeLastUserMessage != nil {
		b.IncludeLastUserMessage = googleproto.Bool(*effective.IncludeLastUserMessage)
	}
	return b.Build(), legacy
}

func buildRetryConfigProto(cfg *RetryConfig) *proto.RetryConfig {
	if cfg == nil {
		return nil
	}
	b := proto.RetryConfig_builder{}
	hasAny := false
	if a := cfg.APIRetry; a != nil {
		ab := proto.ModelAPIRetryConfig_builder{
			MaxRetries:             a.MaxRetries,
			InitialSleepDurationMs: a.InitialSleepDurationMs,
			ExponentialMultiplier:  a.ExponentialMultiplier,
			JitterRange:            a.JitterRange,
		}
		if a.MaxRetries != nil || a.InitialSleepDurationMs != nil || a.ExponentialMultiplier != nil || a.JitterRange != nil {
			b.ApiRetry = ab.Build()
			hasAny = true
		}
	}
	if m := cfg.ModelOutputRetry; m != nil && m.MaxRetries != nil {
		b.ModelOutputRetry = proto.ModelOutputRetryConfig_builder{
			MaxRetries: m.MaxRetries,
		}.Build()
		hasAny = true
	}
	if !hasAny {
		return nil
	}
	return b.Build()
}

func buildBudgetConfigProto(cfg *BudgetConfig) *proto.BudgetConfig {
	if cfg == nil {
		return nil
	}
	if cfg.MaxModelCalls == nil && cfg.MaxToolCalls == nil && cfg.MaxInputTokens == nil &&
		cfg.MaxOutputTokens == nil && cfg.MaxTotalTokens == nil {
		return nil
	}
	b := proto.BudgetConfig_builder{
		MaxModelCalls:   cfg.MaxModelCalls,
		MaxToolCalls:    cfg.MaxToolCalls,
		MaxInputTokens:  cfg.MaxInputTokens,
		MaxOutputTokens: cfg.MaxOutputTokens,
		MaxTotalTokens:  cfg.MaxTotalTokens,
	}
	switch cfg.Scope {
	case BudgetScopeLifetime:
		b.Scope = proto.BudgetConfig_BUDGET_SCOPE_LIFETIME.Enum()
	case BudgetScopeForwardLooking:
		b.Scope = proto.BudgetConfig_BUDGET_SCOPE_FORWARD_LOOKING.Enum()
	}
	return b.Build()
}

func buildToolOutputTruncationProto(cfg *ToolOutputTruncationConfig) *proto.ToolOutputTruncation {
	if cfg == nil {
		return nil
	}
	return proto.ToolOutputTruncation_builder{
		Truncate: proto.ToolOutputTruncation_TruncateStrategy_builder{
			MaxTokens: googleproto.Int32(cfg.MaxTokens),
		}.Build(),
	}.Build()
}

func toProtoMcpServers(servers []McpServerConfig) ([]*proto.McpServerConfig, error) {
	if len(servers) == 0 {
		return nil, nil
	}
	out := make([]*proto.McpServerConfig, 0, len(servers))
	for _, s := range servers {
		switch srv := s.(type) {
		case McpStdioServer:
			if len(srv.EnabledTools) > 0 && len(srv.DisabledTools) > 0 {
				return nil, fmt.Errorf("mcp server %q: enabled_tools and disabled_tools are mutually exclusive", srv.Name)
			}
			b := proto.McpServerConfig_builder{
				Name:               googleproto.String(srv.Name),
				EnabledTools:       srv.EnabledTools,
				DisabledTools:      srv.DisabledTools,
				ForceAllToolsEager: googleproto.Bool(srv.ForceAllToolsEager),
				Stdio: proto.McpStdioTransport_builder{
					Command: googleproto.String(srv.Command),
					Args:    srv.Args,
					Env:     srv.Env,
				}.Build(),
			}
			if srv.TimeoutSeconds != nil {
				b.TimeoutSeconds = googleproto.Int32(*srv.TimeoutSeconds)
			}
			out = append(out, b.Build())
		case McpStreamableHttpServer:
			if len(srv.EnabledTools) > 0 && len(srv.DisabledTools) > 0 {
				return nil, fmt.Errorf("mcp server %q: enabled_tools and disabled_tools are mutually exclusive", srv.Name)
			}
			b := proto.McpServerConfig_builder{
				Name:               googleproto.String(srv.Name),
				EnabledTools:       srv.EnabledTools,
				DisabledTools:      srv.DisabledTools,
				ForceAllToolsEager: googleproto.Bool(srv.ForceAllToolsEager),
				Http: proto.McpHttpTransport_builder{
					Url:     googleproto.String(srv.URL),
					Headers: srv.Headers,
				}.Build(),
			}
			if srv.TimeoutSeconds != nil {
				b.TimeoutSeconds = googleproto.Int32(*srv.TimeoutSeconds)
			}
			out = append(out, b.Build())
		default:
			return nil, fmt.Errorf("unsupported McpServerConfig type %T", s)
		}
	}
	return out, nil
}
