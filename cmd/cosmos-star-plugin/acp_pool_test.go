package main

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func serveMockACP(pipe *pipeACPTransport, onPrompt func(reqID json.RawMessage)) {
	for {
		select {
		case raw := <-pipe.inCh:
			var env acpEnvelope
			if json.Unmarshal(raw, &env) != nil {
				return
			}
			switch env.Method {
			case "initialize":
				pipe.serverPush(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{"protocolVersion": 1}})
			case "session/new":
				pipe.serverPush(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{"sessionId": "acp-sess"}})
			case "session/prompt":
				if onPrompt != nil {
					onPrompt(env.ID)
				} else {
					pipe.serverPush(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{"stopReason": "end_turn"}})
				}
			}
		case <-pipe.closeCh:
			return
		}
	}
}

func TestACPPool_PermissionFailClosed_SPEC_COGNITOR_007(t *testing.T) {
	outcomes := make(chan string, 2)

	spawnCase := func(permTimeout time.Duration, approve bool) {
		pipe := newPipeACPTransport(100)
		go func() {
			var promptReqID json.RawMessage
			for {
				select {
				case raw := <-pipe.inCh:
					var env acpEnvelope
					if json.Unmarshal(raw, &env) != nil {
						return
					}
					switch {
					case env.Method == "initialize":
						pipe.serverPush(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{"protocolVersion": 1}})
					case env.Method == "session/new":
						pipe.serverPush(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{"sessionId": "acp-sess"}})
					case env.Method == "session/prompt":
						promptReqID = env.ID
						pipe.serverPush(map[string]any{
							"jsonrpc": "2.0",
							"id":      99,
							"method":  "session/request_permission",
							"params": map[string]any{
								"sessionId": "s-perm",
								"title":     "Modify go.mod",
							},
						})
					case env.Method == "" && string(env.ID) == "99":
						var parsed struct {
							Outcome struct {
								Outcome string `json:"outcome"`
							} `json:"outcome"`
						}
						_ = json.Unmarshal(env.Result, &parsed)
						outcomes <- parsed.Outcome.Outcome
						pipe.serverPush(map[string]any{
							"jsonrpc": "2.0",
							"id":      promptReqID,
							"result":  map[string]any{"stopReason": "end_turn"},
						})
					}
				case <-pipe.closeCh:
					return
				}
			}
		}()

		pool := NewSessionPool(pluginConfig{},
			WithPermissionTimeout(permTimeout),
			WithTransportFactory(func(context.Context, string, []string, map[string]string) (ACPTransport, error) {
				return pipe, nil
			}),
		)
		defer func() { _ = pool.Close() }()

		startResp, err := pool.StartTurn(context.Background(), startTurnRequest{
			SessionID: "s-perm",
			Message:   "edit",
			Mode:      "copilot",
		})
		if err != nil {
			t.Fatalf("StartTurn: %v", err)
		}

		since := 0
		for {
			pollResp, err := pool.PollTurn(context.Background(), pollTurnRequest{
				TurnID: startResp.TurnID, SinceSeq: since, WaitMs: 500,
			})
			if err != nil {
				t.Fatalf("PollTurn: %v", err)
			}
			since = pollResp.NextSeq
			for _, ev := range pollResp.Events {
				if ev.Kind == "permission_request" && approve {
					if err := pool.ResolvePermission(PermissionDecision{
						RequestID: ev.Permission.RequestID,
						Allow:     true,
					}); err != nil {
						t.Fatalf("ResolvePermission: %v", err)
					}
				}
			}
			if pollResp.Done {
				break
			}
		}
	}

	// Case A: Explicit approval -> outcome=selected
	spawnCase(2*time.Second, true)
	if got := <-outcomes; got != "selected" {
		t.Fatalf("expected outcome=selected on approval, got %q", got)
	}

	// Case B: Timeout -> Fail-Closed outcome=cancelled
	spawnCase(40*time.Millisecond, false)
	if got := <-outcomes; got != "cancelled" {
		t.Fatalf("expected fail-closed outcome=cancelled on timeout, got %q", got)
	}
}

