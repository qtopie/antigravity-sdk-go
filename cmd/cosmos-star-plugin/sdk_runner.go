package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	antigravity "github.com/qtopie/antigravity-sdk-go"
)

// [SPEC-AGENTS-PLUGIN-003] The only file that imports the Antigravity SDK.

type sdkRunner struct {
	cfg pluginConfig
}

func newSDKRunner(cfg pluginConfig) *sdkRunner {
	// The SDK reads these from the process environment; this plugin is a
	// dedicated sidecar process, so setting them here is contained.
	if cfg.GeminiAPIKey != "" {
		_ = os.Setenv("GEMINI_API_KEY", cfg.GeminiAPIKey)
	}
	if cfg.LocalharnessPath != "" {
		_ = os.Setenv("ANTIGRAVITY_HARNESS_PATH", cfg.LocalharnessPath)
	}
	if cfg.HTTPSProxy != "" {
		_ = os.Setenv("HTTPS_PROXY", cfg.HTTPSProxy)
	}
	return &sdkRunner{cfg: cfg}
}

var (
	readonlyBuiltins = []antigravity.BuiltinTool{
		antigravity.BuiltinToolListDir, antigravity.BuiltinToolSearchDir,
		antigravity.BuiltinToolFindFile, antigravity.BuiltinToolViewFile, antigravity.BuiltinToolFinish,
	}
	writeBuiltins = []antigravity.BuiltinTool{
		antigravity.BuiltinToolCreateFile, antigravity.BuiltinToolEditFile,
	}
)

// buildAgentConfig maps a spec to SDK config, wiring tools, model, workspace, and sandbox.
func buildAgentConfig(spec AgentSpec, tools ToolBridge) (antigravity.AgentConfig, error) {
	var cfg antigravity.AgentConfig
	if len(spec.Tools) > 0 && tools == nil {
		return cfg, fmt.Errorf("agent %q declares host tools %v, but no ToolBridge was provided", spec.Name, spec.Tools)
	}
	for _, toolName := range spec.Tools {
		name := toolName
		cfg.Tools = append(cfg.Tools, antigravity.ToolDefinition{
			Name:        name,
			Description: fmt.Sprintf("Invoke host tool %q via cosmos-star security gate.", name),
			Func: func(ctx context.Context, args map[string]any) (string, error) {
				return tools.Call(ctx, name, args)
			},
		})
	}
	if spec.Model != "" {
		cfg.Model = spec.Model
	}
	if spec.Workspace != "" {
		cfg.Workspaces = []string{spec.Workspace}
	}
	enabled := append([]antigravity.BuiltinTool(nil), readonlyBuiltins...)
	if spec.Sandbox == SandboxWorkspaceWrite {
		enabled = append(enabled, writeBuiltins...)
	}
	cfg.SystemInstructions = spec.Instructions
	cfg.Capabilities = antigravity.CapabilitiesConfig{EnabledTools: enabled, EnableSubagents: false}
	return cfg, nil
}

func (r *sdkRunner) Start(ctx context.Context, spec AgentSpec, prompt string, tools ToolBridge) (Session, error) {
	cfg, err := buildAgentConfig(spec, tools)
	if err != nil {
		return nil, err
	}
	inner := cfg
	cfg.CreateStrategy = func(_ []any, _ []any) (antigravity.ConnectionStrategy, error) {
		return antigravity.NewLocalConnectionStrategy(inner), nil
	}
	agent := antigravity.NewAgent(cfg)
	if err := agent.Start(ctx); err != nil {
		return nil, fmt.Errorf("start agent: %w", err)
	}
	resp, err := agent.Chat(ctx, antigravity.TextContent(prompt))
	if err != nil {
		_ = agent.Stop(context.Background())
		return nil, fmt.Errorf("chat: %w", err)
	}

	s := &sdkSession{agent: agent, events: make(chan Event, 64), done: make(chan struct{})}
	s.producer.Add(1)
	go func() {
		defer s.producer.Done()
		defer close(s.events)
		for chunk := range resp.Chunks() {
			ev, ok := mapChunk(chunk)
			if !ok {
				continue
			}
			select {
			case s.events <- ev:
			case <-s.done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return s, nil
}

func mapChunk(c antigravity.StreamChunk) (Event, bool) {
	switch v := c.(type) {
	case antigravity.Thought:
		return Event{Kind: EventThought, Content: v.Content}, true
	case antigravity.Text:
		return Event{Kind: EventText, Content: v.Content}, true
	case antigravity.ToolCall:
		return Event{Kind: EventToolCall, Tool: v.Name, Content: strings.TrimSpace(fmt.Sprint(v.Args))}, true
	}
	return Event{}, false
}

type sdkSession struct {
	agent    *antigravity.Agent
	events   chan Event
	done     chan struct{}
	producer sync.WaitGroup
	closed   bool
}

func (s *sdkSession) Events() <-chan Event { return s.events }

func (s *sdkSession) Close(ctx context.Context) error {
	if s.closed {
		return nil
	}
	s.closed = true
	close(s.done)
	err := s.agent.Stop(ctx)
	s.producer.Wait()
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
