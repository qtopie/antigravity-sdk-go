package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func testSpec(name string, mut func(*AgentSpec)) AgentSpec {
	s := AgentSpec{
		Name: name, Description: "d", Sandbox: SandboxReadonly, Tools: []string{"cosmos.agent_list"},
		MaxTurns: 20, TimeoutSeconds: 30, Instructions: "be useful",
	}
	if mut != nil {
		mut(&s)
	}
	return s
}

func newTestManager(t *testing.T, r *mockRunner, b ToolBridge, cfg ManagerConfig, specs ...AgentSpec) *Manager {
	t.Helper()
	m := NewManager(r, b, cfg)
	set := map[string]AgentSpec{}
	for _, s := range specs {
		set[s.Name] = s
	}
	m.SetAgents(set)
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	return m
}

// SPEC-AGENTS-PLUGIN-008: normal run returns immediately and exposes incremental steps.
func TestManager_RunCompletesWithIncrementalSteps(t *testing.T) {
	r := &mockRunner{script: []Event{{Kind: EventThought, Content: "hmm"}, {Kind: EventText, Content: "answer"}}}
	m := newTestManager(t, r, &mockBridge{}, ManagerConfig{}, testSpec("reviewer", nil))

	res, err := m.Run(context.Background(), RunRequest{Agent: "reviewer", Prompt: "go"})
	if err != nil || res.TaskID == "" {
		t.Fatalf("run failed: %v %+v", err, res)
	}
	st, ok := waitState(m, res.TaskID, StateCompleted, 2*time.Second)
	if !ok {
		t.Fatalf("expected COMPLETED, got %+v", st)
	}
	if st.Result != "answer" || len(st.Steps) != 2 {
		t.Fatalf("unexpected result/steps: %+v", st)
	}
	inc, _ := m.Status(res.TaskID, st.Steps[0].Seq)
	if len(inc.Steps) != 1 || inc.Steps[0].Content != "answer" || inc.NextSeq != st.NextSeq {
		t.Fatalf("since_seq must return only newer steps, got %+v", inc)
	}
}

func TestManager_RunValidation(t *testing.T) {
	m := newTestManager(t, &mockRunner{}, &mockBridge{}, ManagerConfig{},
		testSpec("a", nil), testSpec("scoped", func(s *AgentSpec) { s.Workspace = "/work/proj" }))
	cases := []struct {
		name string
		req  RunRequest
		want string
	}{
		{"unknown agent", RunRequest{Agent: "nope", Prompt: "x"}, "unknown agent"},
		{"empty prompt", RunRequest{Agent: "a", Prompt: "  "}, "prompt"},
		{"workspace without declared scope", RunRequest{Agent: "a", Prompt: "x", Workspace: "/tmp"}, "workspace"},
		{"workspace escapes scope", RunRequest{Agent: "scoped", Prompt: "x", Workspace: "/work/proj/../other"}, "workspace"},
		{"workspace prefix trick", RunRequest{Agent: "scoped", Prompt: "x", Workspace: "/work/project2"}, "workspace"},
	}
	for _, c := range cases {
		if _, err := m.Run(context.Background(), c.req); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: expected error containing %q, got %v", c.name, c.want, err)
		}
	}
	if _, err := m.Run(context.Background(), RunRequest{Agent: "scoped", Prompt: "x", Workspace: "/work/proj/sub"}); err != nil {
		t.Errorf("workspace inside scope must be accepted: %v", err)
	}
}

