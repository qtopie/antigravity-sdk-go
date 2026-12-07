// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0

package antigravity

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/qtopie/antigravity-sdk-go/proto"
)

func TestInlineSkillsAndValidation(t *testing.T) {
	sc := buildSkillsConfigProto([]InlineSkill{
		{
			Name:            "emoji",
			Description:     "use emoji",
			Content:         "# Emoji",
			AllowedTools:    []string{"view_file"},
			DependentTools:  []string{"list_directory"},
			DependentSkills: []string{"base"},
			Metadata:        map[string]string{"visibility": "hidden"},
		},
	})
	if !sc.GetEnabled() || len(sc.GetSkills()) != 1 {
		t.Fatalf("unexpected skills config: %+v", sc)
	}
	sk := sc.GetSkills()[0].GetSkill()
	if sk.GetName() != "emoji" || sk.GetMetadata()["visibility"] != "hidden" {
		t.Errorf("skill wrong: %+v", sk)
	}
	var depTools []string
	if err := json.Unmarshal([]byte(sk.GetMetadata()["dependent_tools"]), &depTools); err != nil || len(depTools) != 1 || depTools[0] != "list_directory" {
		t.Errorf("dependent_tools metadata wrong: %v", sk.GetMetadata())
	}

	s := NewLocalConnectionStrategy(AgentConfig{
		SkillsPaths:  []string{"/tmp/skills"},
		InlineSkills: []InlineSkill{{Name: "x", Description: "d", Content: "c"}},
	})
	if s.configErr == nil {
		t.Error("combining InlineSkills and SkillsPaths must return configErr")
	}
}

func TestSubagentsAndSkillsConfig(t *testing.T) {
	if err := validateSubagentConfig(
		CapabilitiesConfig{AllowedSubagents: []string{"missing"}},
		[]SubagentConfig{{Name: "helper", Description: "h"}},
	); err == nil {
		t.Error("unknown allowed subagent must fail validation")
	}

	tr, err := BuildToolRunner([]any{ToolDefinition{Name: "shared", Func: func() string { return "ok" }}})
	if err != nil {
		t.Fatal(err)
	}

	agents, err := buildCustomSubagentsProtos([]SubagentConfig{
		{
			Name:               "helper",
			Description:        "helps",
			SystemInstructions: CustomSystemInstructions{Text: "custom"},
			Model:              "gemini-4-hydrogen",
			Tools:              []any{"shared", ToolDefinition{Name: "local", Func: func() int { return 1 }}},
			Capabilities: &SubagentCapabilities{
				AgentBehavior: AgentBehaviorMinimal,
				EnabledTools:  []BuiltinTool{BuiltinToolViewFile},
			},
			SkillsConfig: &SubagentSkillsConfig{
				InheritConfig: &SubagentInheritSkillsConfig{SkillNames: []string{"emoji"}},
			},
		},
		{
			Name:         "isolated",
			Description:  "no skills",
			SkillsConfig: &SubagentSkillsConfig{NoneConfig: &SubagentNoneSkillsConfig{}},
		},
	}, tr)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 2 {
		t.Fatalf("len = %d", len(agents))
	}
	a0 := agents[0]
	if a0.GetName() != "helper" || a0.GetModel().GetName() != "gemini-4-hydrogen" ||
		a0.GetAgentBehavior() != proto.AgentBehavior_AGENT_BEHAVIOR_MINIMAL ||
		len(a0.GetTools()) != 2 ||
		len(a0.GetSkillsConfig().GetInheritConfig().GetSkillNames()) != 1 ||
		a0.GetSystemInstructions().GetCustom().GetPart()[0].GetText() != "custom" {
		t.Errorf("subagent 0 wrong: %+v", a0)
	}
	if agents[1].GetSkillsConfig().WhichMode() != proto.SubagentSkillsConfig_NoneConfig_case {
		t.Errorf("subagent 1 skills mode wrong: %v", agents[1].GetSkillsConfig().WhichMode())
	}

	if _, err := toProtoSubagentSkillsConfig(&SubagentSkillsConfig{
		InheritConfig: &SubagentInheritSkillsConfig{},
		NoneConfig:    &SubagentNoneSkillsConfig{},
	}); err == nil {
		t.Error("multiple SubagentSkillsConfig fields must fail")
	}
}

func TestAutoPolicy(t *testing.T) {
	cfg, dyn := toProtoPolicyConfig([]Policy{
		Auto(func(ToolCall, string) (bool, error) { return true, nil }, WithAutoModel("gemini-4-hydrogen")),
	})
	if !cfg.GetAutoConfig().GetEnabled() || cfg.GetAutoConfig().GetModel() != "gemini-4-hydrogen" {
		t.Errorf("auto config wrong: %+v", cfg.GetAutoConfig())
	}
	if _, ok := dyn["auto"]; !ok {
		t.Error("auto rule must be registered in dynamic policy map")
	}
}

func TestTriggerRunnerAndWatchDir(t *testing.T) {
	dir := t.TempDir()
	got := make(chan []FileChange, 4)

	tr, err := BuildTriggerRunner([]any{
		WatchDirTrigger(dir, 30*time.Millisecond, func(changes []FileChange) ContentPrimitive {
			got <- changes
			return TextContent("changed")
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	delivered := make(chan ContentPrimitive, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := tr.Start(ctx, func(p ContentPrimitive) error {
		delivered <- p
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)

	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hi"), 0644); err != nil {
		t.Fatal(err)
	}

	select {
	case changes := <-got:
		if len(changes) != 1 || changes[0].Kind != FileChangeKindAdded {
			t.Errorf("unexpected changes: %+v", changes)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for file change trigger")
	}

	select {
	case msg := <-delivered:
		if msg != TextContent("changed") {
			t.Errorf("unexpected delivered message: %v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for trigger delivery")
	}

	if err := tr.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestLocalOpenAIConnectionStrategy(t *testing.T) {
	bad := NewLocalOpenAIConnectionStrategy(AgentConfig{Model: "llama3"})
	if bad.configErr == nil {
		t.Error("LocalOpenAIConnectionStrategy without BaseURL must fail")
	}

	ok := NewLocalOpenAIConnectionStrategy(AgentConfig{
		Model:   "llama3",
		BaseURL: "http://localhost:11434/v1",
	})
	if ok.configErr != nil {
		t.Fatalf("unexpected error: %v", ok.configErr)
	}
	models := ok.buildModels()
	if models[0].WhichEndpoint() != proto.ModelConfig_GemmaEndpoint_case ||
		models[0].GetGemmaEndpoint().GetBaseUrl() != "http://localhost:11434/v1" ||
		models[0].GetName() != "llama3" {
		t.Errorf("GemmaEndpoint wrong: %+v", models[0])
	}
}
