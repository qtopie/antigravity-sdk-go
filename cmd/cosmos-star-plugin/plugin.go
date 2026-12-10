package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/qtopie/cosmos-plugin-sdk/pluginsdk"
	"github.com/qtopie/cosmos-plugin-sdk/starclient"
)

const (
	pluginID      = "ext.cosmos.agents"
	pluginVersion = "0.1.0"
)

// [SPEC-AGENTS-PLUGIN-006, SPEC-COGNITOR-016, SPEC-COGNITOR-017] unified plugin configuration.
type pluginConfig struct {
	AgentsDir                string `json:"agents_dir"`
	DefaultModel             string `json:"default_model"`
	GeminiAPIKey             string `json:"gemini_api_key"`
	HTTPSProxy               string `json:"https_proxy"`
	LocalharnessPath         string `json:"localharness_path"`
	MaxConcurrent            int    `json:"max_concurrent"`
	RetentionMinutes         int    `json:"retention_minutes"`
	LocalOpenAI              bool   `json:"local_openai"`
	BaseURL                  string `json:"base_url"`
	CognitorEngine           string `json:"cognitor_engine"` // "auto" | "acp" | "sdk"
	AgyBinary                string `json:"agy_binary"`
	IdleTimeoutSeconds       int    `json:"idle_timeout_seconds"`
	PermissionTimeoutSeconds int    `json:"permission_timeout_seconds"`
	CancelGraceMs            int    `json:"cancel_grace_ms"`
}

const defaultSecretStoreName = "cosmos-secrets"

type secretLoader interface {
	Load(ctx context.Context, key string) (string, error)
}

// daprSecretLoader queries Dapr's secret store endpoint over starclient's
// RoundTripper so the plugin works with both v0.1.0 and newer SDK releases.
type daprSecretLoader struct {
	storeName string
	transport http.RoundTripper
}

func (l *daprSecretLoader) Load(ctx context.Context, key string) (string, error) {
	if l == nil || l.transport == nil || strings.TrimSpace(key) == "" {
		return "", fmt.Errorf("secret loader unavailable")
	}
	store := l.storeName
	if store == "" {
		store = defaultSecretStoreName
	}
	reqURL := fmt.Sprintf("http://%s/v1.0/secrets/%s/%s", starclient.DaprVirtualHost, url.PathEscape(store), url.PathEscape(key))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := l.transport.RoundTrip(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("secret load status %d", resp.StatusCode)
	}
	var payload map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", err
	}
	if v := strings.TrimSpace(payload[key]); v != "" {
		return v, nil
	}
	if v := strings.TrimSpace(payload["value"]); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("secret key %q empty", key)
}

// resolveAPIKey prioritizes: host config > secret store > GEMINI_API_KEY env > GOOGLE_API_KEY env.
func (c pluginConfig) resolveAPIKey(ctx context.Context, secrets secretLoader, getenv func(string) string) string {
	if k := strings.TrimSpace(c.GeminiAPIKey); k != "" {
		return k
	}
	if secrets != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		for _, keyName := range []string{"gemini_api_key", "GEMINI_API_KEY"} {
			loadCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			val, err := secrets.Load(loadCtx, keyName)
			cancel()
			if err == nil && strings.TrimSpace(val) != "" {
				return strings.TrimSpace(val)
			}
		}
	}
	if k := strings.TrimSpace(getenv("GEMINI_API_KEY")); k != "" {
		return k
	}
	return strings.TrimSpace(getenv("GOOGLE_API_KEY"))
}

type agentsPlugin struct {
	pluginsdk.BasePlugin
	cfg       pluginConfig
	mgr       *Manager
	cognitor  *CognitorDispatcher
	runnerFor func(cfg pluginConfig) AgentRunner
	acpEngine CognitorTurnEngine
	sdkEngine CognitorTurnEngine
}

func newAgentsPlugin() *agentsPlugin {
	p := &agentsPlugin{
		BasePlugin: pluginsdk.NewBase(pluginID, "Cosmos Agents & Cognitor", pluginVersion, pluginsdk.TypeSidecar),
		runnerFor:  func(cfg pluginConfig) AgentRunner { return newSDKRunner(cfg) },
	}
	p.cognitor = NewCognitorDispatcher(pluginConfig{}, NewSessionPool(pluginConfig{}), NewCognitorSDKEngine(pluginConfig{}))
	p.register(p.Dispatcher().RegisterInvoke)
	return p
}

func (p *agentsPlugin) Capabilities() []string {
	return []string{pluginsdk.CapabilityLifecycle, pluginsdk.CapabilityAgent, "cognitor"}
}