func TestManager_CancelClosesSessionExactlyOnce(t *testing.T) {
	r := &mockRunner{block: true, script: []Event{{Kind: EventText, Content: "working"}}}
	m := newTestManager(t, r, &mockBridge{}, ManagerConfig{}, testSpec("a", nil))
	res, _ := m.Run(context.Background(), RunRequest{Agent: "a", Prompt: "x"})
	if _, ok := waitState(m, res.TaskID, StateRunning, 2*time.Second); !ok {
		t.Fatal("expected RUNNING")
	}
	if _, err := m.Cancel(res.TaskID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if _, ok := waitState(m, res.TaskID, StateCanceled, 2*time.Second); !ok {
		t.Fatal("expected CANCELED")
	}
	time.Sleep(20 * time.Millisecond)
	if n := r.session(0).closed.Load(); n != 1 {
		t.Fatalf("Session.Close must be called exactly once, got %d", n)
	}
	if _, err := m.Cancel(res.TaskID); err != nil {
		t.Fatalf("cancel on terminal task must be idempotent: %v", err)
	}
	if _, err := m.Cancel("missing"); err == nil {
		t.Fatal("cancel of unknown task must fail")
	}
}

func TestManager_TimeoutMarksTimedOutAndCloses(t *testing.T) {
	r := &mockRunner{block: true}
	m := newTestManager(t, r, &mockBridge{}, ManagerConfig{}, testSpec("slow", func(s *AgentSpec) { s.TimeoutSeconds = 1 }))
	res, _ := m.Run(context.Background(), RunRequest{Agent: "slow", Prompt: "x"})
	if st, ok := waitState(m, res.TaskID, StateTimedOut, 3*time.Second); !ok {
		t.Fatalf("expected TIMED_OUT, got %+v", st)
	}
	time.Sleep(20 * time.Millisecond)
	if n := r.session(0).closed.Load(); n != 1 {
		t.Fatalf("Close must run once on timeout, got %d", n)
	}
}

func TestManager_ConcurrencyLimitRejectsInsteadOfQueueing(t *testing.T) {
	r := &mockRunner{block: true}
	m := newTestManager(t, r, &mockBridge{}, ManagerConfig{MaxConcurrent: 1}, testSpec("a", nil))
	first, err := m.Run(context.Background(), RunRequest{Agent: "a", Prompt: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Run(context.Background(), RunRequest{Agent: "a", Prompt: "y"}); err == nil || !strings.Contains(err.Error(), "concurrent") {
		t.Fatalf("expected concurrency error, got %v", err)
	}
	_, _ = m.Cancel(first.TaskID)
	waitState(m, first.TaskID, StateCanceled, 2*time.Second)
	if _, err := m.Run(context.Background(), RunRequest{Agent: "a", Prompt: "z"}); err != nil {
		t.Fatalf("slot must be released after cancel: %v", err)
	}
}

func TestManager_ApprovalGateBlocksStartUntilApproved(t *testing.T) {
	r := &mockRunner{script: []Event{{Kind: EventText, Content: "ok"}}}
	m := newTestManager(t, r, &mockBridge{}, ManagerConfig{}, testSpec("risky", func(s *AgentSpec) { s.RequiresApproval = true }))

	res, err := m.Run(context.Background(), RunRequest{Agent: "risky", Prompt: "x"})
	if err != nil || res.State != StateAwaitingApproval {
		t.Fatalf("expected AWAITING_APPROVAL, got %+v err=%v", res, err)
	}
	time.Sleep(30 * time.Millisecond)
	if r.startCount() != 0 {
		t.Fatal("runner must not start before approval")
	}
	if _, err := m.Approve(res.TaskID, true, ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, ok := waitState(m, res.TaskID, StateCompleted, 2*time.Second); !ok {
		t.Fatal("expected COMPLETED after approval")
	}
	if _, err := m.Approve(res.TaskID, true, ""); err == nil {
		t.Fatal("approving a non-awaiting task must fail")
	}

	rej, _ := m.Run(context.Background(), RunRequest{Agent: "risky", Prompt: "y"})
	st, err := m.Approve(rej.TaskID, false, "too risky")
	if err != nil || st != StateCanceled {
		t.Fatalf("rejection must cancel, got %v %v", st, err)
	}
	if r.startCount() != 1 {
		t.Fatalf("rejected task must never start, starts=%d", r.startCount())
	}
}

// SPEC-AGENTS-PLUGIN-009: allowlist is enforced before the host bridge is touched.
func TestManager_ToolAllowlistEnforcedBeforeBridge(t *testing.T) {
	inner := &mockBridge{}
	var results []string
	r := &mockRunner{script: []Event{{Kind: EventText, Content: "done"}}}
	r.onStart = func(_ AgentSpec, _ string, tools ToolBridge) {
		_, err := tools.Call(context.Background(), "cosmos.iot_control_device", nil)
		if err == nil {
			results = append(results, "denied-call-succeeded")
		}
		out, err := tools.Call(context.Background(), "cosmos.agent_list", nil)
		if err != nil || out != "bridge-ok" {
			results = append(results, "allowed-call-failed")
		}
	}
	m := newTestManager(t, r, inner, ManagerConfig{}, testSpec("a", nil))
	res, _ := m.Run(context.Background(), RunRequest{Agent: "a", Prompt: "x"})
	waitState(m, res.TaskID, StateCompleted, 2*time.Second)
	if len(results) != 0 {
		t.Fatalf("allowlist violated: %v", results)
	}
	if inner.callCount() != 1 || inner.calls[0] != "cosmos.agent_list" {
		t.Fatalf("only the allowed tool may reach the bridge, got %v", inner.calls)
	}
}

func TestManager_BridgeDenialIsToolErrorNotSessionFailure(t *testing.T) {
	inner := &mockBridge{err: errBoom}
	var callErr error
	r := &mockRunner{script: []Event{{Kind: EventText, Content: "recovered"}}}
	r.onStart = func(_ AgentSpec, _ string, tools ToolBridge) {
		_, callErr = tools.Call(context.Background(), "cosmos.agent_list", nil)
	}
	m := newTestManager(t, r, inner, ManagerConfig{}, testSpec("a", nil))
	res, _ := m.Run(context.Background(), RunRequest{Agent: "a", Prompt: "x"})
	if _, ok := waitState(m, res.TaskID, StateCompleted, 2*time.Second); !ok {
		t.Fatal("a denied host tool must not fail the whole session")
	}
	if callErr == nil {
		t.Fatal("agent must receive the denial as an error")
	}
}

func TestManager_FailureStatesAndSecretRedaction(t *testing.T) {
	const key = "AIzaSECRETKEY123"
	r := &mockRunner{startErr: errBoom}
	r.startErr = &keyErr{key}
	m := newTestManager(t, r, &mockBridge{}, ManagerConfig{Secrets: []string{key}}, testSpec("a", nil))
	res, _ := m.Run(context.Background(), RunRequest{Agent: "a", Prompt: "x"})
	st, ok := waitState(m, res.TaskID, StateFailed, 2*time.Second)
	if !ok {
		t.Fatalf("expected FAILED, got %+v", st)
	}
	if strings.Contains(st.Error, key) || !strings.Contains(st.Error, "***") {
		t.Fatalf("API key must be redacted in errors, got %q", st.Error)
	}

	r2 := &mockRunner{script: []Event{{Kind: EventError, Content: "model exploded " + key}}}
	m2 := newTestManager(t, r2, &mockBridge{}, ManagerConfig{Secrets: []string{key}}, testSpec("a", nil))
	res2, _ := m2.Run(context.Background(), RunRequest{Agent: "a", Prompt: "x"})
	st2, ok := waitState(m2, res2.TaskID, StateFailed, 2*time.Second)
	if !ok || strings.Contains(st2.Error, key) {
		t.Fatalf("error events must fail the task with redaction, got %+v", st2)
	}
	for _, s := range st2.Steps {
		if strings.Contains(s.Content, key) {
			t.Fatalf("steps must be redacted too: %+v", s)
		}
	}
}

type keyErr struct{ key string }

func (e *keyErr) Error() string { return "dial failed with key " + e.key }

func TestManager_MaxTurnsExceededFailsTask(t *testing.T) {
	var script []Event
	for i := 0; i < 5; i++ {
		script = append(script, Event{Kind: EventToolCall, Tool: "cosmos.agent_list"})
	}
	r := &mockRunner{script: script, block: true}
	m := newTestManager(t, r, &mockBridge{}, ManagerConfig{}, testSpec("a", func(s *AgentSpec) { s.MaxTurns = 3 }))
	res, _ := m.Run(context.Background(), RunRequest{Agent: "a", Prompt: "x"})
	st, ok := waitState(m, res.TaskID, StateFailed, 2*time.Second)
	if !ok || !strings.Contains(st.Error, "max_turns") {
		t.Fatalf("expected FAILED with max_turns, got %+v", st)
	}
	time.Sleep(20 * time.Millisecond)
	if r.session(0).closed.Load() != 1 {
		t.Fatal("session must be closed after max_turns")
	}
}

func TestManager_RetentionPurgesTerminalTasksOnly(t *testing.T) {
	now := time.Now()
	r := &mockRunner{script: []Event{{Kind: EventText, Content: "ok"}}}
	m := newTestManager(t, r, &mockBridge{}, ManagerConfig{RetentionMinutes: 1, Now: func() time.Time { return now }}, testSpec("a", nil))
	res, _ := m.Run(context.Background(), RunRequest{Agent: "a", Prompt: "x"})
	waitState(m, res.TaskID, StateCompleted, 2*time.Second)

	now = now.Add(30 * time.Second)
	if _, err := m.Status(res.TaskID, 0); err != nil {
		t.Fatalf("task must be retained within window: %v", err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := m.Status(res.TaskID, 0); err == nil {
		t.Fatal("terminal task must be purged after retention window")
	}
}

func TestManager_ShutdownCancelsActiveTasks(t *testing.T) {
	r := &mockRunner{block: true}
	m := NewManager(r, &mockBridge{}, ManagerConfig{})
	m.SetAgents(map[string]AgentSpec{"a": testSpec("a", nil)})
	res, _ := m.Run(context.Background(), RunRequest{Agent: "a", Prompt: "x"})
	waitState(m, res.TaskID, StateRunning, 2*time.Second)
	m.Shutdown(context.Background())
	if n := r.session(0).closed.Load(); n != 1 {
		t.Fatalf("Shutdown must close active sessions once, got %d", n)
	}
}

func TestManager_StepBufferIsBounded(t *testing.T) {
	var script []Event
	for i := 0; i < 20; i++ {
		script = append(script, Event{Kind: EventText, Content: "x"})
	}
	r := &mockRunner{script: script}
	m := newTestManager(t, r, &mockBridge{}, ManagerConfig{StepBuffer: 5}, testSpec("a", nil))
	res, _ := m.Run(context.Background(), RunRequest{Agent: "a", Prompt: "x"})
	st, ok := waitState(m, res.TaskID, StateCompleted, 2*time.Second)
	if !ok || len(st.Steps) != 5 || st.NextSeq != 20 {
		t.Fatalf("buffer must keep the newest 5 steps with monotonic seq, got len=%d next=%d", len(st.Steps), st.NextSeq)
	}
}
