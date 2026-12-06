// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0

package antigravity

import (
	"errors"
	"testing"

	"github.com/qtopie/antigravity-sdk-go/proto"
	googleproto "google.golang.org/protobuf/proto"
)

func TestActiveTools(t *testing.T) {
	def := CapabilitiesConfig{}.ActiveTools()
	for _, want := range []BuiltinTool{BuiltinToolViewFile, BuiltinToolRunCommand, BuiltinToolFinish, BuiltinToolSearchWeb} {
		if !def[want] {
			t.Errorf("default set missing %s", want)
		}
	}
	for _, not := range []BuiltinTool{BuiltinToolAskQuestion, BuiltinToolListDir, BuiltinToolSearchDir, BuiltinToolFindFile} {
		if def[not] {
			t.Errorf("default set must not include %s", not)
		}
	}

	dis := CapabilitiesConfig{DisabledTools: []BuiltinTool{BuiltinToolRunCommand}}.ActiveTools()
	if dis[BuiltinToolRunCommand] || !dis[BuiltinToolEditFile] {
		t.Errorf("DisabledTools must subtract from defaults only: %v", dis)
	}

	// EnabledTools wins over DisabledTools and may opt in to deprecated tools.
	en := CapabilitiesConfig{
		EnabledTools:  []BuiltinTool{BuiltinToolListDir},
		DisabledTools: []BuiltinTool{BuiltinToolListDir},
	}.ActiveTools()
	if !en[BuiltinToolListDir] || len(en) != 1 {
		t.Errorf("EnabledTools must be exact: %v", en)
	}

	// An explicit empty (non-nil) EnabledTools disables everything.
	if got := (CapabilitiesConfig{EnabledTools: []BuiltinTool{}}).ActiveTools(); len(got) != 0 {
		t.Errorf("empty EnabledTools should disable all, got %v", got)
	}
}

func TestBuildHarnessSideTools(t *testing.T) {
	depth, timeout := 3, 1.5
	st := buildHarnessSideTools(CapabilitiesConfig{
		EnableSubagents:  true,
		DisabledTools:    []BuiltinTool{BuiltinToolRunCommand},
		MaxSubagentDepth: &depth,
		AllowedSubagents: []string{"a"},
		RunCommand:       &RunCommandConfig{TimeoutSeconds: &timeout, EnableSandbox: true},
	})
	if st.GetRunCommand().GetEnabled() {
		t.Error("run_command should be disabled")
	}
	if !st.GetViewFile().GetEnabled() || !st.GetFileEdit().GetEnabled() {
		t.Error("file tools should be enabled by default")
	}
	if st.GetListDir().GetEnabled() || st.GetFind().GetEnabled() || st.GetUserQuestions().GetEnabled() {
		t.Error("deprecated tools and ask_question are off by default")
	}
	if !st.GetSubagents().GetEnabled() || st.GetSubagents().GetMaxNestingDepth() != 3 || len(st.GetSubagents().GetAllowedSubagents()) != 1 {
		t.Errorf("subagents config wrong: %v", st.GetSubagents())
	}
	if got := st.GetRunCommand().GetMaxTimeoutMs(); got != 1500 {
		t.Errorf("timeout ms = %d, want 1500", got)
	}
	if !st.GetRunCommand().GetEnableSandbox() {
		t.Error("sandbox flag lost")
	}
	// manage_task follows schedule even when run_command is off.
	if !st.GetManageTask().GetEnabled() {
		t.Error("manage_task should stay on while schedule is enabled")
	}

	// Subagents requires both the capability flag and the tool.
	off := buildHarnessSideTools(CapabilitiesConfig{})
	if off.GetSubagents().GetEnabled() || off.GetRunWorkflow().GetEnabled() {
		t.Error("subagents/workflow must be off unless EnableSubagents")
	}
}