func TestACPPool_IdleSleepAndShed_SPEC_COGNITOR_008(t *testing.T) {
	nowMu := sync.Mutex{}
	curTime := time.Unix(1000, 0)
	advance := func(d time.Duration) {
		nowMu.Lock()
		curTime = curTime.Add(d)
		nowMu.Unlock()
	}

	var mu sync.Mutex
	pipes := map[string]*pipeACPTransport{}
	var pidCounter atomic.Int32
	busyRelease := make(chan struct{})

	pool := NewSessionPool(pluginConfig{},
		WithClock(func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return curTime
		}),
		WithIdleTimeout(30*time.Second),
		WithTransportFactory(func(_ context.Context, _ string, _ []string, env map[string]string) (ACPTransport, error) {
			pid := int(pidCounter.Add(1)) + 1000
			p := newPipeACPTransport(pid)
			mu.Lock()
			pipes[env["COSMOS_MCP_TOKEN"]] = p
			mu.Unlock()
			go serveMockACP(p, func(promptReqID json.RawMessage) {
				if env["COSMOS_MCP_TOKEN"] == "tok-busy" {
					<-busyRelease
				}
				p.serverPush(map[string]any{"jsonrpc": "2.0", "id": promptReqID, "result": map[string]any{"stopReason": "end_turn"}})
			})
			return p, nil
		}),
	)
	defer func() {
		close(busyRelease)
		_ = pool.Close()
	}()

	// 1. Complete s-idle turn so it rests idle.
	idleStart, _ := pool.StartTurn(context.Background(), startTurnRequest{
		SessionID: "s-idle", Message: "hi", Mode: "copilot", MCPToken: "tok-idle",
	})
	for {
		pr, _ := pool.PollTurn(context.Background(), pollTurnRequest{TurnID: idleStart.TurnID, WaitMs: 200})
		if pr.Done {
			break
		}
	}

	// 2. Start s-busy turn and hold it active (ActiveCalls == 1).
	busyStart, _ := pool.StartTurn(context.Background(), startTurnRequest{
		SessionID: "s-busy", Message: "long", Mode: "copilot", MCPToken: "tok-busy",
	})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if pool.Stats().ActiveTurns == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pool.Stats().ActiveSessions != 2 || pool.Stats().ActiveTurns != 1 {
		t.Fatalf("unexpected stats before shed: %+v", pool.Stats())
	}

	// 3. Advance clock past IdleTimeout -> ShedIdle must evict s-idle ONLY, protecting s-busy.
	advance(45 * time.Second)
	shedResp := pool.ShedIdle(shedIdleRequest{MaxToShed: 5})
	if len(shedResp.ShedSessions) != 1 || shedResp.ShedSessions[0] != "s-idle" {
		t.Fatalf("expected only s-idle shed, got %+v", shedResp)
	}

	mu.Lock()
	idleClosed := pipes["tok-idle"].closed.Load()
	busyClosed := pipes["tok-busy"].closed.Load()
	mu.Unlock()
	if !idleClosed || busyClosed {
		t.Fatalf("expected s-idle closed (%v) and s-busy open (%v)", idleClosed, busyClosed)
	}

	// 4. Wake s-idle up cleanly with new turn and new token.
	wakeStart, _ := pool.StartTurn(context.Background(), startTurnRequest{
		SessionID: "s-idle", Message: "wake", Mode: "copilot", MCPToken: "tok-idle-2",
	})
	for {
		pr, _ := pool.PollTurn(context.Background(), pollTurnRequest{TurnID: wakeStart.TurnID, WaitMs: 200})
		if pr.Done {
			break
		}
	}
	mu.Lock()
	_, reSpawned := pipes["tok-idle-2"]
	mu.Unlock()
	if !reSpawned {
		t.Fatal("expected s-idle to cold-respawn with new transport on wakeup")
	}

	_ = busyStart
}

func TestACPPool_ContextCancelPropagation_SPEC_COGNITOR_009(t *testing.T) {
	pipe := newPipeACPTransport(777)
	cancelSeen := make(chan struct{}, 1)

	go func() {
		for {
			select {
			case raw := <-pipe.inCh:
				var env acpEnvelope
				if json.Unmarshal(raw, &env) != nil {
					return
				}
				switch env.Method {
				case "initialize":
					pipe.serverPush(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{"protocolVersion": 1}})
				case "session/new":
					pipe.serverPush(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{"sessionId": "acp-c"}})
				case "session/cancel":
					select {
					case cancelSeen <- struct{}{}:
					default:
					}
				}
			case <-pipe.closeCh:
				return
			}
		}
	}()

	pool := NewSessionPool(pluginConfig{},
		WithCancelGrace(50*time.Millisecond),
		WithTransportFactory(func(context.Context, string, []string, map[string]string) (ACPTransport, error) {
			return pipe, nil
		}),
	)
	defer func() { _ = pool.Close() }()

	startResp, err := pool.StartTurn(context.Background(), startTurnRequest{
		SessionID: "s-cancel", Message: "hang", Mode: "copilot",
	})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	// Wait until session/prompt reaches server (cancelable activeClient wired).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if pool.Stats().ActiveTurns == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := pool.CancelTurn(startResp.TurnID); err != nil {
		t.Fatalf("CancelTurn: %v", err)
	}

	select {
	case <-cancelSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("expected session/cancel notification sent to ACP server")
	}

	pollResp, err := pool.PollTurn(context.Background(), pollTurnRequest{
		TurnID: startResp.TurnID, WaitMs: 1000,
	})
	if err != nil {
		t.Fatalf("PollTurn after cancel: %v", err)
	}
	if !pollResp.Done {
		t.Fatal("expected cancelled turn to finish promptly")
	}

	// Transport should be force-closed after cancelGrace because mock didn't exit cleanly.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !pipe.closed.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	if !pipe.closed.Load() {
		t.Fatal("expected hung ACP transport force-closed after grace period")
	}
}
