// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0

package antigravity

import (
	"context"
	"sync"
	"time"
)

type ConversationState struct {
	mu                sync.RWMutex
	conn              Connection
	steps             []Step
	turnStartIndices  []int
	compactionIndices []int
	maxHistorySize    int
	turnStartUsage    *UsageMetadata
}

const DefaultMaxHistorySize = 10000

// idleGracePeriod bounds how long a finished response waits for the turn to go idle.
const idleGracePeriod = 5 * time.Second

func NewConversationState(conn Connection) *ConversationState {
	return &ConversationState{
		conn:           conn,
		maxHistorySize: DefaultMaxHistorySize,
	}
}

type ChatResponseGo struct {
	chunks <-chan StreamChunk
	conv   *ConversationState
}

func (r *ChatResponseGo) Chunks() <-chan StreamChunk {
	return r.chunks
}

func (c *ConversationState) Send(ctx context.Context, prompt ContentPrimitive) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.turnStartIndices = append(c.turnStartIndices, len(c.steps))
	if ur, ok := c.conn.(UsageReporter); ok {
		start := ur.CumulativeUsage()
		c.turnStartUsage = &start
	}
	return c.conn.Send(ctx, prompt, nil)
}

func (c *ConversationState) ReceiveChunks(ctx context.Context) <-chan StreamChunk {
	out := make(chan StreamChunk)
	steps, err := c.conn.ReceiveSteps(ctx)
	if err != nil {
		close(out)
		return out
	}

	go func() {
		defer close(out)
		for step := range steps {
			c.mu.Lock()
			c.steps = append(c.steps, step)
			c.mu.Unlock()

			// Check for model response
			if step.Source == StepSourceModel && step.Target == StepTargetUser {
				if step.ThinkingDelta != "" {
					out <- Thought{Content: step.ThinkingDelta}
				} else if step.Thinking != "" && step.Status == StepStatusDone {
					out <- Thought{Content: step.Thinking}
				}

				if step.ContentDelta != "" {
					out <- Text{Content: step.ContentDelta}
				} else if step.Content != "" && step.Status == StepStatusDone {
					out <- Text{Content: step.Content}
				}
			}

			for _, tc := range step.ToolCalls {
				out <- tc
			}

			// Terminate ONLY if it's a completed MODEL response, or if the stream ends
			if step.IsCompleteResponse != nil && *step.IsCompleteResponse {
				// Let the harness finish the turn so the final usage update has landed
				// before the caller reads LastTurnUsage.
				idleCtx, cancel := context.WithTimeout(ctx, idleGracePeriod)
				_ = c.conn.WaitForIdle(idleCtx)
				cancel()
				break
			}
		}
	}()
	return out
}

func (c *ConversationState) History() []Step {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]Step{}, c.steps...)
}

func (c *ConversationState) Chat(ctx context.Context, prompt ContentPrimitive) (*ChatResponseGo, error) {
	if err := c.Send(ctx, prompt); err != nil {
		return nil, err
	}
	return &ChatResponseGo{
		chunks: c.ReceiveChunks(ctx),
		conv:   c,
	}, nil
}

func (c *ConversationState) Close(ctx context.Context) error {
	return c.conn.Close(ctx)
}

// TotalUsage returns the token usage accumulated across all turns of the session. The second
// result is false when the connection does not report usage.
func (c *ConversationState) TotalUsage() (UsageMetadata, bool) {
	ur, ok := c.conn.(UsageReporter)
	if !ok {
		return UsageMetadata{}, false
	}
	return ur.CumulativeUsage(), true
}

// TrajectoryUsages returns cumulative usage keyed by trajectory ID (main agent and subagents).
func (c *ConversationState) TrajectoryUsages() map[string]UsageMetadata {
	if ur, ok := c.conn.(UsageReporter); ok {
		return ur.TrajectoryUsages()
	}
	return map[string]UsageMetadata{}
}

// LastTurnUsage returns the usage of the most recent turn, or nil if none was recorded.
func (c *ConversationState) LastTurnUsage() *UsageMetadata {
	c.mu.RLock()
	start := c.turnStartUsage
	c.mu.RUnlock()
	ur, ok := c.conn.(UsageReporter)
	if !ok || start == nil {
		return nil
	}
	diff := ur.CumulativeUsage().Sub(*start)
	if diff.IsZero() {
		return nil
	}
	return &diff
}

// SandboxStatus returns the OS sandbox state reported by the harness, if any.
func (c *ConversationState) SandboxStatus() *SandboxStatus {
	if ur, ok := c.conn.(UsageReporter); ok {
		return ur.SandboxStatus()
	}
	return nil
}