// Provision wires config, runner, host bridge and tools.
func (p *agentsPlugin) Provision(ctx pluginsdk.Context) error {
	var cfg pluginConfig
	if err := ctx.LoadConfig(&cfg); err != nil {
		return err
	}
	var secrets secretLoader
	if sc := ctx.Star(); sc != nil {
		secrets = &daprSecretLoader{storeName: defaultSecretStoreName, transport: sc}
	}
	return p.setup(cfg, &hostBridge{star: ctx.Star()}, secrets, ctx.HandleInvoke)
}

type registerFunc func(action, description string, handler any)

func (p *agentsPlugin) setup(cfg pluginConfig, bridge ToolBridge, secrets secretLoader, register registerFunc) error {
	if cfg.AgentsDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			cfg.AgentsDir = home + "/.cosmos-star/agents"
		}
	}
	key := cfg.resolveAPIKey(context.Background(), secrets, os.Getenv)
	cfg.GeminiAPIKey = key
	p.cfg = cfg

	var redactSecrets []string
	if key != "" {
		redactSecrets = append(redactSecrets, key)
	}

	p.mgr = NewManager(p.runnerFor(cfg), bridge, ManagerConfig{
		MaxConcurrent:    cfg.MaxConcurrent,
		RetentionMinutes: cfg.RetentionMinutes,
		DefaultModel:     cfg.DefaultModel,
		Secrets:          redactSecrets,
	})
	agents, skipped := LoadAgents(cfg.AgentsDir)
	p.mgr.SetAgents(agents)

	acpEng := p.acpEngine
	if acpEng == nil {
		acpEng = NewSessionPool(cfg)
	}
	sdkEng := p.sdkEngine
	if sdkEng == nil {
		sdkEng = NewCognitorSDKEngine(cfg)
	}
	if p.cognitor != nil {
		_ = p.cognitor.Close()
	}
	p.cognitor = NewCognitorDispatcher(cfg, acpEng, sdkEng)

	slog.Info("unified agents+cognitor plugin provisioned",
		"component", "agents",
		"service", pluginID,
		"loaded", len(agents),
		"skipped", len(skipped),
		"cognitor_engine", p.cognitor.GetEngineStatus().EffectiveEngine,
	)

	p.register(register)
	return nil
}

// --- tool request/response types (schemas are inferred from these) ---

type emptyReq struct{}

type runReq struct {
	Agent          string `json:"agent" desc:"Expert agent name (see list)"`
	Prompt         string `json:"prompt" desc:"Task for the expert"`
	Workspace      string `json:"workspace,omitempty" desc:"Absolute workspace path inside the agent's declared scope"`
	TraceParent    string `json:"traceparent,omitempty" desc:"W3C traceparent"`
	ResponseSchema string `json:"response_schema,omitempty" desc:"Optional JSON schema overriding structured output"`
	MaxModelCalls  int32  `json:"max_model_calls,omitempty" desc:"Optional max model calls budget"`
	MaxToolCalls   int32  `json:"max_tool_calls,omitempty" desc:"Optional max tool calls budget"`
	MaxTotalTokens int64  `json:"max_total_tokens,omitempty" desc:"Optional max total tokens budget"`
}

type statusReq struct {
	TaskID   string `json:"task_id" desc:"Task id returned by run"`
	SinceSeq int    `json:"since_seq,omitempty" desc:"Only return steps newer than this seq"`
}

type taskReq struct {
	TaskID string `json:"task_id" desc:"Task id"`
}

type approveReq struct {
	TaskID  string `json:"task_id" desc:"Task awaiting approval"`
	Approve bool   `json:"approve" desc:"true to start, false to reject"`
	Reason  string `json:"reason,omitempty" desc:"Reason (used on reject)"`
}

type taskStateResp struct {
	TaskID string    `json:"task_id"`
	State  TaskState `json:"state"`
}

type listResp struct {
	Agents []AgentSpec `json:"agents"`
}

type reloadResp struct {
	Loaded  int            `json:"loaded"`
	Skipped []SkippedAgent `json:"skipped"`
}

func (p *agentsPlugin) doList(context.Context, emptyReq) (listResp, error) {
	if p.mgr == nil {
		return listResp{Agents: []AgentSpec{}}, nil
	}
	return listResp{Agents: p.mgr.List()}, nil
}

func (p *agentsPlugin) doRun(ctx context.Context, r runReq) (RunResult, error) {
	return p.mgr.Run(ctx, RunRequest{
		Agent:          r.Agent,
		Prompt:         r.Prompt,
		Workspace:      r.Workspace,
		TraceParent:    r.TraceParent,
		ResponseSchema: r.ResponseSchema,
		MaxModelCalls:  r.MaxModelCalls,
		MaxToolCalls:   r.MaxToolCalls,
		MaxTotalTokens: r.MaxTotalTokens,
	})
}

func (p *agentsPlugin) doStatus(_ context.Context, r statusReq) (StatusResult, error) {
	return p.mgr.Status(r.TaskID, r.SinceSeq)
}

