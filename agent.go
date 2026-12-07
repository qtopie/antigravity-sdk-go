// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0

package antigravity

import (
	"context"
	"errors"
)

type AgentConfig struct {
	SystemInstructions      any
	Capabilities            CapabilitiesConfig
	Tools                   []any
	MCPServers              []McpServerConfig
	ResponseSchema          *string
	Hooks                   []any
	Triggers                []any
	Policies                []any
	Model                   string
	ThinkingLevel           ThinkingLevel
	APIKey                  string
	BaseURL                 string
	Vertex                  bool
	Project                 string
	Location                string
	Workspaces              []string
	ConversationID          string
	SessionContinuationMode SessionContinuationMode
	SaveDir                 string
	AppDataDir              string
	Env                     map[string]string
	RetryConfig             *RetryConfig
	BudgetConfig            *BudgetConfig
	CompactionConfig        *CompactionConfig
	SkillsPaths             []string
	InlineSkills            []InlineSkill
	Subagents               []SubagentConfig
	RulesFilenames          []string
	CreateStrategy          func(tools []any, hooks []any) (ConnectionStrategy, error)
}

type ConnectionStrategy interface {
	Connect(ctx context.Context) (Connection, error)
	Close(ctx context.Context) error
}

type Connection interface {
	Send(ctx context.Context, prompt ContentPrimitive, options map[string]any) error
	ReceiveSteps(ctx context.Context) (<-chan Step, error)
	IsIdle() bool
	WaitForIdle(ctx context.Context) error
	Close(ctx context.Context) error
}

type Conversation interface {
	Chat(ctx context.Context, prompt ContentPrimitive) (*ChatResponseGo, error)
	Close(ctx context.Context) error
}

type Agent struct {
	config        *AgentConfig
	conversation  Conversation
	triggerRunner *TriggerRunner
	started       bool
}

func NewAgent(config AgentConfig) *Agent {
	cfg := config
	if cfg.ResponseSchema != nil {
		cfg.Capabilities.FinishToolSchemaJSON = cfg.ResponseSchema
	}
	return &Agent{config: &cfg}
}

func (a *Agent) Start(ctx context.Context) error {
	if a.config.CreateStrategy == nil {
		return errors.New("AgentConfig.CreateStrategy is required")
	}
	strategy, err := a.config.CreateStrategy(a.config.Tools, a.config.Hooks)
	if err != nil {
		return err
	}
	conn, err := strategy.Connect(ctx)
	if err != nil {
		return err
	}
	a.conversation = NewConversationState(conn)
	if len(a.config.Triggers) > 0 {
		tr, err := BuildTriggerRunner(a.config.Triggers)
		if err != nil {
			_ = a.conversation.Close(ctx)
			a.conversation = nil
			return err
		}
		a.triggerRunner = tr
		_ = tr.Start(ctx, func(msg ContentPrimitive) error {
			if tc, ok := conn.(interface {
				SendTriggerNotification(context.Context, string) error
			}); ok {
				if txt, ok := msg.(TextContent); ok {
					return tc.SendTriggerNotification(ctx, string(txt))
				}
			}
			return conn.Send(ctx, msg, nil)
		})
	}
	a.started = true
	return nil
}

func (a *Agent) Stop(ctx context.Context) error {
	if !a.started || a.conversation == nil {
		return nil
	}
	if a.triggerRunner != nil {
		_ = a.triggerRunner.Stop(ctx)
		a.triggerRunner = nil
	}
	err := a.conversation.Close(ctx)
	a.conversation = nil
	a.started = false
	return err
}

func (a *Agent) Chat(ctx context.Context, prompt ContentPrimitive) (*ChatResponseGo, error) {
	if !a.started || a.conversation == nil {
		return nil, errors.New("Agent session not started. Call Start() first")
	}
	return a.conversation.Chat(ctx, prompt)
}

func (a *Agent) IsStarted() bool { return a.started }

type StreamChunk interface{ IsStreamChunk() }
type Thought struct{ Content string }

func (Thought) IsStreamChunk()   {}
func (t Thought) String() string { return t.Content }

type Text struct{ Content string }

func (Text) IsStreamChunk()   {}
func (t Text) String() string { return t.Content }

// ToolCall implements StreamChunk
func (ToolCall) IsStreamChunk() {}

// TotalUsage returns the token usage accumulated over the whole session (ok is false when
// the session is not started or the connection does not report usage).
func (a *Agent) TotalUsage() (usage UsageMetadata, ok bool) {
	if cs, isState := a.conversation.(*ConversationState); isState {
		return cs.TotalUsage()
	}
	return UsageMetadata{}, false
}

// LastTurnUsage returns the usage of the most recent turn, or nil if none was recorded.
func (a *Agent) LastTurnUsage() *UsageMetadata {
	if cs, ok := a.conversation.(*ConversationState); ok {
		return cs.LastTurnUsage()
	}
	return nil
}

// TrajectoryUsages returns cumulative usage keyed by trajectory ID.
func (a *Agent) TrajectoryUsages() map[string]UsageMetadata {
	if cs, ok := a.conversation.(*ConversationState); ok {
		return cs.TrajectoryUsages()
	}
	return map[string]UsageMetadata{}
}

// SandboxStatus returns the OS sandbox state reported by the harness, if any.
func (a *Agent) SandboxStatus() *SandboxStatus {
	if cs, ok := a.conversation.(*ConversationState); ok {
		return cs.SandboxStatus()
	}
	return nil
}