func TestPolicyConfigSerialization(t *testing.T) {
	handler := func(ToolCall, string) (bool, error) { return true, nil }
	cfg, dyn := toProtoPolicyConfig([]Policy{
		Deny("run_command", WithName("d"), WithReason("no shell")),
		AskUser("srv/tool", handler),
		Allow("view_file", WithWhen(func(ToolCall) bool { return true })),
		Allow("*"),
	})
	rules := cfg.GetRules()
	if len(rules) != 4 {
		t.Fatalf("rules = %d", len(rules))
	}
	if rules[0].GetIsDynamic() || rules[0].GetDenyReason() != "no shell" || rules[0].GetDecision() != proto.PolicyDecision_POLICY_DECISION_DENY {
		t.Errorf("static deny wrong: %v", rules[0])
	}
	if !rules[1].GetIsDynamic() || rules[1].GetTool() != "tool" || rules[1].GetServerName() != "srv" || rules[1].GetRuleId() != "rule_1" {
		t.Errorf("ask rule wrong: %v", rules[1])
	}
	if !rules[2].GetIsDynamic() || rules[2].GetRuleId() != "rule_2" {
		t.Errorf("predicate rule must be dynamic: %v", rules[2])
	}
	if rules[3].GetName() != "*" || rules[3].GetTool() != "*" {
		t.Errorf("wildcard/name defaulting wrong: %v", rules[3])
	}
	if len(dyn) != 2 {
		t.Errorf("dynamic map = %v", dyn)
	}
	if cfg.GetWorkspaceContainment() != proto.PolicyConfig_WORKSPACE_CONTAINMENT_UNSPECIFIED {
		t.Error("containment must stay unspecified without allow_all")
	}
}

func TestAllowAllLiftsWorkspaceContainmentUnlessWorkspaceOnly(t *testing.T) {
	cfg, _ := toProtoPolicyConfig([]Policy{AllowAll()})
	if cfg.GetWorkspaceContainment() != proto.PolicyConfig_WORKSPACE_CONTAINMENT_DISABLED {
		t.Error("allow_all should disable containment")
	}
	both := append(WorkspaceOnly(), AllowAll())
	cfg, dyn := toProtoPolicyConfig(both)
	if cfg.GetWorkspaceContainment() != proto.PolicyConfig_WORKSPACE_CONTAINMENT_UNSPECIFIED {
		t.Error("workspace_only must keep containment")
	}
	if len(dyn) != 0 {
		t.Error("workspace_only/allow_all rules are static")
	}
	// A conditional allow-all is not an allow_all.
	cfg, _ = toProtoPolicyConfig([]Policy{Allow("*", WithName("allow_all"), WithWhen(func(ToolCall) bool { return true }))})
	if cfg.GetWorkspaceContainment() != proto.PolicyConfig_WORKSPACE_CONTAINMENT_UNSPECIFIED {
		t.Error("conditional allow_all must not lift containment")
	}
}

func TestEvaluateDynamicPolicy(t *testing.T) {
	const (
		allow   = proto.PolicyEvaluationOutcome_POLICY_EVALUATION_OUTCOME_ALLOW
		deny    = proto.PolicyEvaluationOutcome_POLICY_EVALUATION_OUTCOME_DENY
		noMatch = proto.PolicyEvaluationOutcome_POLICY_EVALUATION_OUTCOME_NO_MATCH
	)
	call := ToolCall{Name: "run_command", Args: map[string]any{"CommandLine": "rm -rf /"}}
	yes := func(ToolCall, string) (bool, error) { return true, nil }
	no := func(ToolCall, string) (bool, error) { return false, nil }
	boom := func(ToolCall, string) (bool, error) { return false, errors.New("boom") }
	dyn := map[string]Policy{
		"ask_yes":   AskUser("run_command", yes),
		"ask_no":    AskUser("run_command", no, WithName("n")),
		"ask_boom":  AskUser("run_command", boom),
		"ask_none":  {Tool: "run_command", Decision: DecisionAskUser, Name: "x"},
		"when_miss": Deny("run_command", WithWhen(func(c ToolCall) bool { return false })),
		"when_hit":  Deny("run_command", WithWhen(func(c ToolCall) bool { return c.Args["CommandLine"] == "rm -rf /" }), WithReason("danger")),
		"approve":   Allow("run_command", WithWhen(func(ToolCall) bool { return true })),
	}
	cases := []struct {
		id, reason string
		want       proto.PolicyEvaluationOutcome
		wantMsg    string
	}{
		{"ask_yes", "", allow, ""},
		{"ask_no", "", deny, "Denied by user (n)."},
		{"ask_no", "harness says", deny, "harness says"},
		{"ask_boom", "", deny, "Policy evaluation error: boom"},
		{"ask_none", "", deny, "Policy 'x' requires ask_user handler, but none was provided."},
		{"when_miss", "", noMatch, ""},
		{"when_hit", "", deny, "Denied by policy 'run_command'."},
		{"approve", "", allow, ""},
		{"missing", "", deny, "Unknown rule_id: missing"},
	}
	for _, tc := range cases {
		got, msg := evaluateDynamicPolicy(dyn, tc.id, tc.reason, call)
		if got != tc.want || msg != tc.wantMsg {
			t.Errorf("%s/%q: got (%v, %q), want (%v, %q)", tc.id, tc.reason, got, msg, tc.want, tc.wantMsg)
		}
	}
}

