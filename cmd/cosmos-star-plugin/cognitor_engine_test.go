package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	antigravity "github.com/qtopie/antigravity-sdk-go"
)

type stubACPTransport struct {
	inCh      chan json.RawMessage
	outCh     chan json.RawMessage
	closeOnce sync.Once
	closed    chan struct{}
}

func newStubACPTransport() *stubACPTransport {
	return &stubACPTransport{
		inCh:   make(chan json.RawMessage, 16),
		outCh:  make(chan json.RawMessage, 16),
		closed: make(chan struct{}),
	}
}

func (s *stubACPTransport) Send(msg json.RawMessage) error {
	select {
	case <-s.closed:
		return context.Canceled
	case s.inCh <- msg:
		return nil
	}
}

func (s *stubACPTransport) Recv() (json.RawMessage, error) {
	select {
	case <-s.closed:
		return nil, context.Canceled
	case msg, ok := <-s.outCh:
		if !ok {
			return nil, context.Canceled
		}
		return msg, nil
	}
}

func (s *stubACPTransport) Close() error {
	s.closeOnce.Do(func() {
		close(s.closed)
		close(s.inCh)
	})
	return nil
}

func (s *stubACPTransport) PID() int { return 4242 }

func TestUnifiedCognitor_DynamicEngineSwitchAndMCPWiring_SPEC_COGNITOR_017(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	// Mock ACP engine via SessionPool + custom transport factory.
	acpPool := NewSessionPool(pluginConfig{}, WithTransportFactory(func(_ context.Context, _ string, _ []string, _ map[string]string) (ACPTransport, error) {
		tr := newStubACPTransport()
		go func() {
			for raw := range tr.inCh {
				var env map[string]any
				_ = json.Unmarshal(raw, &env)
				method, _ := env["method"].(string)
				id := env["id"]
				switch method {
				case "initialize":
					b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
					tr.outCh <- b
				case "session/new":
					b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": "acp-s1"}})
					tr.outCh <- b
				case "session/prompt":
					upd, _ := json.Marshal(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "from-acp"},
							},
						},
					})
					tr.outCh <- upd
					res, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
					tr.outCh <- res
				}
			}
		}()
		return tr, nil
	}))

	// Mock SDK engine capturing AgentConfig & MCPServers and supporting an in-flight turn gate.
	var sdkMu sync.Mutex
	var capturedCfg antigravity.AgentConfig
	var capturedLocalOpenAI bool
	gateInFlight := make(chan struct{})

	sdkEng := NewCognitorSDKEngine(pluginConfig{}, func(ctx context.Context, cfg antigravity.AgentConfig, useLocal bool, prompt string, emit func(CognitorEvent)) error {
		sdkMu.Lock()
		capturedCfg = cfg
		capturedLocalOpenAI = useLocal
		sdkMu.Unlock()

		if strings.Contains(prompt, "slow") {
			<-gateInFlight
		}
		emit(CognitorEvent{Kind: "text", Content: "from-sdk:" + prompt})
		return nil
	})

	p := newAgentsPlugin()
	p.acpEngine = acpPool
	p.sdkEngine = sdkEng
	p.runnerFor = func(pluginConfig) AgentRunner { return &mockRunner{} }

	if err := p.setup(pluginConfig{AgentsDir: t.TempDir()}, &mockBridge{}, nil, p.Dispatcher().RegisterInvoke); err != nil {
		t.Fatalf("setup without API key failed: %v", err)
	}
	defer func() { _ = p.Destroy(context.Background()) }()

	// 1. Default "auto" resolves to "acp" when ACP is available.
	out, err := call(t, p, "get_cognitor_engine", map[string]any{})
	if err != nil {
		t.Fatalf("get_cognitor_engine: %v", err)
	}
	var st getCognitorEngineResponse
	_ = json.Unmarshal(out, &st)
	if st.Engine != "auto" || st.EffectiveEngine != "acp" || !st.ACPAvailable || !st.SDKAvailable {
		t.Fatalf("unexpected engine status: %+v", st)
	}

	// Start a turn on auto -> acp.
	out, err = call(t, p, "start_turn", map[string]any{
		"session_id": "s-1",
		"message":    "hello acp",
		"mode":       "copilot",
	})
	if err != nil {
		t.Fatalf("start_turn acp: %v", err)
	}
	var sr startTurnResponse
	_ = json.Unmarshal(out, &sr)
	if sr.Engine != "acp" {
		t.Fatalf("expected acp engine, got %+v", sr)
	}
	pollResp := pollUntilDone(t, p, sr.TurnID)
	if len(pollResp.Events) == 0 || pollResp.Events[0].Content != "from-acp" {
		t.Fatalf("unexpected acp events: %+v", pollResp)
	}

	// 2. Hot-switch to sdk + local_openai without restarting plugin.
	out, err = call(t, p, "set_cognitor_engine", map[string]any{
		"engine":       "sdk",
		"local_openai": true,
		"base_url":     "http://127.0.0.1:8080/v1",
	})
	if err != nil {
		t.Fatalf("set_cognitor_engine sdk: %v", err)
	}
	_ = json.Unmarshal(out, &st)
	if st.Engine != "sdk" || st.EffectiveEngine != "sdk" || !st.SDKLocalOpenAI || st.BaseURL != "http://127.0.0.1:8080/v1" {
		t.Fatalf("unexpected status after switch: %+v", st)
	}

	// Start a slow in-flight SDK turn with MCP loopback token.
	out, err = call(t, p, "start_turn", map[string]any{
		"session_id": "s-2",
		"message":    "slow sdk",
		"mode":       "copilot",
		"mcp_url":    "http://127.0.0.1:19999/mcp",
		"mcp_token":  "secret-token-123",
	})
	if err != nil {
		t.Fatalf("start_turn sdk: %v", err)
	}
	var sdkTurn startTurnResponse
	_ = json.Unmarshal(out, &sdkTurn)
	if sdkTurn.Engine != "sdk" {
		t.Fatalf("expected sdk engine, got %+v", sdkTurn)
	}

	// 3. Switch back to "acp" WHILE the sdk turn is still in flight; old turn must finish on sdk.
	if _, err := call(t, p, "set_cognitor_engine", map[string]any{"engine": "acp"}); err != nil {
		t.Fatalf("set_cognitor_engine acp mid-flight: %v", err)
	}
	close(gateInFlight)

	sdkPoll := pollUntilDone(t, p, sdkTurn.TurnID)
	if len(sdkPoll.Events) == 0 || sdkPoll.Events[0].Content != "from-sdk:slow sdk" {
		t.Fatalf("in-flight sdk turn must finish cleanly: %+v", sdkPoll)
	}

	sdkMu.Lock()
	if !capturedLocalOpenAI || capturedCfg.BaseURL != "http://127.0.0.1:8080/v1" {
		t.Fatalf("expected local_openai and BaseURL wired, got local=%v baseURL=%q", capturedLocalOpenAI, capturedCfg.BaseURL)
	}
	if len(capturedCfg.MCPServers) != 1 {
		t.Fatalf("expected 1 MCPServer wired, got %d", len(capturedCfg.MCPServers))
	}
	srv, ok := capturedCfg.MCPServers[0].(antigravity.McpStreamableHttpServer)
	if !ok || srv.URL != "http://127.0.0.1:19999/mcp" || srv.Headers["Authorization"] != "Bearer secret-token-123" {
		t.Fatalf("unexpected MCPServer config: %+v", capturedCfg.MCPServers[0])
	}
	sdkMu.Unlock()

	// 4. Per-turn override engine:"sdk" overrides global "acp".
	out, err = call(t, p, "start_turn", map[string]any{
		"session_id": "s-3",
		"message":    "override",
		"mode":       "chat",
		"engine":     "sdk",
	})
	if err != nil {
		t.Fatalf("start_turn override: %v", err)
	}
	var ovResp startTurnResponse
	_ = json.Unmarshal(out, &ovResp)
	if ovResp.Engine != "sdk" {
		t.Fatalf("expected per-turn engine override to sdk, got %+v", ovResp)
	}
	_ = pollUntilDone(t, p, ovResp.TurnID)

	// 5. Invalid engine rejected.
	if _, err := call(t, p, "set_cognitor_engine", map[string]any{"engine": "bogus"}); err == nil {
		t.Fatal("expected error for invalid cognitor engine")
	}
}

func pollUntilDone(t *testing.T, p *agentsPlugin, turnID string) pollTurnResponse {
	t.Helper()
	var combined pollTurnResponse
	since := 0
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		out, err := call(t, p, "poll_turn", map[string]any{
			"turn_id":   turnID,
			"since_seq": since,
			"wait_ms":   100,
		})
		if err != nil {
			t.Fatalf("poll_turn: %v", err)
		}
		var pr pollTurnResponse
		_ = json.Unmarshal(out, &pr)
		combined.Events = append(combined.Events, pr.Events...)
		since = pr.NextSeq
		if pr.Done {
			combined.Done = true
			combined.Error = pr.Error
			return combined
		}
	}
	t.Fatalf("turn %s did not finish in time", turnID)
	return combined
}