func (p *agentsPlugin) doCancel(_ context.Context, r taskReq) (taskStateResp, error) {
	st, err := p.mgr.Cancel(r.TaskID)
	return taskStateResp{TaskID: r.TaskID, State: st}, err
}

func (p *agentsPlugin) doApprove(_ context.Context, r approveReq) (taskStateResp, error) {
	st, err := p.mgr.Approve(r.TaskID, r.Approve, r.Reason)
	return taskStateResp{TaskID: r.TaskID, State: st}, err
}

func (p *agentsPlugin) doReload(context.Context, emptyReq) (reloadResp, error) {
	agents, skipped := LoadAgents(p.cfg.AgentsDir)
	p.mgr.SetAgents(agents)
	return reloadResp{Loaded: len(agents), Skipped: skipped}, nil
}

func (p *agentsPlugin) handleStartTurn(ctx context.Context, req startTurnRequest) (startTurnResponse, error) {
	return p.cognitor.StartTurn(ctx, req)
}

func (p *agentsPlugin) handlePollTurn(ctx context.Context, req pollTurnRequest) (pollTurnResponse, error) {
	return p.cognitor.PollTurn(ctx, req)
}

func (p *agentsPlugin) handleResolvePermission(_ context.Context, dec PermissionDecision) (map[string]any, error) {
	if err := p.cognitor.ResolvePermission(dec); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

func (p *agentsPlugin) handleCancelTurn(_ context.Context, req cancelTurnRequest) (map[string]any, error) {
	if err := p.cognitor.CancelTurn(req.TurnID); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

func (p *agentsPlugin) handleListModels(_ context.Context, _ emptyReq) (listModelsResponse, error) {
	return listModelsResponse{Models: p.cognitor.ListModels()}, nil
}

func (p *agentsPlugin) handlePoolStats(_ context.Context, _ emptyReq) (poolStatsResponse, error) {
	return p.cognitor.Stats(), nil
}

func (p *agentsPlugin) handleShedIdle(_ context.Context, req shedIdleRequest) (shedIdleResponse, error) {
	return p.cognitor.ShedIdle(req), nil
}

func (p *agentsPlugin) handleGetCognitorEngine(_ context.Context, _ emptyReq) (getCognitorEngineResponse, error) {
	return p.cognitor.GetEngineStatus(), nil
}

func (p *agentsPlugin) handleSetCognitorEngine(_ context.Context, req setCognitorEngineRequest) (getCognitorEngineResponse, error) {
	return p.cognitor.SetEngine(req)
}

// register exposes the expert agent and interactive cognitor actions; the host namespaces them as ext.cosmos.agents.<action>.
func (p *agentsPlugin) register(reg registerFunc) {
	reg("list", "List available expert agents (name, description, sandbox, tool allowlist).", p.doList)
	reg("run", "Delegate a task to an expert agent. Returns task_id immediately; poll with status.", p.doRun)
	reg("status", "Get task state, incremental steps (since_seq) and the final result.", p.doStatus)
	reg("cancel", "Cancel a running or awaiting-approval expert task.", p.doCancel)
	reg("approve", "Approve or reject an expert task in AWAITING_APPROVAL. Human-only: must be gated by the host.", p.doApprove)
	reg("reload", "Rescan the agents directory for declaration changes.", p.doReload)

	reg("start_turn", "Start an asynchronous cognitor turn (acp or sdk) and return turn_id.", p.handleStartTurn)
	reg("poll_turn", "Long-poll incremental cognitor events and permission requests for a turn.", p.handlePollTurn)
	reg("resolve_permission", "Resolve a pending ACP session/request_permission prompt.", p.handleResolvePermission)
	reg("cancel_turn", "Cancel an active cognitor turn and reap hung child processes.", p.handleCancelTurn)
	reg("list_models", "Return cognitor models backed by active ACP and SDK engines.", p.handleListModels)
	reg("pool_stats", "Return active/idle cognitor session statistics.", p.handlePoolStats)
	reg("shed_idle", "Evict idle cognitor sessions under host resource pressure.", p.handleShedIdle)
	reg("get_cognitor_engine", "Get active cognitor engine policy (auto|acp|sdk) and engine availability.", p.handleGetCognitorEngine)
	reg("set_cognitor_engine", "Hot-switch cognitor engine policy (auto|acp|sdk) without restarting the plugin.", p.handleSetCognitorEngine)
}

func (p *agentsPlugin) Destroy(ctx context.Context) error {
	if p.mgr != nil {
		p.mgr.Shutdown(ctx)
	}
	if p.cognitor != nil {
		_ = p.cognitor.Close()
	}
	return nil
}

func (p *agentsPlugin) Stop() error {
	if p.mgr != nil {
		p.mgr.Shutdown(context.Background())
	}
	if p.cognitor != nil {
		_ = p.cognitor.Close()
	}
	return nil
}