func TestFlattenPolicies(t *testing.T) {
	ps, err := FlattenPolicies([]any{Allow("a"), ConfirmRunCommand(nil), &Policy{Tool: "b"}})
	if err != nil || len(ps) != 4 {
		t.Fatalf("got %d, %v", len(ps), err)
	}
	if _, err := FlattenPolicies([]any{"nope"}); err == nil {
		t.Error("non-policy values must be rejected")
	}
}

func TestDefaultPoliciesDenyRunCommand(t *testing.T) {
	s := NewLocalConnectionStrategy(AgentConfig{})
	if len(s.policies) != 2 || s.policies[0].Decision != DecisionDeny || s.policies[0].Tool != "run_command" {
		t.Errorf("nil Policies should default to ConfirmRunCommand: %+v", s.policies)
	}
	s = NewLocalConnectionStrategy(AgentConfig{Policies: []any{}})
	if len(s.policies) != 0 {
		t.Error("explicit empty Policies must disable policy rules")
	}
	s = NewLocalConnectionStrategy(AgentConfig{Policies: []any{42}})
	if s.configErr == nil {
		t.Error("invalid policy type must surface as configErr")
	}
}

func TestNormalizeWirePath(t *testing.T) {
	cases := map[string]string{
		"file:///a/b/../c":     "/a/c",
		"file:///a%20b/c":      "/a b/c",
		"/x/./y//z":            "/x/y/z",
		"cns://el-d/home/u/f":  "/cns/el-d/home/u/f",
		"cns://el-d/":          "/cns/el-d",
		"https://example.com/": "https://example.com/",
		"":                     "",
	}
	for in, want := range cases {
		if got := normalizeWirePath(in); got != want {
			t.Errorf("normalizeWirePath(%q) = %q, want %q", in, got, want)
		}
	}
}

func step(b proto.StepUpdate_builder) *proto.StepUpdate { return b.Build() }

func TestMapStepToolCall(t *testing.T) {
	s := mapProtoStepToSDK(step(proto.StepUpdate_builder{
		TrajectoryId: googleproto.String("tr"),
		StepIndex:    googleproto.Uint32(4),
		State:        proto.StepUpdate_STATE_DONE.Enum(),
		Source:       proto.StepUpdate_SOURCE_MODEL.Enum(),
		Target:       proto.StepUpdate_TARGET_ENVIRONMENT.Enum(),
		ViewFile: proto.ActionViewFile_builder{
			FilePath:  googleproto.String("file:///w/../w/main.go"),
			StartLine: googleproto.Uint32(3),
		}.Build(),
	}))
	if s.ID != "tr:4" || s.Type != StepTypeToolCall || len(s.ToolCalls) != 1 {
		t.Fatalf("bad step: %+v", s)
	}
	tc := s.ToolCalls[0]
	if tc.Name != "view_file" || tc.Args["file_path"] != "/w/main.go" || tc.CanonicalPath == nil || *tc.CanonicalPath != "/w/main.go" {
		t.Errorf("tool call wrong: %+v", tc)
	}
	if tc.Args["start_line"] != float64(3) {
		t.Errorf("start_line = %v", tc.Args["start_line"])
	}
	if tc.ID == nil || *tc.ID != "tr:4" || tc.StepID != "tr:4" {
		t.Errorf("ids wrong: %+v", tc)
	}
	if s.IsCompleteResponse == nil || *s.IsCompleteResponse {
		t.Error("a tool step is not a complete response")
	}
}

