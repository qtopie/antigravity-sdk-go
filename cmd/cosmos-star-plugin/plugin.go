package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/qtopie/cosmos-plugin-sdk/pluginsdk"
)

const (
	pluginID      = "ext.cosmos.agents"
	pluginVersion = "0.1.0"
)

// [SPEC-AGENTS-PLUGIN-006] plugin configuration.
type pluginConfig struct {
	AgentsDir        string `json:"agents_dir"`
	DefaultModel     string `json:"default_model"`
	GeminiAPIKey     string `json:"gemini_api_key"`
	HTTPSProxy       string `json:"https_proxy"`
	LocalharnessPath string `json:"localharness_path"`
	MaxConcurrent    int    `json:"max_concurrent"`
	RetentionMinutes int    `json:"retention_minutes"`
}

// resolveAPIKey: host-provisioned config first, then environment.
func (c pluginConfig) resolveAPIKey(getenv func(string) string) string {
	if c.GeminiAPIKey != "" {
		return c.GeminiAPIKey
	}
	if k := getenv("GEMINI_API_KEY"); k != "" {
		return k
	}
	return getenv("GOOGLE_API_KEY")
}

type agentsPlugin struct {
	pluginsdk.BasePlugin
	cfg       pluginConfig
	mgr       *Manager
	runnerFor func(cfg pluginConfig) AgentRunner
}

func newAgentsPlugin() *agentsPlugin {
	return &agentsPlugin{
		BasePlugin: pluginsdk.NewBase(pluginID, "Cosmos Agents", pluginVersion, pluginsdk.TypeSidecar),
		runnerFor:  func(cfg pluginConfig) AgentRunner { return newSDKRunner(cfg) },
	}
}

func (p *agentsPlugin) Capabilities() []string {
	return []string{pluginsdk.CapabilityLifecycle, pluginsdk.CapabilityAgent}
}

// Provision wires config, runner, host bridge and tools.
func (p *agentsPlugin) Provision(ctx pluginsdk.Context) error {
	var cfg pluginConfig
	if err := ctx.LoadConfig(&cfg); err != nil {
		return err
	}
	return p.setup(cfg, &hostBridge{star: ctx.Star()}, ctx.HandleInvoke)
}

type registerFunc func(action, description string, handler any)

func (p *agentsPlugin) setup(cfg pluginConfig, bridge ToolBridge, register registerFunc) error {
	if cfg.AgentsDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			cfg.AgentsDir = home + "/.cosmos-star/agents"
		}
	}
	key := cfg.resolveAPIKey(os.Getenv)
	if key == "" {
		return fmt.Errorf("no Gemini API key: set gemini_api_key in plugin config or GEMINI_API_KEY")
	}
	cfg.GeminiAPIKey = key
	p.cfg = cfg

	p.mgr = NewManager(p.runnerFor(cfg), bridge, ManagerConfig{
		MaxConcurrent: cfg.MaxConcurrent, RetentionMinutes: cfg.RetentionMinutes, Secrets: []string{key},
	})
	agents, skipped := LoadAgents(cfg.AgentsDir)
	p.mgr.SetAgents(agents)
	slog.Info("agents plugin provisioned", "component", "agents", "service", pluginID, "loaded", len(agents), "skipped", len(skipped))

	p.register(register)
	return nil
}

// --- tool request/response types (schemas are inferred from these) ---

type emptyReq struct{}

type runReq struct {
	Agent       string `json:"agent" desc:"Expert agent name (see list)"`
	Prompt      string `json:"prompt" desc:"Task for the expert"`
	Workspace   string `json:"workspace,omitempty" desc:"Absolute workspace path inside the agent's declared scope"`
	TraceParent string `json:"traceparent,omitempty" desc:"W3C traceparent"`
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
	return listResp{Agents: p.mgr.List()}, nil
}

func (p *agentsPlugin) doRun(ctx context.Context, r runReq) (RunResult, error) {
	return p.mgr.Run(ctx, RunRequest{Agent: r.Agent, Prompt: r.Prompt, Workspace: r.Workspace, TraceParent: r.TraceParent})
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

// register exposes the actions; the host namespaces them as ext.cosmos.agents.<action>.
func (p *agentsPlugin) register(reg registerFunc) {
	reg("list", "List available expert agents (name, description, sandbox, tool allowlist).", p.doList)
	reg("run", "Delegate a task to an expert agent. Returns task_id immediately; poll with status.", p.doRun)
	reg("status", "Get task state, incremental steps (since_seq) and the final result.", p.doStatus)
	reg("cancel", "Cancel a running or awaiting-approval expert task.", p.doCancel)
	reg("approve", "Approve or reject an expert task in AWAITING_APPROVAL. Human-only: must be gated by the host.", p.doApprove)
	reg("reload", "Rescan the agents directory for declaration changes.", p.doReload)
}

func (p *agentsPlugin) Destroy(ctx context.Context) error {
	if p.mgr != nil {
		p.mgr.Shutdown(ctx)
	}
	return nil
}

func (p *agentsPlugin) Stop() error {
	if p.mgr != nil {
		p.mgr.Shutdown(context.Background())
	}
	return nil
}
