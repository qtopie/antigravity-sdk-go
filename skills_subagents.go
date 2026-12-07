// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0
//
// Go port of skills & subagent configuration in google.antigravity.connections.local
// (Copyright 2026 Google LLC, Apache-2.0).

package antigravity

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/qtopie/antigravity-sdk-go/proto"
	googleproto "google.golang.org/protobuf/proto"
)

func toProtoSystemInstructions(si any) *proto.SystemInstructions {
	switch v := si.(type) {
	case nil:
		return nil
	case string:
		if v == "" {
			return nil
		}
		return proto.SystemInstructions_builder{
			Appended: proto.AppendedSystemInstructions_builder{
				AppendedSections: []*proto.AppendedSystemInstructions_Section{
					proto.AppendedSystemInstructions_Section_builder{Content: googleproto.String(v)}.Build(),
				},
			}.Build(),
		}.Build()
	case CustomSystemInstructions:
		return proto.SystemInstructions_builder{
			Custom: proto.CustomSystemInstructions_builder{
				Part: []*proto.CustomSystemInstructions_Part{
					proto.CustomSystemInstructions_Part_builder{Text: googleproto.String(v.Text)}.Build(),
				},
			}.Build(),
		}.Build()
	case *CustomSystemInstructions:
		if v == nil {
			return nil
		}
		return toProtoSystemInstructions(*v)
	case TemplatedSystemInstructions:
		secs := make([]*proto.AppendedSystemInstructions_Section, 0, len(v.Sections))
		for _, s := range v.Sections {
			secs = append(secs, proto.AppendedSystemInstructions_Section_builder{
				Title:   googleproto.String(s.Title),
				Content: googleproto.String(s.Content),
			}.Build())
		}
		ab := proto.AppendedSystemInstructions_builder{AppendedSections: secs}
		if v.Identity != nil {
			ab.CustomIdentity = googleproto.String(*v.Identity)
		}
		return proto.SystemInstructions_builder{Appended: ab.Build()}.Build()
	case *TemplatedSystemInstructions:
		if v == nil {
			return nil
		}
		return toProtoSystemInstructions(*v)
	default:
		return nil
	}
}

func buildSkillsConfigProto(inline []InlineSkill) *proto.SkillsConfig {
	if len(inline) == 0 {
		return nil
	}
	sources := make([]*proto.SkillSource, 0, len(inline))
	for _, s := range inline {
		meta := make(map[string]string, len(s.Metadata)+2)
		for k, v := range s.Metadata {
			meta[k] = v
		}
		if len(s.DependentTools) > 0 {
			if _, exists := meta["dependent_tools"]; !exists {
				if b, err := json.Marshal(s.DependentTools); err == nil {
					meta["dependent_tools"] = string(b)
				}
			}
		}
		if len(s.DependentSkills) > 0 {
			if _, exists := meta["dependent_skills"]; !exists {
				if b, err := json.Marshal(s.DependentSkills); err == nil {
					meta["dependent_skills"] = string(b)
				}
			}
		}
		skillPB := proto.Skill_builder{
			Name:         googleproto.String(s.Name),
			Description:  googleproto.String(s.Description),
			Content:      googleproto.String(s.Content),
			AllowedTools: s.AllowedTools,
			Metadata:     meta,
		}.Build()
		sources = append(sources, proto.SkillSource_builder{Skill: skillPB}.Build())
	}
	return proto.SkillsConfig_builder{
		Enabled: googleproto.Bool(true),
		Skills:  sources,
	}.Build()
}

func validateSubagentConfig(caps CapabilitiesConfig, subagents []SubagentConfig) error {
	declared := make(map[string]bool, len(subagents))
	for _, sa := range subagents {
		if sa.Name != "" {
			declared[sa.Name] = true
		}
	}
	check := func(ctx string, allowed []string) error {
		var unknown []string
		for _, n := range allowed {
			if !declared[n] {
				unknown = append(unknown, n)
			}
		}
		if len(unknown) > 0 {
			sort.Strings(unknown)
			return fmt.Errorf("unknown subagent name(s) in %s: %v", ctx, unknown)
		}
		return nil
	}
	if err := check("CapabilitiesConfig.AllowedSubagents", caps.AllowedSubagents); err != nil {
		return err
	}
	for _, sa := range subagents {
		if sa.Capabilities != nil {
			if err := check(fmt.Sprintf("SubagentConfig(%q).Capabilities.AllowedSubagents", sa.Name), sa.Capabilities.AllowedSubagents); err != nil {
				return err
			}
		}
	}
	return nil
}

