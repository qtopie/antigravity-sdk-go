package main

import (
	"context"
	"encoding/json"
	"io"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type pipeACPTransport struct {
	pid     int
	inCh    chan json.RawMessage
	outCh   chan json.RawMessage
	closed  atomic.Bool
	closeCh chan struct{}
	once    sync.Once
}

func newPipeACPTransport(pid int) *pipeACPTransport {
	return &pipeACPTransport{
		pid:     pid,
		inCh:    make(chan json.RawMessage, 32),
		outCh:   make(chan json.RawMessage, 32),
		closeCh: make(chan struct{}),
	}
}

func (p *pipeACPTransport) Send(msg json.RawMessage) error {
	if p.closed.Load() {
		return io.ErrClosedPipe
	}
	select {
	case p.inCh <- msg:
		return nil
	case <-p.closeCh:
		return io.ErrClosedPipe
	}
}

func (p *pipeACPTransport) Recv() (json.RawMessage, error) {
	select {
	case msg := <-p.outCh:
		return msg, nil
	case <-p.closeCh:
		return nil, io.EOF
	}
}

func (p *pipeACPTransport) Close() error {
	p.once.Do(func() {
		p.closed.Store(true)
		close(p.closeCh)
	})
	return nil
}

func (p *pipeACPTransport) PID() int { return p.pid }

func (p *pipeACPTransport) serverPush(v any) {
	b, _ := json.Marshal(v)
	select {
	case p.outCh <- json.RawMessage(b):
	case <-p.closeCh:
	}
}

func (p *pipeACPTransport) serverRead(t *testing.T) acpEnvelope {
	t.Helper()
	select {
	case raw := <-p.inCh:
		var env acpEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("unmarshal client msg: %v", err)
		}
		return env
	case <-p.closeCh:
		t.Fatal("transport closed unexpectedly")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for client RPC message")
	}
	return acpEnvelope{}
}

func TestACPBackend_ModeArgsAndStreaming_SPEC_COGNITOR_006(t *testing.T) {
	// 1. Verify strict CLI args across all 3 execution modes (never --dangerously-skip-permissions).
	chatArgs := BuildACPArgs("chat", "/repo")
	if !slices.Contains(chatArgs, "--sandbox") || !slices.Contains(chatArgs, "plan") ||
		slices.Contains(chatArgs, "--dangerously-skip-permissions") || slices.Contains(chatArgs, "--process-per-session") {
		t.Fatalf("unexpected chat ACP args: %v", chatArgs)
	}

	copilotArgs := BuildACPArgs("copilot", "/repo")
	if !slices.Contains(copilotArgs, "--sandbox") || !slices.Contains(copilotArgs, "accept-edits") ||
		!slices.Contains(copilotArgs, "--add-dir") || slices.Contains(copilotArgs, "--dangerously-skip-permissions") {
		t.Fatalf("unexpected copilot ACP args: %v", copilotArgs)
	}

	autoArgs := BuildACPArgs("autopilot", "/repo")
	if !slices.Contains(autoArgs, "--sandbox") || !slices.Contains(autoArgs, "auto") ||
		!slices.Contains(autoArgs, "--process-per-session") || slices.Contains(autoArgs, "--dangerously-skip-permissions") {
		t.Fatalf("unexpected autopilot ACP args: %v", autoArgs)
	}

	// 2. Verify full ACP handshake & streaming events via SessionPool + pipe transport.
	var mu sync.Mutex
	var capturedArgs []string
	var capturedEnv map[string]string
	pipe := newPipeACPTransport(4242)

	// Script fake agy acp server loop
	go func() {
		for {
			select {
			case raw := <-pipe.inCh:
				var req acpEnvelope
				if json.Unmarshal(raw, &req) != nil {
					return
				}
				switch req.Method {
				case "initialize":
					pipe.serverPush(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": 1}})
				case "session/new":
					pipe.serverPush(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"sessionId": "acp-s1"}})
				case "session/prompt":
					pipe.serverPush(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"update": map[string]any{
								"sessionUpdate": "agent_thought_chunk",
								"content":       map[string]any{"type": "text", "text": "thinking..."},
							},
						},
					})
					pipe.serverPush(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"update": map[string]any{
								"sessionUpdate": "tool_call",
								"toolCallId":    "tc-1",
								"title":         "cosmos.ping",
								"status":        "completed",
							},
						},
					})
					pipe.serverPush(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "done"},
							},
						},
					})
					pipe.serverPush(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"stopReason": "end_turn"}})
				}
			case <-pipe.closeCh:
				return
			}
		}
	}()

	pool := NewSessionPool(pluginConfig{}, WithTransportFactory(func(_ context.Context, _ string, args []string, extraEnv map[string]string) (ACPTransport, error) {
		mu.Lock()
		capturedArgs = append([]string(nil), args...)
		capturedEnv = extraEnv
		mu.Unlock()
		return pipe, nil
	}))
	defer func() { _ = pool.Close() }()

	startResp, err := pool.StartTurn(context.Background(), startTurnRequest{
		SessionID: "sess-copilot-1",
		Message:   "fix tests",
		Mode:      "copilot",
		Workspace: "/repo/app",
		MCPURL:    "http://127.0.0.1:9999/mcp",
		MCPToken:  "ephemeral-tok",
	})
	if err != nil {
		t.Fatalf("StartTurn failed: %v", err)
	}

	var all []CognitorEvent
	since := 0
	for {
		pollResp, err := pool.PollTurn(context.Background(), pollTurnRequest{
			TurnID:   startResp.TurnID,
			SinceSeq: since,
			WaitMs:   500,
		})
		if err != nil {
			t.Fatalf("PollTurn failed: %v", err)
		}
		all = append(all, pollResp.Events...)
		since = pollResp.NextSeq
		if pollResp.Done {
			if pollResp.Error != "" {
				t.Fatalf("unexpected turn error: %s", pollResp.Error)
			}
			break
		}
	}

	if len(all) != 3 {
		t.Fatalf("expected 3 streamed events, got %+v", all)
	}
	if all[0].Kind != "thinking" || all[1].Kind != "tool_call" || all[2].Kind != "text" || all[2].Content != "done" {
		t.Fatalf("unexpected events sequence: %+v", all)
	}
	mu.Lock()
	if !reflect.DeepEqual(capturedArgs, BuildACPArgs("copilot", "/repo/app")) {
		t.Fatalf("args mismatch: %v", capturedArgs)
	}
	if capturedEnv["COSMOS_MCP_URL"] != "http://127.0.0.1:9999/mcp" {
		t.Fatalf("missing COSMOS_MCP_URL env: %v", capturedEnv)
	}
	mu.Unlock()
}
