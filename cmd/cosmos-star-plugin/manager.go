package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// [SPEC-AGENTS-PLUGIN-002/004/005] Async task manager: state machine, bounded
// step buffer, concurrency cap, allowlist enforcement, cancellation and retention.

type TaskState string

const (
	StatePending          TaskState = "PENDING"
	StateAwaitingApproval TaskState = "AWAITING_APPROVAL"
	StateRunning          TaskState = "RUNNING"
	StateCompleted        TaskState = "COMPLETED"
	StateFailed           TaskState = "FAILED"
	StateCanceled         TaskState = "CANCELED"
	StateTimedOut         TaskState = "TIMED_OUT"
)

func (s TaskState) terminal() bool {
	switch s {
	case StateCompleted, StateFailed, StateCanceled, StateTimedOut:
		return true
	}
	return false
}

const (
	defaultMaxConcurrent = 2
	defaultRetentionMin  = 60
	defaultStepBuffer    = 500
)

type ManagerConfig struct {
	MaxConcurrent    int
	RetentionMinutes int
	StepBuffer       int
	DefaultModel     string
	Secrets          []string // redacted from every error/step
	Now              func() time.Time
}

type RunRequest struct {
	Agent          string
	Prompt         string
	Workspace      string
	TraceParent    string
	ResponseSchema string
	MaxModelCalls  int32
	MaxToolCalls   int32
	MaxTotalTokens int64
}

type RunResult struct {
	TaskID string    `json:"task_id"`
	State  TaskState `json:"state"`
}

type Step struct {
	Seq     int       `json:"seq"`
	Kind    EventKind `json:"kind"`
	Content string    `json:"content,omitempty"`
	Tool    string    `json:"tool,omitempty"`
	Time    time.Time `json:"time"`
}

type StatusResult struct {
	TaskID  string    `json:"task_id"`
	Agent   string    `json:"agent"`
	State   TaskState `json:"state"`
	Steps   []Step    `json:"steps"`
	NextSeq int       `json:"next_seq"`
	Result  string    `json:"result,omitempty"`
	Error   string    `json:"error,omitempty"`
}

type task struct {
	id, agent, prompt string
	spec              AgentSpec
	traceParent       string
	state             TaskState
	steps             []Step
	seq               int
	result            strings.Builder
	errMsg            string
	cancel            context.CancelFunc
	cancelRequested   bool
	finishedAt        time.Time
}

type Manager struct {
	runner AgentRunner
	bridge ToolBridge
	cfg    ManagerConfig

	root       context.Context
	rootCancel context.CancelFunc
	wg         sync.WaitGroup

	mu     sync.Mutex
	agents map[string]AgentSpec
	tasks  map[string]*task
	active int
}

func NewManager(runner AgentRunner, bridge ToolBridge, cfg ManagerConfig) *Manager {
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = defaultMaxConcurrent
	}
	if cfg.RetentionMinutes <= 0 {
		cfg.RetentionMinutes = defaultRetentionMin
	}
	if cfg.StepBuffer <= 0 {
		cfg.StepBuffer = defaultStepBuffer
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	root, cancel := context.WithCancel(context.Background())
	return &Manager{
		runner: runner, bridge: bridge, cfg: cfg,
		root: root, rootCancel: cancel,
		agents: map[string]AgentSpec{}, tasks: map[string]*task{},
	}
}

func (m *Manager) SetAgents(agents map[string]AgentSpec) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.agents = agents
}

func (m *Manager) List() []AgentSpec {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]AgentSpec, 0, len(m.agents))
	for _, a := range m.agents {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (m *Manager) redact(s string) string {
	for _, sec := range m.cfg.Secrets {
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "***")
		}
	}
	return s
}

func (m *Manager) resolveWorkspace(spec AgentSpec, requested string) (string, error) {
	if requested == "" {
		return spec.Workspace, nil
	}
	if spec.Workspace == "" {
		return "", fmt.Errorf("workspace override not allowed: agent %q declares no workspace scope", spec.Name)
	}
	if !filepath.IsAbs(requested) {
		return "", fmt.Errorf("workspace must be an absolute path")
	}
	p := filepath.Clean(requested)
	rel, err := filepath.Rel(spec.Workspace, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("workspace %q is outside the agent's declared scope", requested)
	}
	return p, nil
}

func newTaskID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "agt-" + hex.EncodeToString(b)
}

func (m *Manager) purgeLocked() {
	cutoff := m.cfg.Now().Add(-time.Duration(m.cfg.RetentionMinutes) * time.Minute)
	for id, t := range m.tasks {
		if t.state.terminal() && t.finishedAt.Before(cutoff) {
			delete(m.tasks, id)
		}
	}
}

