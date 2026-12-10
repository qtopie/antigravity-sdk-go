package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	antigravity "github.com/qtopie/antigravity-sdk-go"
)

// [SPEC-AGENTS-PLUGIN-003, SPEC-COGNITOR-016, SPEC-COGNITOR-017]
// The only file that imports the Antigravity SDK.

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
	return buildAgentConfigWithDefaults(spec, pluginConfig{}, tools)
}

func resolveLocalOpenAI(spec AgentSpec, defaults pluginConfig) (bool, string) {
	useLocal := defaults.LocalOpenAI
	if spec.LocalOpenAI != nil {
		useLocal = *spec.LocalOpenAI
	}
	baseURL := strings.TrimSpace(defaults.BaseURL)
	if strings.TrimSpace(spec.BaseURL) != "" {
		baseURL = strings.TrimSpace(spec.BaseURL)
	}
	return useLocal, baseURL
}

func buildAgentConfigWithDefaults(spec AgentSpec, defaults pluginConfig, tools ToolBridge) (antigravity.AgentConfig, error) {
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
	} else if defaults.DefaultModel != "" {
		cfg.Model = defaults.DefaultModel
	}
	if defaults.GeminiAPIKey != "" {
		cfg.APIKey = defaults.GeminiAPIKey
	}
	useLocal, baseURL := resolveLocalOpenAI(spec, defaults)
	if useLocal {
		if baseURL == "" {
			return cfg, fmt.Errorf("base_url is required when local_openai is true")
		}
		cfg.BaseURL = baseURL
	} else if baseURL != "" {
		cfg.BaseURL = baseURL
	}

	if err := validateResponseSchema(spec.ResponseSchema); err != nil {
		return cfg, err
	}
	if trimmed := strings.TrimSpace(spec.ResponseSchema); trimmed != "" {
		cfg.ResponseSchema = &trimmed
	}

	if err := validateBudgetValues(spec.MaxModelCalls, spec.MaxToolCalls, spec.MaxTotalTokens); err != nil {
		return cfg, err
	}
	if spec.MaxModelCalls > 0 || spec.MaxToolCalls > 0 || spec.MaxTotalTokens > 0 {
		bc := &antigravity.BudgetConfig{}
		if spec.MaxModelCalls > 0 {
			v := spec.MaxModelCalls
			bc.MaxModelCalls = &v
		}
		if spec.MaxToolCalls > 0 {
			v := spec.MaxToolCalls
			bc.MaxToolCalls = &v
		}
		if spec.MaxTotalTokens > 0 {
			v := spec.MaxTotalTokens
			bc.MaxTotalTokens = &v
		}
		cfg.BudgetConfig = bc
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

func buildConnectionStrategy(spec AgentSpec, defaults pluginConfig, cfg antigravity.AgentConfig) (antigravity.ConnectionStrategy, error) {
	useLocal, baseURL := resolveLocalOpenAI(spec, defaults)
	if useLocal {
		if baseURL == "" {
			return nil, fmt.Errorf("base_url is required when local_openai is true")
		}
		cfg.BaseURL = baseURL
		return antigravity.NewLocalOpenAIConnectionStrategy(cfg), nil
	}
	if strings.TrimSpace(cfg.APIKey) == "" && strings.TrimSpace(os.Getenv("GEMINI_API_KEY")) == "" && strings.TrimSpace(os.Getenv("GOOGLE_API_KEY")) == "" {
		return nil, fmt.Errorf("no Gemini API key: set gemini_api_key, GEMINI_API_KEY, or enable local_openai with base_url")
	}
	return antigravity.NewLocalConnectionStrategy(cfg), nil
}

func (r *sdkRunner) Start(ctx context.Context, spec AgentSpec, prompt string, tools ToolBridge) (Session, error) {
	cfg, err := buildAgentConfigWithDefaults(spec, r.cfg, tools)
	if err != nil {
		return nil, err
	}
	strat, err := buildConnectionStrategy(spec, r.cfg, cfg)
	if err != nil {
		return nil, err
	}
	cfg.CreateStrategy = func(_ []any, _ []any) (antigravity.ConnectionStrategy, error) {
		return strat, nil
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

// --- [SPEC-COGNITOR-017] CognitorSDKEngine ---

type sdkTurnStreamFunc func(ctx context.Context, cfg antigravity.AgentConfig, useLocalOpenAI bool, prompt string, emit func(CognitorEvent)) error

// CognitorSDKEngine implements CognitorTurnEngine using antigravity-sdk-go (localharness),
// wiring LoopbackMCPBridge via McpStreamableHttpServer and supporting local_openai (llamacpp).
type CognitorSDKEngine struct {
	mu           sync.RWMutex
	cfg          pluginConfig
	streamFn     sdkTurnStreamFunc
	customStream bool
	turns        map[string]*turnState
	closing      bool
	wg           sync.WaitGroup
}

func NewCognitorSDKEngine(cfg pluginConfig, customStream ...sdkTurnStreamFunc) *CognitorSDKEngine {
	e := &CognitorSDKEngine{
		cfg:   cfg,
		turns: make(map[string]*turnState),
	}
	if len(customStream) > 0 && customStream[0] != nil {
		e.streamFn = customStream[0]
		e.customStream = true
	} else {
		e.streamFn = defaultSDKTurnStream
	}
	return e
}

func (e *CognitorSDKEngine) Name() string { return "sdk" }

func (e *CognitorSDKEngine) UpdateConfig(cfg pluginConfig) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cfg = cfg
}

func (e *CognitorSDKEngine) Available() bool {
	if e == nil {
		return false
	}
	e.mu.RLock()
	cfg := e.cfg
	custom := e.customStream
	e.mu.RUnlock()
	if custom {
		if cfg.LocalOpenAI && strings.TrimSpace(cfg.BaseURL) == "" {
			return false
		}
		return true
	}
	if cfg.LocalOpenAI {
		return strings.TrimSpace(cfg.BaseURL) != ""
	}
	return strings.TrimSpace(cfg.GeminiAPIKey) != "" ||
		strings.TrimSpace(os.Getenv("GEMINI_API_KEY")) != "" ||
		strings.TrimSpace(os.Getenv("GOOGLE_API_KEY")) != ""
}

func buildCognitorSDKConfig(cfg pluginConfig, req startTurnRequest) (antigravity.AgentConfig, bool, error) {
	sandbox := SandboxReadonly
	if m := strings.ToLower(strings.TrimSpace(req.Mode)); m == "copilot" || m == "autopilot" {
		sandbox = SandboxWorkspaceWrite
	}
	spec := AgentSpec{
		Name:      "cognitor-sdk",
		Model:     strings.TrimSpace(req.Model),
		Workspace: strings.TrimSpace(req.Workspace),
		Sandbox:   sandbox,
	}
	agentCfg, err := buildAgentConfigWithDefaults(spec, cfg, nil)
	if err != nil {
		return agentCfg, false, err
	}
	if strings.TrimSpace(req.MCPURL) != "" {
		headers := map[string]string{}
		if strings.TrimSpace(req.MCPToken) != "" {
			headers["Authorization"] = "Bearer " + req.MCPToken
		}
		agentCfg.MCPServers = append(agentCfg.MCPServers, antigravity.McpStreamableHttpServer{
			Name:             "cosmos-host",
			URL:              strings.TrimSpace(req.MCPURL),
			Type:             "http",
			Headers:          headers,
			Timeout:          30,
			SSEReadTimeout:   300,
			TerminateOnClose: true,
		})
	}
	return agentCfg, cfg.LocalOpenAI, nil
}

func defaultSDKTurnStream(ctx context.Context, cfg antigravity.AgentConfig, useLocalOpenAI bool, prompt string, emit func(CognitorEvent)) error {
	inner := cfg
	cfg.CreateStrategy = func(_ []any, _ []any) (antigravity.ConnectionStrategy, error) {
		if useLocalOpenAI {
			return antigravity.NewLocalOpenAIConnectionStrategy(inner), nil
		}
		return antigravity.NewLocalConnectionStrategy(inner), nil
	}
	agent := antigravity.NewAgent(cfg)
	if err := agent.Start(ctx); err != nil {
		return fmt.Errorf("start sdk agent: %w", err)
	}
	defer func() { _ = agent.Stop(context.Background()) }()

	resp, err := agent.Chat(ctx, antigravity.TextContent(prompt))
	if err != nil {
		return fmt.Errorf("sdk chat: %w", err)
	}
	for chunk := range resp.Chunks() {
		switch v := chunk.(type) {
		case antigravity.Thought:
			emit(CognitorEvent{Kind: "thinking", Content: v.Content, Engine: "sdk"})
		case antigravity.Text:
			emit(CognitorEvent{Kind: "text", Content: v.Content, Engine: "sdk"})
		case antigravity.ToolCall:
			emit(CognitorEvent{
				Kind:       "tool_call",
				ToolName:   v.Name,
				ToolStatus: "running",
				Arguments:  strings.TrimSpace(fmt.Sprint(v.Args)),
				Engine:     "sdk",
			})
		}
	}
	return nil
}

func (e *CognitorSDKEngine) StartTurn(_ context.Context, req startTurnRequest) (startTurnResponse, error) {
	e.mu.Lock()
	if e.closing {
		e.mu.Unlock()
		return startTurnResponse{}, fmt.Errorf("cognitor sdk engine is closing")
	}
	cfg := e.cfg
	streamFn := e.streamFn
	custom := e.customStream
	e.mu.Unlock()

	agentCfg, useLocal, err := buildCognitorSDKConfig(cfg, req)
	if err != nil {
		return startTurnResponse{}, err
	}
	if !custom && !useLocal {
		if strings.TrimSpace(agentCfg.APIKey) == "" && strings.TrimSpace(os.Getenv("GEMINI_API_KEY")) == "" && strings.TrimSpace(os.Getenv("GOOGLE_API_KEY")) == "" {
			return startTurnResponse{}, fmt.Errorf("no Gemini API key for sdk engine: configure gemini_api_key or local_openai + base_url")
		}
	}

	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = randomHex("sdk-sess")
	}
	turnID := randomHex("sdk-turn")
	turn := newTurnState(turnID, sessionID)
	turnCtx, cancel := context.WithCancel(context.Background())
	turn.cancel = cancel

	e.mu.Lock()
	e.turns[turnID] = turn
	e.mu.Unlock()

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer cancel()
		err := streamFn(turnCtx, agentCfg, useLocal, req.Message, func(ev CognitorEvent) {
			if ev.Engine == "" {
				ev.Engine = "sdk"
			}
			turn.appendEvent(ev)
		})
		if err != nil {
			turn.finish(err.Error())
		} else {
			turn.finish("")
		}
	}()

	return startTurnResponse{TurnID: turnID, Engine: "sdk"}, nil
}

