package main

import "context"

// [SPEC-AGENTS-PLUGIN-003] Runner abstraction. Only sdk_runner.go imports the
// Antigravity SDK; everything else depends on these interfaces (mockable).

type EventKind string

const (
	EventThought    EventKind = "thought"
	EventText       EventKind = "text"
	EventToolCall   EventKind = "tool_call"
	EventToolResult EventKind = "tool_result"
	EventDone       EventKind = "done"
	EventError      EventKind = "error"
)

// Event is one step of an agent session.
type Event struct {
	Kind    EventKind
	Content string
	Tool    string
}

// Session is a running agent conversation. Events is closed when the session ends.
type Session interface {
	Events() <-chan Event
	// Close must terminate the underlying process and be safe to call once.
	Close(ctx context.Context) error
}

// ToolBridge calls host tools on behalf of an agent (governed by the host gate).
type ToolBridge interface {
	Call(ctx context.Context, name string, args map[string]any) (string, error)
}

// AgentRunner starts agent sessions.
type AgentRunner interface {
	Start(ctx context.Context, spec AgentSpec, prompt string, tools ToolBridge) (Session, error)
}