func TestMapStepKinds(t *testing.T) {
	// MCP call carries its server name and JSON args.
	s := mapProtoStepToSDK(step(proto.StepUpdate_builder{
		McpTool: proto.ActionMcpTool_builder{
			ServerName: googleproto.String("srv"), ToolName: googleproto.String("t"),
			ArgumentsJson: googleproto.String(`{"q":"x"}`),
		}.Build(),
	}))
	if len(s.ToolCalls) != 1 || s.ToolCalls[0].Name != "t" || *s.ToolCalls[0].ServerName != "srv" || s.ToolCalls[0].Args["q"] != "x" {
		t.Errorf("mcp: %+v", s.ToolCalls)
	}

	// Custom tool keeps the harness-provided id.
	s = mapProtoStepToSDK(step(proto.StepUpdate_builder{
		CustomTool: proto.ActionCustomTool_builder{ToolCall: proto.ToolCall_builder{
			Id: googleproto.String("c1"), Name: googleproto.String("mine"), ArgumentsJson: googleproto.String("not json"),
		}.Build()}.Build(),
	}))
	if len(s.ToolCalls) != 1 || *s.ToolCalls[0].ID != "c1" || len(s.ToolCalls[0].Args) != 0 {
		t.Errorf("custom: %+v", s.ToolCalls)
	}

	// finish: type FINISH, structured output decoded, still a tool call.
	s = mapProtoStepToSDK(step(proto.StepUpdate_builder{
		Finish: proto.ActionFinish_builder{OutputString: googleproto.String(`{"ok":true}`)}.Build(),
	}))
	if s.Type != StepTypeFinish || s.StructuredOutput.(map[string]any)["ok"] != true {
		t.Errorf("finish: %+v", s)
	}
	// Invalid structured output is ignored, not fatal.
	s = mapProtoStepToSDK(step(proto.StepUpdate_builder{
		Finish: proto.ActionFinish_builder{OutputString: googleproto.String(`{bad`)}.Build(),
	}))
	if s.Type != StepTypeFinish || s.StructuredOutput != nil {
		t.Errorf("bad finish: %+v", s)
	}

	// compaction is not a tool call.
	s = mapProtoStepToSDK(step(proto.StepUpdate_builder{Compaction: &proto.ActionCompaction{}}))
	if s.Type != StepTypeCompaction || len(s.ToolCalls) != 0 {
		t.Errorf("compaction: %+v", s)
	}

	// workflow keeps only request-side args.
	s = mapProtoStepToSDK(step(proto.StepUpdate_builder{
		RunWorkflow: proto.ActionRunWorkflow_builder{
			ScriptPath: googleproto.String("file:///s/x.py"), Output: googleproto.String("progress"),
		}.Build(),
	}))
	a := s.ToolCalls[0].Args
	if _, has := a["output"]; has || a["script_path"] != "/s/x.py" {
		t.Errorf("workflow args: %v", a)
	}

	// Final model text is the complete response; same text while ACTIVE is not.
	done := mapProtoStepToSDK(step(proto.StepUpdate_builder{
		Text: googleproto.String("hi"), State: proto.StepUpdate_STATE_DONE.Enum(),
		Source: proto.StepUpdate_SOURCE_MODEL.Enum(), Target: proto.StepUpdate_TARGET_USER.Enum(),
	}))
	active := mapProtoStepToSDK(step(proto.StepUpdate_builder{
		Text: googleproto.String("hi"), State: proto.StepUpdate_STATE_ACTIVE.Enum(),
		Source: proto.StepUpdate_SOURCE_MODEL.Enum(), Target: proto.StepUpdate_TARGET_USER.Enum(),
	}))
	if done.Type != StepTypeTextResponse || !*done.IsCompleteResponse || *active.IsCompleteResponse {
		t.Errorf("complete flag wrong: done=%v active=%v", *done.IsCompleteResponse, *active.IsCompleteResponse)
	}

	// Error details come from ActionError when present.
	s = mapProtoStepToSDK(step(proto.StepUpdate_builder{
		State: proto.StepUpdate_STATE_ERROR.Enum(),
		Error: proto.ActionError_builder{ErrorMessage: googleproto.String("bad"), HttpCode: googleproto.Uint32(429)}.Build(),
	}))
	if s.Error != "bad" || s.HTTPCode != 429 || s.Status != StepStatusError {
		t.Errorf("error: %+v", s)
	}

	// Thinking-only step and empty step.
	if s = mapProtoStepToSDK(step(proto.StepUpdate_builder{Thinking: googleproto.String("hm")})); s.Type != StepTypeThinking {
		t.Errorf("thinking: %v", s.Type)
	}
	if s = mapProtoStepToSDK(&proto.StepUpdate{}); s.Type != StepTypeUnknown || s.ID != "0" || s.Status != StepStatusUnknown {
		t.Errorf("empty: %+v", s)
	}
}
