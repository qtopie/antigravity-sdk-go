// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0

package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/qtopie/antigravity-sdk-go/proto"
	googleproto "google.golang.org/protobuf/proto"
)

type addArgs struct {
	A int    `json:"a" desc:"first addend"`
	B int    `json:"b,omitempty"`
	C string `json:"-"`
}

func TestToolRunnerBindingAndSchema(t *testing.T) {
	r := NewToolRunner()
	if err := r.RegisterDefinition(ToolDefinition{
		Name:        "add",
		Description: "adds two numbers",
		Func: func(ctx context.Context, tc *ToolContext, a addArgs) (int, error) {
			if ctx == nil || tc == nil {
				return 0, errors.New("missing contexts")
			}
			return a.A + a.B, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	r.SetContext(NewToolContext(plainConn{}))

	protos := r.ProtoTools()
	if len(protos) != 1 || protos[0].GetName() != "add" || protos[0].GetDescription() != "adds two numbers" {
		t.Fatalf("unexpected proto tools: %+v", protos)
	}
	var schema map[string]any
	if err := json.Unmarshal([]byte(protos[0].GetParametersJsonSchema()), &schema); err != nil {
		t.Fatal(err)
	}
	props := schema["properties"].(map[string]any)
	if _, hasC := props["C"]; hasC {
		t.Error("json:\"-\" field must be excluded from schema")
	}
	if props["a"].(map[string]any)["description"] != "first addend" {
		t.Errorf("desc tag missing: %v", props["a"])
	}
	req := schema["required"].([]any)
	if len(req) != 1 || req[0] != "a" {
		t.Errorf("required = %v, want [a]", req)
	}

	res, err := r.Execute(context.Background(), "add", map[string]any{"a": 2, "b": 3})
	if err != nil || res != 5 {
		t.Fatalf("Execute = (%v, %v), want (5, nil)", res, err)
	}

	// Type mismatch must return a clear error rather than panicking.
	if _, err := r.Execute(context.Background(), "add", map[string]any{"a": "not-an-int"}); err == nil {
		t.Error("expected type error for string passed to int field")
	}

	// Unknown tool.
	if _, err := r.Execute(context.Background(), "missing", nil); err == nil {
		t.Error("expected error for missing tool")
	}
}

func TestToolRunnerVariantsAndErrors(t *testing.T) {
	r, err := BuildToolRunner([]any{
		ToolDefinition{
			Name: "ptr",
			Func: func(a *addArgs) string { return "ok" },
		},
		ToolDefinition{
			Name: "maptool",
			Func: func(m map[string]any) (map[string]any, error) { return m, nil },
		},
		ToolDefinition{
			Name: "erronly",
			Func: func() error { return errors.New("boom") },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := r.Execute(context.Background(), "ptr", nil); err != nil || res != "ok" {
		t.Errorf("ptr nil args: (%v, %v)", res, err)
	}
	if res, err := r.Execute(context.Background(), "maptool", map[string]any{"k": "v"}); err != nil || res.(map[string]any)["k"] != "v" {
		t.Errorf("maptool: (%v, %v)", res, err)
	}
	if _, err := r.Execute(context.Background(), "erronly", nil); err == nil || err.Error() != "boom" {
		t.Errorf("erronly: %v", err)
	}

	for _, bad := range [][]any{
		{nil},
		{(*ToolDefinition)(nil)},
		{ToolDefinition{Name: "", Func: func() {}}},
		{ToolDefinition{Name: "dup", Func: func() {}}, ToolDefinition{Name: "dup", Func: func() {}}},
		{ToolDefinition{Name: "badparam", Func: func(x int) {}}},
	} {
		if _, err := BuildToolRunner(bad); err == nil {
			t.Errorf("expected BuildToolRunner error for %+v", bad)
		}
	}
}

func TestToolResultToJSON(t *testing.T) {
	if s, err := toolResultToJSON(nil); err != nil || s != "{}" {
		t.Errorf("nil = (%q, %v)", s, err)
	}
	if s, err := toolResultToJSON("hello"); err != nil || s != `{"result":"hello"}` {
		t.Errorf("scalar = (%q, %v)", s, err)
	}
	if s, err := toolResultToJSON(map[string]any{"ok": true}); err != nil || s != `{"ok":true}` {
		t.Errorf("map = (%q, %v)", s, err)
	}
}

func TestHookRouterAllLifecycleHooks(t *testing.T) {
	var seen []string
	hr, err := BuildHookRunner([]any{
		OnSessionStartFunc(func(ctx context.Context, h *HookContext, _ any) error {
			seen = append(seen, "start")
			return nil
		}),
		OnSessionEndFunc(func(ctx context.Context, h *HookContext, _ any) error {
			seen = append(seen, "end")
			return nil
		}),
		PreTurnHook(DecideFunc[ContentPrimitive](func(ctx context.Context, h *HookContext, p ContentPrimitive) (HookResult, error) {
			seen = append(seen, "pre_turn:"+string(p.(TextContent)))
			h.Set("k", "v")
			return HookResult{Allow: true}, nil
		})),
		PostTurnHook(InspectFunc[string](func(ctx context.Context, h *HookContext, s string) error {
			seen = append(seen, "post_turn:"+s+":"+h.Get("k", "").(string))
			return nil
		})),
		PreToolCallDecideHook(DecideFunc[ToolCall](func(ctx context.Context, h *HookContext, tc ToolCall) (HookResult, error) {
			seen = append(seen, "pre_tool:"+tc.Name)
			return HookResult{Allow: true, ModifiedArgs: map[string]any{"x": 1}}, nil
		})),
		PostToolCallHook(InspectFunc[ToolResult](func(ctx context.Context, h *HookContext, tr ToolResult) error {
			seen = append(seen, "post_tool:"+tr.Name)
			return nil
		})),
		OnToolErrorHook(TransformFunc[error, any](func(ctx context.Context, h *HookContext, e error) (any, error) {
			seen = append(seen, "err:"+e.Error())
			return "recovered", nil
		})),
		OnCompactionFunc(func(ctx context.Context, h *HookContext, s any) error {
			seen = append(seen, "compact:"+s.(Step).Content)
			return nil
		}),
		StopHook(TransformFunc[StopArgs, StopHookResult](func(ctx context.Context, h *HookContext, a StopArgs) (StopHookResult, error) {
			seen = append(seen, "stop:"+a.ResponseText)
			return StopHookResult{Decision: StopDecisionContinue, Reason: "keep going"}, nil
		})),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hr.EnabledLifecycleHooks()) != 9 {
		t.Fatalf("enabled hooks = %d, want 9", len(hr.EnabledLifecycleHooks()))
	}

	router := newHookRouter(hr)
	ctx := context.Background()

	// SessionStart
	r := router.handle(ctx, proto.CallHookRequest_builder{
		RequestId: googleproto.String("1"),
		Type:      proto.LifecycleHook_LIFECYCLE_HOOK_ON_SESSION_START.Enum(),
	}.Build())
	if r.WhichResult() != proto.CallHookResponse_EmptyResult_case {
		t.Fatalf("start resp = %v", r.WhichResult())
	}

	// PreTurn
	r = router.handle(ctx, proto.CallHookRequest_builder{
		RequestId: googleproto.String("2"),
		Type:      proto.LifecycleHook_LIFECYCLE_HOOK_PRE_TURN.Enum(),
		PreTurnArgs: proto.PreTurnArgs_builder{
			UserInput: proto.UserInput_builder{
				Parts: []*proto.UserInput_Part{proto.UserInput_Part_builder{Text: googleproto.String("hi")}.Build()},
			}.Build(),
		}.Build(),
	}.Build())
	if r.GetPreTurnResult().GetDecision() != proto.PreTurnResult_ALLOW {
		t.Fatalf("pre_turn resp = %v", r.GetPreTurnResult())
	}

	// PreTool with ModifiedArgs
	r = router.handle(ctx, proto.CallHookRequest_builder{
		RequestId: googleproto.String("3"),
		Type:      proto.LifecycleHook_LIFECYCLE_HOOK_PRE_TOOL.Enum(),
		PreToolArgs: proto.PreToolArgs_builder{
			ToolName:      googleproto.String("my_tool"),
			ArgumentsJson: googleproto.String(`{"file_path":"file:///a/b"}`),
		}.Build(),
	}.Build())
	if r.GetPreToolResult().GetDecision() != proto.PreToolResult_ALLOW || len(r.GetPreToolResult().GetModifiedArgs().GetFields()) != 1 {
		t.Fatalf("pre_tool resp = %+v", r.GetPreToolResult())
	}

	// PostTool
	r = router.handle(ctx, proto.CallHookRequest_builder{
		RequestId:    googleproto.String("4"),
		Type:         proto.LifecycleHook_LIFECYCLE_HOOK_POST_TOOL.Enum(),
		PostToolArgs: proto.PostToolArgs_builder{ToolName: googleproto.String("my_tool"), Result: googleproto.String(`{"ok":true}`)}.Build(),
	}.Build())
	if r.WhichResult() != proto.CallHookResponse_EmptyResult_case {
		t.Fatalf("post_tool resp = %v", r.WhichResult())
	}

	// OnToolError
	r = router.handle(ctx, proto.CallHookRequest_builder{
		RequestId:       googleproto.String("5"),
		Type:            proto.LifecycleHook_LIFECYCLE_HOOK_ON_TOOL_ERROR.Enum(),
		OnToolErrorArgs: proto.OnToolErrorArgs_builder{ErrorMessage: googleproto.String("oops")}.Build(),
	}.Build())
	if r.GetOnToolErrorResult().GetCustomErrorMessage() != "recovered" {
		t.Fatalf("on_tool_error resp = %+v", r.GetOnToolErrorResult())
	}

	// OnCompaction
	r = router.handle(ctx, proto.CallHookRequest_builder{
		RequestId:        googleproto.String("6"),
		Type:             proto.LifecycleHook_LIFECYCLE_HOOK_ON_COMPACTION.Enum(),
		OnCompactionArgs: proto.OnCompactionArgs_builder{Summary: googleproto.String("sum")}.Build(),
	}.Build())
	if r.WhichResult() != proto.CallHookResponse_EmptyResult_case {
		t.Fatalf("compaction resp = %v", r.WhichResult())
	}

	// Stop -> CONTINUE
	r = router.handle(ctx, proto.CallHookRequest_builder{
		RequestId: googleproto.String("7"),
		Type:      proto.LifecycleHook_LIFECYCLE_HOOK_STOP.Enum(),
		StopArgs:  proto.StopArgs_builder{ResponseText: googleproto.String("done")}.Build(),
	}.Build())
	if r.GetStopResult().GetDecision() != proto.StopResult_CONTINUE || r.GetStopResult().GetReason() != "keep going" {
		t.Fatalf("stop resp = %+v", r.GetStopResult())
	}

	// PostTurn (reads turn context set in PreTurn)
	r = router.handle(ctx, proto.CallHookRequest_builder{
		RequestId:    googleproto.String("8"),
		Type:         proto.LifecycleHook_LIFECYCLE_HOOK_POST_TURN.Enum(),
		PostTurnArgs: proto.PostTurnArgs_builder{ResponseText: googleproto.String("bye")}.Build(),
	}.Build())
	if r.WhichResult() != proto.CallHookResponse_EmptyResult_case {
		t.Fatalf("post_turn resp = %v", r.WhichResult())
	}

	// SessionEnd
	r = router.handle(ctx, proto.CallHookRequest_builder{
		RequestId: googleproto.String("9"),
		Type:      proto.LifecycleHook_LIFECYCLE_HOOK_ON_SESSION_END.Enum(),
	}.Build())
	if r.WhichResult() != proto.CallHookResponse_EmptyResult_case {
		t.Fatalf("end resp = %v", r.WhichResult())
	}

	want := "start,pre_turn:hi,pre_tool:my_tool,post_tool:my_tool,err:oops,compact:sum,stop:done,post_turn:bye:v,end"
	if got := strings.Join(seen, ","); got != want {
		t.Errorf("seen = %q, want %q", got, want)
	}
}

func TestHookRouterPanicRecovery(t *testing.T) {
	hr, _ := BuildHookRunner([]any{
		PreTurnHook(DecideFunc[ContentPrimitive](func(context.Context, *HookContext, ContentPrimitive) (HookResult, error) {
			panic("kaboom")
		})),
	})
	router := newHookRouter(hr)
	r := router.handle(context.Background(), proto.CallHookRequest_builder{
		RequestId: googleproto.String("p1"),
		Type:      proto.LifecycleHook_LIFECYCLE_HOOK_PRE_TURN.Enum(),
	}.Build())
	if !strings.Contains(r.GetErrorMessage(), "kaboom") {
		t.Errorf("expected panic error message, got %q", r.GetErrorMessage())
	}
}

func TestP1ConfigFieldsAndIsolation(t *testing.T) {
	s1 := NewLocalConnectionStrategy(AgentConfig{
		Model:                   "gemini-4-hydrogen",
		ThinkingLevel:           ThinkingLevelLow,
		APIKey:                  "key-1",
		BaseURL:                 "https://example.invalid/1",
		Workspaces:              []string{"/tmp/w1"},
		ConversationID:          "conv-1",
		SessionContinuationMode: SessionContinuationModeResume,
		SaveDir:                 "/tmp/save1",
		AppDataDir:              "/tmp/app1",
		Env:                     map[string]string{"FOO": "1"},
	})
	s2 := NewLocalConnectionStrategy(AgentConfig{
		Model:         "gemini-4-hydrogen",
		ThinkingLevel: ThinkingLevelExtraHigh,
		APIKey:        "key-2",
		Vertex:        true,
		Project:       "proj-2",
		Location:      "us-central1",
		Workspaces:    []string{"/tmp/w2"},
	})
	if s1.configErr != nil || s2.configErr != nil {
		t.Fatalf("unexpected configErr: %v / %v", s1.configErr, s2.configErr)
	}

	m1 := s1.buildModels()
	m2 := s2.buildModels()
	if m1[0].GetGeminiApiEndpoint().GetApiKey() != "key-1" ||
		m1[0].GetGeminiApiEndpoint().GetBaseUrl() != "https://example.invalid/1" ||
		m1[0].GetGeminiApiEndpoint().GetOptions().GetThinkingLevel() != "low" {
		t.Errorf("s1 model wrong: %+v", m1[0])
	}
	if m2[0].WhichEndpoint() != proto.ModelConfig_VertexEndpoint_case ||
		m2[0].GetVertexEndpoint().GetProject() != "proj-2" ||
		m2[0].GetVertexEndpoint().GetLocation() != "us-central1" ||
		m2[0].GetVertexEndpoint().GetOptions().GetThinkingLevel() != "xhigh" {
		t.Errorf("s2 vertex model wrong: %+v", m2[0])
	}
	if toProtoSessionContinuationMode(s1.sessionContinuationMode) != proto.HarnessConfig_RESUME {
		t.Error("session continuation mode mapping wrong")
	}

	bad := NewLocalConnectionStrategy(AgentConfig{AppDataDir: "relative/path"})
	if bad.configErr == nil {
		t.Error("relative AppDataDir must fail validation")
	}
}
