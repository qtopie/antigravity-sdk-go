package main

import (
	"context"
	"encoding/json"
	"fmt"
)

// [SPEC-AGENTS-PLUGIN-004] Host tool bridge: calls the host's InvokeTool, which
// enforces the SecurityGate (SPEC-AGENTS-PLUGIN-010).

const (
	hostAppID  = "cosmos-star"
	actorAgent = "agent:ext.cosmos.agents"
)

// invoker is satisfied by starclient.Client.
type invoker interface {
	Invoke(ctx context.Context, appID, method string, data any) ([]byte, error)
}

type hostBridge struct {
	star invoker
}

type hostInvokeRequest struct {
	Tool        string         `json:"tool"`
	Parameters  map[string]any `json:"parameters"`
	TraceParent string         `json:"traceparent,omitempty"`
	Actor       string         `json:"actor"`
}

type hostInvokeResponse struct {
	Success  bool   `json:"success"`
	Output   string `json:"output"`
	Error    string `json:"error"`
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
	TaskID   string `json:"task_id"`
}

// Call returns the tool output on success. Gate refusals (denied / deferred /
// needs_calibration) and failures become errors the agent can read and react to.
func (b *hostBridge) Call(ctx context.Context, name string, args map[string]any) (string, error) {
	if b.star == nil {
		return "", fmt.Errorf("host client unavailable")
	}
	raw, err := b.star.Invoke(ctx, hostAppID, "InvokeTool", hostInvokeRequest{
		Tool: name, Parameters: args, TraceParent: TraceParentFrom(ctx), Actor: actorAgent,
	})
	if err != nil {
		return "", fmt.Errorf("host invoke %s: %w", name, err)
	}
	var resp hostInvokeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("host invoke %s: malformed response: %w", name, err)
	}
	if resp.Success {
		return resp.Output, nil
	}
	switch resp.Decision {
	case "denied":
		return "", fmt.Errorf("tool %s denied by host security gate: %s", name, resp.Reason)
	case "deferred":
		return "", fmt.Errorf("tool %s requires human approval (host task %s); it was not executed", name, resp.TaskID)
	case "needs_calibration":
		return "", fmt.Errorf("tool %s has no security classification yet; ask the user to calibrate it. It was not executed", name)
	}
	if resp.Error != "" {
		return "", fmt.Errorf("tool %s failed: %s", name, resp.Error)
	}
	return "", fmt.Errorf("tool %s failed", name)
}