func (e *CognitorSDKEngine) PollTurn(ctx context.Context, req pollTurnRequest) (pollTurnResponse, error) {
	e.mu.RLock()
	turn, ok := e.turns[req.TurnID]
	e.mu.RUnlock()
	if !ok {
		return pollTurnResponse{}, fmt.Errorf("unknown turn_id %q", req.TurnID)
	}

	events, nextSeq, done, errMsg, notifyCh := turn.snapshot(req.SinceSeq)
	if len(events) > 0 || done || req.WaitMs <= 0 {
		return pollTurnResponse{Events: events, NextSeq: nextSeq, Done: done, Error: errMsg}, nil
	}

	timer := time.NewTimer(time.Duration(req.WaitMs) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-notifyCh:
	case <-timer.C:
	case <-ctx.Done():
		return pollTurnResponse{}, ctx.Err()
	}

	events, nextSeq, done, errMsg, _ = turn.snapshot(req.SinceSeq)
	return pollTurnResponse{Events: events, NextSeq: nextSeq, Done: done, Error: errMsg}, nil
}

func (e *CognitorSDKEngine) ResolvePermission(dec PermissionDecision) error {
	return fmt.Errorf("unknown permission request_id %q", dec.RequestID)
}

func (e *CognitorSDKEngine) CancelTurn(turnID string) error {
	e.mu.RLock()
	turn, ok := e.turns[turnID]
	e.mu.RUnlock()
	if !ok {
		return fmt.Errorf("unknown turn_id %q", turnID)
	}
	turn.mu.Lock()
	cancel := turn.cancel
	turn.canceled = true
	turn.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (e *CognitorSDKEngine) ListModels() []modelInfo {
	e.mu.RLock()
	cfg := e.cfg
	e.mu.RUnlock()
	modelName := strings.TrimSpace(cfg.DefaultModel)
	if modelName == "" {
		modelName = "gemini-2.5-pro"
	}
	tags := []string{"cognitor", "sdk"}
	if cfg.LocalOpenAI {
		tags = append(tags, "local_openai")
	}
	return []modelInfo{
		{
			ID:        "agy-sdk-" + modelName,
			Provider:  "antigravity-sdk",
			ModelName: modelName,
			Tags:      tags,
		},
	}
}

func (e *CognitorSDKEngine) Stats() poolStatsResponse {
	e.mu.RLock()
	defer e.mu.RUnlock()
	activeTurns := 0
	for _, t := range e.turns {
		t.mu.Lock()
		if !t.done {
			activeTurns++
		}
		t.mu.Unlock()
	}
	return poolStatsResponse{ActiveTurns: activeTurns}
}

func (e *CognitorSDKEngine) ShedIdle(_ shedIdleRequest) shedIdleResponse {
	return shedIdleResponse{}
}

func (e *CognitorSDKEngine) Close() error {
	e.mu.Lock()
	e.closing = true
	for _, t := range e.turns {
		t.mu.Lock()
		cancel := t.cancel
		t.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
	e.mu.Unlock()
	e.wg.Wait()
	return nil
}