// Run validates and registers a task; it never blocks on the agent.
func (m *Manager) Run(_ context.Context, req RunRequest) (RunResult, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return RunResult{}, errors.New("prompt is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.purgeLocked()

	spec, ok := m.agents[req.Agent]
	if !ok {
		return RunResult{}, fmt.Errorf("unknown agent %q", req.Agent)
	}
	ws, err := m.resolveWorkspace(spec, req.Workspace)
	if err != nil {
		return RunResult{}, err
	}
	spec.Workspace = ws
	if strings.TrimSpace(req.ResponseSchema) != "" {
		if err := validateResponseSchema(req.ResponseSchema); err != nil {
			return RunResult{}, err
		}
		spec.ResponseSchema = strings.TrimSpace(req.ResponseSchema)
	}
	if err := validateBudgetValues(req.MaxModelCalls, req.MaxToolCalls, req.MaxTotalTokens); err != nil {
		return RunResult{}, err
	}
	if req.MaxModelCalls > 0 {
		spec.MaxModelCalls = req.MaxModelCalls
	}
	if req.MaxToolCalls > 0 {
		spec.MaxToolCalls = req.MaxToolCalls
	}
	if req.MaxTotalTokens > 0 {
		spec.MaxTotalTokens = req.MaxTotalTokens
	}

	t := &task{id: newTaskID(), agent: spec.Name, prompt: req.Prompt, spec: spec, traceParent: req.TraceParent, state: StatePending}
	if spec.RequiresApproval {
		t.state = StateAwaitingApproval
		m.tasks[t.id] = t
		slog.Info("agent task awaiting approval", "component", "agents", "task_id", t.id, "agent", t.agent)
		return RunResult{TaskID: t.id, State: t.state}, nil
	}
	if m.active >= m.cfg.MaxConcurrent {
		return RunResult{}, fmt.Errorf("max concurrent tasks reached (%d); retry later", m.cfg.MaxConcurrent)
	}
	m.tasks[t.id] = t
	m.startLocked(t)
	return RunResult{TaskID: t.id, State: StatePending}, nil
}

// startLocked launches the task goroutine. Caller holds m.mu.
func (m *Manager) startLocked(t *task) {
	m.active++
	ctx, cancel := context.WithTimeout(m.root, time.Duration(t.spec.TimeoutSeconds)*time.Second)
	t.cancel = cancel
	m.wg.Add(1)
	go m.execute(ctx, cancel, t)
}

func (m *Manager) execute(ctx context.Context, cancel context.CancelFunc, t *task) {
	defer m.wg.Done()
	defer cancel()
	defer func() {
		m.mu.Lock()
		m.active--
		m.mu.Unlock()
	}()

	model := strings.TrimSpace(t.spec.Model)
	if model == "" {
		model = strings.TrimSpace(m.cfg.DefaultModel)
	}
	ctx, span := startAgentRunSpan(ctx, t.traceParent, t.id, t.agent, model)
	defer span.End()

	m.setState(t, StateRunning, "")
	traceID, spanID := traceLogFields(ctx)
	slog.InfoContext(ctx, "agent task started",
		"service", pluginID,
		"component", "agents",
		"task_id", t.id,
		"agent", t.agent,
		"trace_id", traceID,
		"span_id", spanID,
		"traceparent", TraceParentFrom(ctx),
	)

	sess, err := m.runner.Start(ctx, t.spec, t.prompt, &guardedBridge{inner: m.bridge, allowed: toSet(t.spec.Tools)})
	if err != nil {
		m.finish(ctx, span, t, StateFailed, err.Error())
		return
	}
	defer func() { _ = sess.Close(context.Background()) }()

	turns := 0
	for {
		select {
		case <-ctx.Done():
			m.finish(ctx, span, t, m.stateForContext(ctx, t), "")
			return
		case ev, open := <-sess.Events():
			if !open {
				m.finish(ctx, span, t, StateCompleted, "")
				return
			}
			content := m.redact(ev.Content)
			m.appendStep(t, ev, content)
			switch ev.Kind {
			case EventText:
				m.mu.Lock()
				t.result.WriteString(content)
				m.mu.Unlock()
			case EventToolCall:
				turns++
				if turns > t.spec.MaxTurns {
					m.finish(ctx, span, t, StateFailed, fmt.Sprintf("max_turns exceeded (%d)", t.spec.MaxTurns))
					return
				}
			case EventError:
				m.finish(ctx, span, t, StateFailed, content)
				return
			case EventDone:
				m.finish(ctx, span, t, StateCompleted, "")
				return
			}
		}
	}
}

func (m *Manager) stateForContext(ctx context.Context, t *task) TaskState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t.cancelRequested {
		return StateCanceled
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return StateTimedOut
	}
	return StateCanceled // manager shutdown
}