func toProtoSubagentSkillsConfig(cfg *SubagentSkillsConfig) (*proto.SubagentSkillsConfig, error) {
	if cfg == nil {
		return nil, nil
	}
	setCount := 0
	if cfg.InheritConfig != nil {
		setCount++
	}
	if cfg.NoneConfig != nil {
		setCount++
	}
	if cfg.OverrideConfig != nil {
		setCount++
	}
	if setCount > 1 {
		return nil, fmt.Errorf("SubagentSkillsConfig: at most one of InheritConfig, NoneConfig, or OverrideConfig may be set")
	}
	b := proto.SubagentSkillsConfig_builder{}
	switch {
	case cfg.NoneConfig != nil:
		b.NoneConfig = &proto.SubagentSkillsConfig_NoneConfig{}
	case cfg.InheritConfig != nil:
		b.InheritConfig = proto.SubagentSkillsConfig_InheritConfig_builder{
			ExtraSkillsPaths: cfg.InheritConfig.ExtraSkillsPaths,
			SkillNames:       cfg.InheritConfig.SkillNames,
		}.Build()
	case cfg.OverrideConfig != nil:
		b.OverrideConfig = proto.SubagentSkillsConfig_OverrideConfig_builder{
			SkillsPaths: cfg.OverrideConfig.SkillsPaths,
		}.Build()
	default:
		return nil, nil
	}
	return b.Build(), nil
}

func buildCustomSubagentsProtos(subagents []SubagentConfig, toolRunner *ToolRunner) ([]*proto.CustomAgent, error) {
	if len(subagents) == 0 {
		return nil, nil
	}
	registered := map[string]*proto.Tool{}
	if toolRunner != nil {
		for _, pt := range toolRunner.ProtoTools() {
			registered[pt.GetName()] = pt
		}
	}

	out := make([]*proto.CustomAgent, 0, len(subagents))
	for _, sa := range subagents {
		var subTools []*proto.Tool
		for _, item := range sa.Tools {
			switch t := item.(type) {
			case string:
				if pt, ok := registered[t]; ok {
					subTools = append(subTools, pt)
				} else {
					subTools = append(subTools, proto.Tool_builder{Name: googleproto.String(t)}.Build())
				}
			default:
				sr, err := BuildToolRunner([]any{t})
				if err != nil {
					return nil, fmt.Errorf("subagent %q tool: %w", sa.Name, err)
				}
				subTools = append(subTools, sr.ProtoTools()...)
			}
		}

		subCaps := CapabilitiesConfig{EnableSubagents: true}
		behavior := AgentBehaviorAutonomous
		if sa.Capabilities != nil {
			subCaps.EnabledTools = sa.Capabilities.EnabledTools
			subCaps.DisabledTools = sa.Capabilities.DisabledTools
			subCaps.AllowedSubagents = sa.Capabilities.AllowedSubagents
			subCaps.RunCommand = sa.Capabilities.RunCommand
			if sa.Capabilities.AgentBehavior != "" {
				behavior = sa.Capabilities.AgentBehavior
			}
		}

		skillsPB, err := toProtoSubagentSkillsConfig(sa.SkillsConfig)
		if err != nil {
			return nil, fmt.Errorf("subagent %q: %w", sa.Name, err)
		}

		cb := proto.CustomAgent_builder{
			Name:               googleproto.String(sa.Name),
			Description:        googleproto.String(sa.Description),
			SystemInstructions: toProtoSystemInstructions(sa.SystemInstructions),
			HarnessSideTools:   buildHarnessSideTools(subCaps),
			Tools:              subTools,
			AgentBehavior:      toProtoAgentBehavior(behavior).Enum(),
			SkillsConfig:       skillsPB,
		}
		if sa.Model != "" {
			cb.Model = proto.ModelConfig_builder{Name: googleproto.String(sa.Model)}.Build()
		}
		out = append(out, cb.Build())
	}
	return out, nil
}
