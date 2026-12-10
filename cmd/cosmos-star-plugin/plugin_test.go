package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	antigravity "github.com/qtopie/antigravity-sdk-go"
)

func newProvisioned(t *testing.T, r *mockRunner, files map[string]string, mut func(*pluginConfig)) *agentsPlugin {
	t.Helper()
	dir := t.TempDir()
	for n, c := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p := newAgentsPlugin()
	p.runnerFor = func(pluginConfig) AgentRunner { return r }
	cfg := pluginConfig{AgentsDir: dir, GeminiAPIKey: "AIzaTESTKEY"}
	if mut != nil {
		mut(&cfg)
	}
	if err := p.setup(cfg, &mockBridge{}, nil, p.Dispatcher().RegisterInvoke); err != nil {
		t.Fatalf("setup: %v", err)
	}
	t.Cleanup(func() { _ = p.Destroy(context.Background()) })
	return p
}

func call(t *testing.T, p *agentsPlugin, action string, payload any) (json.RawMessage, error) {
	t.Helper()
	b, _ := json.Marshal(payload)
	return p.Dispatcher().DispatchInvoke(context.Background(), action, b)
}

const reviewer = "---\nname: reviewer\ndescription: Read-only reviewer\n---\nReview carefully."

func TestPlugin_ExposesExpectedToolsAndCapabilities(t *testing.T) {
	p := newProvisioned(t, &mockRunner{}, map[string]string{"r.md": reviewer}, nil)
	var names []string
	for _, d := range p.Tools() {
		names = append(names, d.Name)
		if !strings.Contains(d.InputSchema, `"type":"object"`) || d.Description == "" {
			t.Errorf("tool %s needs schema and description: %+v", d.Name, d)
		}
	}
	sort.Strings(names)
	wantTools := "approve,cancel,cancel_turn,get_cognitor_engine,list,list_models,poll_turn,pool_stats,reload,resolve_permission,run,set_cognitor_engine,shed_idle,start_turn,status"
	if strings.Join(names, ",") != wantTools {
		t.Fatalf("unexpected tools: %v", names)
	}
	if got := strings.Join(p.Capabilities(), ","); got != "lifecycle,agent,cognitor" {
		t.Fatalf("capabilities must be lifecycle,agent,cognitor, got %s", got)
	}
	if p.ID() != "ext.cosmos.agents" {
		t.Fatalf("unexpected module id %s", p.ID())
	}
}

