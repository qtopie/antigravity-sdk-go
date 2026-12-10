package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type ctxAwareRunner struct {
	mu      sync.Mutex
	err     error
	callCtx func(ctx context.Context, tools ToolBridge)
}

func (r *ctxAwareRunner) Start(ctx context.Context, _ AgentSpec, _ string, tools ToolBridge) (Session, error) {
	r.mu.Lock()
	err := r.err
	fn := r.callCtx
	r.mu.Unlock()
	if fn != nil {
		fn(ctx, tools)
	}
	if err != nil {
		return nil, err
	}
	s := &mockSession{events: make(chan Event, 2), done: make(chan struct{})}
	s.events <- Event{Kind: EventText, Content: "ok"}
	s.closeEvents()
	return s, nil
}

type capturingTraceBridge struct {
	mu          sync.Mutex
	traceparent string
}

func (b *capturingTraceBridge) Call(ctx context.Context, _ string, _ map[string]any) (string, error) {
	b.mu.Lock()
	b.traceparent = TraceParentFrom(ctx)
	b.mu.Unlock()
	return `{"ok":true}`, nil
}

func waitTerminalStatus(t *testing.T, mgr *Manager, taskID string) StatusResult {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st, err := mgr.Status(taskID, 0)
		if err != nil {
			t.Fatalf("status(%s): %v", taskID, err)
		}
		if st.State.terminal() {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("task %s did not reach terminal state", taskID)
	return StatusResult{}
}

func TestManager_OTelSpanPropagation_SPEC_AGENTS_PLUGIN_005(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prev)
	})

	bridge := &capturingTraceBridge{}
	runner := &ctxAwareRunner{
		callCtx: func(ctx context.Context, tools ToolBridge) {
			_, _ = tools.Call(ctx, "cosmos.agent_list", nil)
		},
	}

	const secret = "AIzaSuperSecretKey12345"
	mgr := NewManager(runner, bridge, ManagerConfig{
		DefaultModel: "gemini-2.5-pro",
		Secrets:      []string{secret},
	})
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })

	mgr.SetAgents(map[string]AgentSpec{
		"reviewer": {
			Name:           "reviewer",
			Description:    "OTel test reviewer",
			Tools:          []string{"cosmos.agent_list"},
			MaxTurns:       5,
			TimeoutSeconds: 10,
		},
	})

	const incomingTP = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	res, err := mgr.Run(context.Background(), RunRequest{
		Agent:       "reviewer",
		Prompt:      "inspect",
		TraceParent: incomingTP,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	st := waitTerminalStatus(t, mgr, res.TaskID)
	if st.State != StateCompleted {
		t.Fatalf("expected COMPLETED, got %s (%s)", st.State, st.Error)
	}

	spans := rec.Ended()
	if len(spans) != 1 {
		t.Fatalf("expected 1 recorded span, got %d", len(spans))
	}
	sp := spans[0]
	if sp.Name() != "agents.run" {
		t.Fatalf("expected span name agents.run, got %q", sp.Name())
	}
	if sp.SpanContext().TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("unexpected trace ID %s", sp.SpanContext().TraceID().String())
	}
	if sp.Parent().SpanID().String() != "00f067aa0ba902b7" {
		t.Fatalf("unexpected parent span ID %s", sp.Parent().SpanID().String())
	}
	if sp.Status().Code != codes.Ok {
		t.Fatalf("expected Ok span status, got %+v", sp.Status())
	}

	attrs := make(map[attribute.Key]string, len(sp.Attributes()))
	for _, a := range sp.Attributes() {
		attrs[a.Key] = a.Value.AsString()
	}
	if attrs["agent.name"] != "reviewer" || attrs["agent.task_id"] != res.TaskID ||
		attrs["llm.model"] != "gemini-2.5-pro" || attrs["agent.state"] != "COMPLETED" {
		t.Fatalf("unexpected span attributes: %+v", attrs)
	}

	bridge.mu.Lock()
	outboundTP := bridge.traceparent
	bridge.mu.Unlock()
	wantChildTP := "00-4bf92f3577b34da6a3ce929d0e0e4736-" + sp.SpanContext().SpanID().String() + "-01"
	if outboundTP != wantChildTP {
		t.Fatalf("expected child traceparent %q at ToolBridge, got %q", wantChildTP, outboundTP)
	}

	// Failing task redacts API keys from span status description.
	runner.mu.Lock()
	runner.callCtx = nil
	runner.err = errors.New("upstream rejected key " + secret)
	runner.mu.Unlock()

	failRes, err := mgr.Run(context.Background(), RunRequest{
		Agent:  "reviewer",
		Prompt: "fail case",
	})
	if err != nil {
		t.Fatalf("fail Run setup failed: %v", err)
	}
	failSt := waitTerminalStatus(t, mgr, failRes.TaskID)
	if failSt.State != StateFailed {
		t.Fatalf("expected FAILED, got %s", failSt.State)
	}

	spans = rec.Ended()
	if len(spans) != 2 {
		t.Fatalf("expected 2 recorded spans, got %d", len(spans))
	}
	failSpan := spans[1]
	if failSpan.Status().Code != codes.Error {
		t.Fatalf("expected Error span status, got %+v", failSpan.Status())
	}
	if strings.Contains(failSpan.Status().Description, secret) || !strings.Contains(failSpan.Status().Description, "***") {
		t.Fatalf("expected redacted span error description, got %q", failSpan.Status().Description)
	}
}