func (m *Manager) setState(t *task, s TaskState, errMsg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t.state.terminal() {
		return
	}
	t.state = s
	if errMsg != "" {
		t.errMsg = errMsg
	}
}

func (m *Manager) finish(ctx context.Context, span trace.Span, t *task, s TaskState, errMsg string) {
	safeErr := m.redact(errMsg)
	m.mu.Lock()
	if t.state.terminal() {
		m.mu.Unlock()
		return
	}
	t.state = s
	t.errMsg = safeErr
	t.finishedAt = m.cfg.Now()
	m.mu.Unlock()

	if span != nil {
		span.SetAttributes(attribute.String("agent.state", string(s)))
		if s == StateCompleted {
			span.SetStatus(codes.Ok, "")
		} else {
			desc := safeErr
			if desc == "" {
				desc = string(s)
			}
			span.SetStatus(codes.Error, desc)
		}
	}

	traceID, spanID := traceLogFields(ctx)
	slog.InfoContext(ctx, "agent task finished",
		"service", pluginID,
		"component", "agents",
		"task_id", t.id,
		"agent", t.agent,
		"state", string(s),
		"trace_id", traceID,
		"span_id", spanID,
	)
}

func (m *Manager) appendStep(t *task, ev Event, content string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.seq++
	t.steps = append(t.steps, Step{Seq: t.seq, Kind: ev.Kind, Content: content, Tool: ev.Tool, Time: m.cfg.Now()})
	if over := len(t.steps) - m.cfg.StepBuffer; over > 0 {
		t.steps = append([]Step(nil), t.steps[over:]...)
	}
}

func (m *Manager) Status(taskID string, sinceSeq int) (StatusResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.purgeLocked()
	t, ok := m.tasks[taskID]
	if !ok {
		return StatusResult{}, fmt.Errorf("unknown task %q", taskID)
	}
	steps := make([]Step, 0, len(t.steps))
	for _, s := range t.steps {
		if s.Seq > sinceSeq {
			steps = append(steps, s)
		}
	}
	return StatusResult{
		TaskID: t.id, Agent: t.agent, State: t.state, Steps: steps, NextSeq: t.seq,
		Result: t.result.String(), Error: t.errMsg,
	}, nil
}

// Cancel is idempotent: terminal tasks just report their state.
func (m *Manager) Cancel(taskID string) (TaskState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[taskID]
	if !ok {
		return "", fmt.Errorf("unknown task %q", taskID)
	}
	switch {
	case t.state.terminal():
	case t.state == StateAwaitingApproval:
		t.state, t.errMsg, t.finishedAt = StateCanceled, "canceled before approval", m.cfg.Now()
	default:
		t.cancelRequested = true
		if t.cancel != nil {
			t.cancel()
		}
	}
	return t.state, nil
}

// Approve releases (or rejects) a task waiting in AWAITING_APPROVAL.
func (m *Manager) Approve(taskID string, approve bool, reason string) (TaskState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[taskID]
	if !ok {
		return "", fmt.Errorf("unknown task %q", taskID)
	}
	if t.state != StateAwaitingApproval {
		return t.state, fmt.Errorf("task %q is not awaiting approval (state=%s)", taskID, t.state)
	}
	if !approve {
		t.state, t.finishedAt = StateCanceled, m.cfg.Now()
		t.errMsg = "rejected: " + m.redact(reason)
		return t.state, nil
	}
	if m.active >= m.cfg.MaxConcurrent {
		return t.state, fmt.Errorf("max concurrent tasks reached (%d); retry approval later", m.cfg.MaxConcurrent)
	}
	t.state = StatePending
	m.startLocked(t)
	return t.state, nil
}

// Shutdown cancels all work and waits for sessions to be closed.
func (m *Manager) Shutdown(ctx context.Context) {
	m.rootCancel()
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func toSet(items []string) map[string]struct{} {
	s := make(map[string]struct{}, len(items))
	for _, i := range items {
		s[i] = struct{}{}
	}
	return s
}

// guardedBridge enforces the agent's tool allowlist before touching the host.
type guardedBridge struct {
	inner   ToolBridge
	allowed map[string]struct{}
}

func (g *guardedBridge) Call(ctx context.Context, name string, args map[string]any) (string, error) {
	if _, ok := g.allowed[name]; !ok {
		return "", fmt.Errorf("tool %q is not in this agent's allowlist", name)
	}
	if g.inner == nil {
		return "", errors.New("host tool bridge unavailable")
	}
	return g.inner.Call(ctx, name, args)
}