func TestPlugin_RunStatusRoundTripThroughDispatcher(t *testing.T) {
	r := &mockRunner{script: []Event{{Kind: EventText, Content: "looks good"}}}
	p := newProvisioned(t, r, map[string]string{"r.md": reviewer}, nil)

	out, err := call(t, p, "list", map[string]any{})
	if err != nil || !strings.Contains(string(out), `"reviewer"`) {
		t.Fatalf("list: %s %v", out, err)
	}
	out, err = call(t, p, "run", map[string]any{"agent": "reviewer", "prompt": "review"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var res RunResult
	_ = json.Unmarshal(out, &res)
	if res.TaskID == "" {
		t.Fatalf("run must return task_id, got %s", out)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		out, _ = call(t, p, "status", map[string]any{"task_id": res.TaskID})
		var st StatusResult
		_ = json.Unmarshal(out, &st)
		if st.State == StateCompleted {
			if st.Result != "looks good" {
				t.Fatalf("result: %+v", st)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("task did not complete")
}

func TestPlugin_ErrorsSurfaceFromTools(t *testing.T) {
	p := newProvisioned(t, &mockRunner{}, map[string]string{"r.md": reviewer}, nil)
	if _, err := call(t, p, "run", map[string]any{"agent": "ghost", "prompt": "x"}); err == nil {
		t.Fatal("unknown agent must error")
	}
	if _, err := call(t, p, "status", map[string]any{"task_id": "nope"}); err == nil {
		t.Fatal("unknown task must error")
	}
	if _, err := call(t, p, "approve", map[string]any{"task_id": "nope", "approve": true}); err == nil {
		t.Fatal("approving unknown task must error")
	}
}

func TestPlugin_ReloadPicksUpNewAgentsAndReportsSkips(t *testing.T) {
	p := newProvisioned(t, &mockRunner{}, map[string]string{"r.md": reviewer}, nil)
	_ = os.WriteFile(filepath.Join(p.cfg.AgentsDir, "new.md"), []byte("---\nname: helper\ndescription: h\n---\nhi"), 0o600)
	_ = os.WriteFile(filepath.Join(p.cfg.AgentsDir, "bad.md"), []byte("nope"), 0o600)
	out, err := call(t, p, "reload", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	var rr reloadResp
	_ = json.Unmarshal(out, &rr)
	if rr.Loaded != 2 || len(rr.Skipped) != 1 || rr.Skipped[0].File != "bad.md" {
		t.Fatalf("reload result wrong: %+v", rr)
	}
}

func TestPlugin_SetupSucceedsWithoutAPIKeyForDelayedAuth(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	p := newAgentsPlugin()
	p.runnerFor = func(pluginConfig) AgentRunner { return &mockRunner{} }
	if err := p.setup(pluginConfig{AgentsDir: t.TempDir()}, &mockBridge{}, nil, p.Dispatcher().RegisterInvoke); err != nil {
		t.Fatalf("expected setup to succeed without API key (delayed auth for acp/local_openai), got %v", err)
	}
	_ = p.Destroy(context.Background())
}

type fakeSecretLoader struct {
	vals map[string]string
	err  error
}

func (f *fakeSecretLoader) Load(_ context.Context, key string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	if v, ok := f.vals[key]; ok {
		return v, nil
	}
	return "", errors.New("secret not found")
}

func TestResolveAPIKeyPrecedence(t *testing.T) {
	env := map[string]string{"GEMINI_API_KEY": "from-env", "GOOGLE_API_KEY": "from-google"}
	get := func(k string) string { return env[k] }
	sec := &fakeSecretLoader{vals: map[string]string{"gemini_api_key": "from-sec-lower"}}

	if k := (pluginConfig{GeminiAPIKey: "from-cfg"}).resolveAPIKey(context.Background(), sec, get); k != "from-cfg" {
		t.Fatalf("config must win, got %s", k)
	}
	if k := (pluginConfig{}).resolveAPIKey(context.Background(), sec, get); k != "from-sec-lower" {
		t.Fatalf("secret store gemini_api_key must beat env, got %s", k)
	}
	secUpper := &fakeSecretLoader{vals: map[string]string{"GEMINI_API_KEY": "from-sec-upper"}}
	if k := (pluginConfig{}).resolveAPIKey(context.Background(), secUpper, get); k != "from-sec-upper" {
		t.Fatalf("secret store GEMINI_API_KEY must beat env, got %s", k)
	}
	secErr := &fakeSecretLoader{err: errors.New("dapr down")}
	if k := (pluginConfig{}).resolveAPIKey(context.Background(), secErr, get); k != "from-env" {
		t.Fatalf("GEMINI_API_KEY must follow secret failure, got %s", k)
	}
	delete(env, "GEMINI_API_KEY")
	if k := (pluginConfig{}).resolveAPIKey(context.Background(), nil, get); k != "from-google" {
		t.Fatalf("GOOGLE_API_KEY fallback expected, got %s", k)
	}
}

func TestBuildAgentConfigWithDefaults(t *testing.T) {
	defaults := pluginConfig{
		DefaultModel: "gemini-2.5-pro",
		GeminiAPIKey: "cfg-secret-key",
	}
	cfg, err := buildAgentConfigWithDefaults(AgentSpec{Name: "a", Sandbox: SandboxReadonly}, defaults, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "gemini-2.5-pro" {
		t.Fatalf("expected DefaultModel fallback, got %q", cfg.Model)
	}
	if cfg.APIKey != "cfg-secret-key" {
		t.Fatalf("expected cfg.APIKey=%q, got %q", defaults.GeminiAPIKey, cfg.APIKey)
	}

	overrideCfg, err := buildAgentConfigWithDefaults(AgentSpec{Name: "b", Model: "gemini-2.5-flash", Sandbox: SandboxReadonly}, defaults, nil)
	if err != nil {
		t.Fatal(err)
	}
	if overrideCfg.Model != "gemini-2.5-flash" {
		t.Fatalf("expected spec.Model override, got %q", overrideCfg.Model)
	}
}

type fakeToolBridge struct {
	calledTool string
	calledArgs map[string]any
}

func (f *fakeToolBridge) Call(_ context.Context, name string, args map[string]any) (string, error) {
	f.calledTool = name
	f.calledArgs = args
	return "bridge-ok", nil
}

// SPEC-AGENTS-PLUGIN-009: sandbox and feature mapping in the SDK adapter.
func TestBuildAgentConfig_SandboxAndMapping(t *testing.T) {
	ro, err := buildAgentConfig(AgentSpec{Name: "a", Sandbox: SandboxReadonly, Instructions: "x"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	has := func(c antigravity.AgentConfig, tl antigravity.BuiltinTool) bool {
		for _, e := range c.Capabilities.EnabledTools {
			if e == tl {
				return true
			}
		}
		return false
	}
	if !has(ro, antigravity.BuiltinToolViewFile) || has(ro, antigravity.BuiltinToolEditFile) ||
		has(ro, antigravity.BuiltinToolCreateFile) || has(ro, antigravity.BuiltinToolRunCommand) {
		t.Fatalf("readonly must expose only read tools, got %v", ro.Capabilities.EnabledTools)
	}
	if ro.Capabilities.EnableSubagents {
		t.Fatal("subagents must stay disabled")
	}
	rw, err := buildAgentConfig(AgentSpec{Name: "a", Sandbox: SandboxWorkspaceWrite}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !has(rw, antigravity.BuiltinToolEditFile) || has(rw, antigravity.BuiltinToolRunCommand) {
		t.Fatalf("workspace_write adds file edits but never run_command, got %v", rw.Capabilities.EnabledTools)
	}

	if _, err := buildAgentConfig(AgentSpec{Name: "a", Sandbox: SandboxReadonly, Tools: []string{"cosmos.x"}}, nil); err == nil {
		t.Fatal("custom tools without ToolBridge must fail closed")
	}

	bridge := &fakeToolBridge{}
	mapped, err := buildAgentConfig(AgentSpec{
		Name:      "a",
		Sandbox:   SandboxReadonly,
		Tools:     []string{"cosmos.x"},
		Model:     "gemini-4-hydrogen",
		Workspace: "/work/p",
	}, bridge)
	if err != nil {
		t.Fatal(err)
	}
	if mapped.Model != "gemini-4-hydrogen" {
		t.Errorf("model = %q, want gemini-4-hydrogen", mapped.Model)
	}
	if len(mapped.Workspaces) != 1 || mapped.Workspaces[0] != "/work/p" {
		t.Errorf("workspaces = %v, want [/work/p]", mapped.Workspaces)
	}
	tr, err := antigravity.BuildToolRunner(mapped.Tools)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tr.Execute(context.Background(), "cosmos.x", map[string]any{"k": "v"})
	if err != nil || res != "bridge-ok" || bridge.calledTool != "cosmos.x" || bridge.calledArgs["k"] != "v" {
		t.Errorf("host tool bridge execution wrong: res=%v err=%v bridge=%+v", res, err, bridge)
	}
}

func TestMapChunk(t *testing.T) {
	if ev, ok := mapChunk(antigravity.Thought{Content: "t"}); !ok || ev.Kind != EventThought {
		t.Fatalf("thought: %+v", ev)
	}
	if ev, ok := mapChunk(antigravity.Text{Content: "x"}); !ok || ev.Kind != EventText || ev.Content != "x" {
		t.Fatalf("text: %+v", ev)
	}
	if ev, ok := mapChunk(antigravity.ToolCall{Name: "view_file"}); !ok || ev.Kind != EventToolCall || ev.Tool != "view_file" {
		t.Fatalf("toolcall: %+v", ev)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDaprSecretLoader_Load(t *testing.T) {
	loader := &daprSecretLoader{
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "http://dapr.internal/v1.0/secrets/cosmos-secrets/gemini_api_key":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"gemini_api_key":"secret-1"}`)),
				}, nil
			case "http://dapr.internal/v1.0/secrets/cosmos-secrets/GEMINI_API_KEY":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"value":"secret-2"}`)),
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader(`{}`)),
				}, nil
			}
		}),
	}

	got1, err := loader.Load(context.Background(), "gemini_api_key")
	if err != nil || got1 != "secret-1" {
		t.Fatalf("Load gemini_api_key = (%q, %v), want secret-1", got1, err)
	}
	got2, err := loader.Load(context.Background(), "GEMINI_API_KEY")
	if err != nil || got2 != "secret-2" {
		t.Fatalf("Load GEMINI_API_KEY = (%q, %v), want secret-2", got2, err)
	}
	if _, err := loader.Load(context.Background(), "missing"); err == nil {
		t.Fatal("expected error for 404 secret")
	}
}
