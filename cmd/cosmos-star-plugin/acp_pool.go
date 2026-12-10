package main

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultIdleTimeout       = 5 * time.Minute
	defaultPermissionTimeout = 2 * time.Minute
	defaultCancelGrace       = 300 * time.Millisecond
)

type pooledSession struct {
	id         string
	mode       string
	workspace  string
	client     *ACPClient
	turnMu     sync.Mutex
	lastUsedAt time.Time

	mu          sync.Mutex
	activeCalls int
}

type pendingPermItem struct {
	ch chan PermissionDecision
}

type turnState struct {
	id        string
	sessionID string
	cancel    context.CancelFunc

	mu           sync.Mutex
	events       []CognitorEvent
	seq          int
	done         bool
	errMsg       string
	canceled     bool
	notifyCh     chan struct{}
	activeClient *ACPClient
	clientMu     sync.Mutex
}

func newTurnState(id, sessionID string) *turnState {
	return &turnState{
		id:        id,
		sessionID: sessionID,
		notifyCh:  make(chan struct{}),
	}
}

func (t *turnState) appendEvent(ev CognitorEvent) {
	t.mu.Lock()
	t.seq++
	ev.Seq = t.seq
	t.events = append(t.events, ev)
	close(t.notifyCh)
	t.notifyCh = make(chan struct{})
	t.mu.Unlock()
}

func (t *turnState) finish(errMsg string) {
	t.mu.Lock()
	if t.done {
		t.mu.Unlock()
		return
	}
	t.done = true
	t.errMsg = errMsg
	close(t.notifyCh)
	t.notifyCh = make(chan struct{})
	t.mu.Unlock()
}

func (t *turnState) snapshot(sinceSeq int) ([]CognitorEvent, int, bool, string, <-chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []CognitorEvent
	for _, ev := range t.events {
		if ev.Seq > sinceSeq {
			out = append(out, ev)
		}
	}
	return out, t.seq, t.done, t.errMsg, t.notifyCh
}

// SessionPool manages per-session agy acp processes, turn streaming buffers,
// fail-closed permission resolution, idle sleep reclamation, and pressure shedding.
type SessionPool struct {
	cfg           pluginConfig
	factory       ACPTransportFactory
	customFactory bool
	now           func() time.Time

	idleTimeout time.Duration
	permTimeout time.Duration
	cancelGrace time.Duration

	mu           sync.Mutex
	sessions     map[string]*pooledSession
	turns        map[string]*turnState
	pendingPerms map[string]*pendingPermItem
	closing      bool
	wg           sync.WaitGroup
}

// PoolOption configures SessionPool.
type PoolOption func(*SessionPool)

func WithTransportFactory(fn ACPTransportFactory) PoolOption {
	return func(p *SessionPool) {
		if fn != nil {
			p.factory = fn
			p.customFactory = true
		}
	}
}

func WithClock(now func() time.Time) PoolOption {
	return func(p *SessionPool) {
		if now != nil {
			p.now = now
		}
	}
}

func WithIdleTimeout(d time.Duration) PoolOption {
	return func(p *SessionPool) {
		if d > 0 {
			p.idleTimeout = d
		}
	}
}

func WithPermissionTimeout(d time.Duration) PoolOption {
	return func(p *SessionPool) {
		if d > 0 {
			p.permTimeout = d
		}
	}
}

func WithCancelGrace(d time.Duration) PoolOption {
	return func(p *SessionPool) {
		if d > 0 {
			p.cancelGrace = d
		}
	}
}

// NewSessionPool builds a managed ACP SessionPool.
func NewSessionPool(cfg pluginConfig, opts ...PoolOption) *SessionPool {
	idle := defaultIdleTimeout
	if cfg.IdleTimeoutSeconds > 0 {
		idle = time.Duration(cfg.IdleTimeoutSeconds) * time.Second
	}
	perm := defaultPermissionTimeout
	if cfg.PermissionTimeoutSeconds > 0 {
		perm = time.Duration(cfg.PermissionTimeoutSeconds) * time.Second
	}
	grace := defaultCancelGrace
	if cfg.CancelGraceMs > 0 {
		grace = time.Duration(cfg.CancelGraceMs) * time.Millisecond
	}
	p := &SessionPool{
		cfg:          cfg,
		factory:      DefaultProcessTransportFactory,
		now:          time.Now,
		idleTimeout:  idle,
		permTimeout:  perm,
		cancelGrace:  grace,
		sessions:     make(map[string]*pooledSession),
		turns:        make(map[string]*turnState),
		pendingPerms: make(map[string]*pendingPermItem),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

// StartTurn starts an asynchronous ACP turn and immediately returns its turn_id.
func (p *SessionPool) StartTurn(_ context.Context, req startTurnRequest) (startTurnResponse, error) {
	if strings.TrimSpace(req.Message) == "" {
		return startTurnResponse{}, fmt.Errorf("message is required")
	}
	if strings.TrimSpace(req.SessionID) == "" {
		req.SessionID = randomHex("sess")
	}
	if strings.TrimSpace(req.Mode) == "" {
		req.Mode = "chat"
	}

	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		return startTurnResponse{}, fmt.Errorf("session pool closing")
	}
	turnID := randomHex("turn")
	turn := newTurnState(turnID, req.SessionID)
	p.turns[turnID] = turn
	p.wg.Add(1)
	p.mu.Unlock()

	go p.executeTurn(turn, req)
	return startTurnResponse{TurnID: turnID}, nil
}

func (p *SessionPool) acquireSession(sessionID string) *pooledSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	sess, ok := p.sessions[sessionID]
	if !ok {
		sess = &pooledSession{
			id:         sessionID,
			lastUsedAt: p.now(),
		}
		p.sessions[sessionID] = sess
	}
	return sess
}

func (p *SessionPool) executeTurn(turn *turnState, req startTurnRequest) {
	defer p.wg.Done()

	isIsolated := strings.EqualFold(strings.TrimSpace(req.Mode), "autopilot")
	var sess *pooledSession
	if !isIsolated {
		sess = p.acquireSession(req.SessionID)
		sess.turnMu.Lock()
		defer sess.turnMu.Unlock()

		sess.mu.Lock()
		sess.activeCalls++
		sess.mu.Unlock()
		defer func() {
			sess.mu.Lock()
			sess.activeCalls--
			sess.lastUsedAt = p.now()
			sess.mu.Unlock()
		}()
	}

	turnCtx, cancel := context.WithCancel(context.Background())
	turn.mu.Lock()
	alreadyCanceled := turn.canceled
	turn.cancel = cancel
	turn.mu.Unlock()
	if alreadyCanceled {
		cancel()
		turn.finish("turn canceled")
		return
	}
	defer cancel()

	client, ephem, err := p.ensureClientForTurn(turnCtx, sess, req)
	if err != nil {
		turn.finish(err.Error())
		return
	}
	if ephem {
		defer func() { _ = client.Close() }()
	}

	turn.clientMu.Lock()
	turn.activeClient = client
	turn.clientMu.Unlock()

	client.SetCallbacks(req.SessionID, func(ev CognitorEvent) {
		turn.appendEvent(ev)
	}, func(pctx context.Context, permReq PermissionRequest) PermissionDecision {
		return p.awaitPermission(turnCtx, pctx, turn, permReq)
	})
	defer client.SetCallbacks(req.SessionID, nil, nil)

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = p.cfg.DefaultModel
	}
	if _, err := client.NewSession(turnCtx, req.Workspace, req.MCPURL, req.MCPToken, model, req.TraceParent); err != nil {
		if !ephem && sess != nil {
			_ = sess.resetClient()
		}
		turn.finish(fmt.Sprintf("acp session/new failed: %v", err))
		return
	}

	if err := client.Prompt(turnCtx, req.Message); err != nil {
		turn.mu.Lock()
		wasCanceled := turn.canceled
		turn.mu.Unlock()
		if wasCanceled {
			turn.finish("turn canceled")
			return
		}
		if !ephem && sess != nil {
			_ = sess.resetClient()
		}
		turn.finish(fmt.Sprintf("acp prompt failed: %v", err))
		return
	}

	turn.finish("")
}

func (s *pooledSession) resetClient() error {
	s.mu.Lock()
	cl := s.client
	s.client = nil
	s.mu.Unlock()
	if cl != nil {
		return cl.Close()
	}
	return nil
}

func (p *SessionPool) ensureClientForTurn(ctx context.Context, sess *pooledSession, req startTurnRequest) (*ACPClient, bool, error) {
	normMode := strings.ToLower(strings.TrimSpace(req.Mode))
	if sess != nil {
		sess.mu.Lock()
		existing := sess.client
		sameConfig := sess.mode == normMode && sess.workspace == strings.TrimSpace(req.Workspace)
		sess.mu.Unlock()
		if existing != nil && sameConfig {
			return existing, false, nil
		}
		if existing != nil {
			_ = sess.resetClient()
		}
	}

	args := BuildACPArgs(req.Mode, req.Workspace)
	env := map[string]string{}
	if strings.TrimSpace(req.MCPURL) != "" {
		env["COSMOS_MCP_URL"] = strings.TrimSpace(req.MCPURL)
	}
	if strings.TrimSpace(req.MCPToken) != "" {
		env["COSMOS_MCP_TOKEN"] = strings.TrimSpace(req.MCPToken)
	}

	tr, err := p.factory(context.Background(), p.cfg.AgyBinary, args, env)
	if err != nil {
		return nil, false, err
	}
	client := NewACPClient(tr)
	if err := client.Initialize(ctx); err != nil {
		_ = client.Close()
		return nil, false, fmt.Errorf("acp initialize failed: %w", err)
	}

	if sess == nil {
		return client, true, nil
	}
	sess.mu.Lock()
	sess.client = client
	sess.mode = normMode
	sess.workspace = strings.TrimSpace(req.Workspace)
	sess.lastUsedAt = p.now()
	sess.mu.Unlock()
	return client, false, nil
}

func (p *SessionPool) awaitPermission(turnCtx, clientCtx context.Context, turn *turnState, permReq PermissionRequest) PermissionDecision {
	if permReq.RequestID == "" {
		permReq.RequestID = randomHex("perm")
	}
	ch := make(chan PermissionDecision, 1)

	p.mu.Lock()
	p.pendingPerms[permReq.RequestID] = &pendingPermItem{ch: ch}
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		delete(p.pendingPerms, permReq.RequestID)
		p.mu.Unlock()
	}()

	turn.appendEvent(CognitorEvent{
		Kind:       "permission_request",
		Permission: &permReq,
	})

	timer := time.NewTimer(p.permTimeout)
	defer timer.Stop()

	select {
	case dec := <-ch:
		return dec
	case <-turnCtx.Done():
		return PermissionDecision{RequestID: permReq.RequestID, Allow: false, Reason: "turn canceled"}
	case <-clientCtx.Done():
		return PermissionDecision{RequestID: permReq.RequestID, Allow: false, Reason: "client closed"}
	case <-timer.C:
		return PermissionDecision{RequestID: permReq.RequestID, Allow: false, Reason: "permission timed out"}
	}
}

// ResolvePermission answers an active permission_request awaiting confirmation.
func (p *SessionPool) ResolvePermission(dec PermissionDecision) error {
	p.mu.Lock()
	item, ok := p.pendingPerms[dec.RequestID]
	p.mu.Unlock()
	if !ok {
		return fmt.Errorf("pending permission %q not found", dec.RequestID)
	}
	select {
	case item.ch <- dec:
		return nil
	default:
		return fmt.Errorf("permission %q already resolved", dec.RequestID)
	}
}

// PollTurn blocks until events newer than since_seq arrive, the turn finishes, or wait_ms elapses.
func (p *SessionPool) PollTurn(ctx context.Context, req pollTurnRequest) (pollTurnResponse, error) {
	p.mu.Lock()
	turn, ok := p.turns[req.TurnID]
	p.mu.Unlock()
	if !ok {
		return pollTurnResponse{}, fmt.Errorf("unknown turn %q", req.TurnID)
	}

	waitDur := time.Duration(req.WaitMs) * time.Millisecond
	if waitDur <= 0 {
		waitDur = 250 * time.Millisecond
	}
	deadline := time.NewTimer(waitDur)
	defer deadline.Stop()

	for {
		events, nextSeq, done, errMsg, notifyCh := turn.snapshot(req.SinceSeq)
		if len(events) > 0 || done {
			return pollTurnResponse{
				Events:  events,
				NextSeq: nextSeq,
				Done:    done,
				Error:   errMsg,
			}, nil
		}

		select {
		case <-notifyCh:
			continue
		case <-deadline.C:
			return pollTurnResponse{NextSeq: nextSeq, Done: false}, nil
		case <-ctx.Done():
			return pollTurnResponse{NextSeq: nextSeq, Done: false}, ctx.Err()
		}
	}
}

// CancelTurn sends ACP session/cancel and force-closes the process group after cancelGrace.
func (p *SessionPool) CancelTurn(turnID string) error {
	p.mu.Lock()
	turn, ok := p.turns[turnID]
	p.mu.Unlock()
	if !ok {
		return fmt.Errorf("unknown turn %q", turnID)
	}

	turn.mu.Lock()
	turn.canceled = true
	cancel := turn.cancel
	turn.mu.Unlock()

	turn.clientMu.Lock()
	cl := turn.activeClient
	turn.clientMu.Unlock()

	if cl != nil {
		_ = cl.CancelSession()
	}
	if cancel != nil {
		cancel()
	}

	if cl != nil {
		go func(c *ACPClient, t *turnState) {
			timer := time.NewTimer(p.cancelGrace)
			defer timer.Stop()
			select {
			case <-c.doneCh:
			case <-timer.C:
				_ = c.Close()
			}
			t.finish("turn canceled")
		}(cl, turn)
	} else {
		turn.finish("turn canceled")
	}
	return nil
}

// ReapIdle closes ACP sessions that are not active and have exceeded idleTimeout.
func (p *SessionPool) ReapIdle() []string {
	now := p.now()
	var toClose []*ACPClient
	var reapedIDs []string

	p.mu.Lock()
	for id, sess := range p.sessions {
		sess.mu.Lock()
		busy := sess.activeCalls > 0
		idle := now.Sub(sess.lastUsedAt)
		hasClient := sess.client != nil
		sess.mu.Unlock()

		if busy || !hasClient || idle < p.idleTimeout {
			continue
		}
		delete(p.sessions, id)
		sess.mu.Lock()
		if sess.client != nil {
			toClose = append(toClose, sess.client)
			sess.client = nil
		}
		sess.mu.Unlock()
		reapedIDs = append(reapedIDs, id)
	}
	p.mu.Unlock()

	for _, cl := range toClose {
		_ = cl.Close()
	}
	if len(reapedIDs) > 0 {
		slog.Info("reaped idle agy acp sessions", "service", pluginID, "component", "pool", "sessions", reapedIDs)
	}
	return reapedIDs
}

// ShedIdle evicts oldest idle ACP sessions first, never touching sessions with ActiveCalls > 0.
func (p *SessionPool) ShedIdle(req shedIdleRequest) shedIdleResponse {
	now := p.now()
	minIdle := time.Duration(req.MinIdleSeconds) * time.Second

	type candidate struct {
		id         string
		lastUsedAt time.Time
		client     *ACPClient
	}
	var cands []candidate

	p.mu.Lock()
	for id, sess := range p.sessions {
		sess.mu.Lock()
		busy := sess.activeCalls > 0
		hasClient := sess.client != nil
		last := sess.lastUsedAt
		sess.mu.Unlock()
		if busy || !hasClient {
			continue
		}
		if minIdle > 0 && now.Sub(last) < minIdle {
			continue
		}
		cands = append(cands, candidate{id: id, lastUsedAt: last})
	}

	sort.Slice(cands, func(i, j int) bool {
		return cands[i].lastUsedAt.Before(cands[j].lastUsedAt)
	})
	limit := len(cands)
	if req.MaxToShed > 0 && req.MaxToShed < limit {
		limit = req.MaxToShed
	}

	var shed []string
	var toClose []*ACPClient
	for i := 0; i < limit; i++ {
		id := cands[i].id
		if sess, ok := p.sessions[id]; ok {
			sess.mu.Lock()
			busy := sess.activeCalls > 0
			cl := sess.client
			if !busy && cl != nil {
				sess.client = nil
				toClose = append(toClose, cl)
				delete(p.sessions, id)
				shed = append(shed, id)
			}
			sess.mu.Unlock()
		}
	}
	p.mu.Unlock()

	for _, cl := range toClose {
		_ = cl.Close()
	}
	return shedIdleResponse{ShedSessions: shed}
}

// Stats returns a point-in-time snapshot of pooled ACP sessions and PIDs.
func (p *SessionPool) Stats() poolStatsResponse {
	p.mu.Lock()
	defer p.mu.Unlock()
	var resp poolStatsResponse
	for _, sess := range p.sessions {
		sess.mu.Lock()
		if sess.client != nil {
			resp.ActiveSessions++
			if pid := sess.client.PID(); pid > 0 {
				resp.PIDs = append(resp.PIDs, pid)
			}
			if sess.activeCalls == 0 {
				resp.IdleSessions++
			}
			resp.ActiveTurns += sess.activeCalls
		}
		sess.mu.Unlock()
	}
	sort.Ints(resp.PIDs)
	return resp
}

// Close cancels active work and closes all pooled ACP clients.
func (p *SessionPool) Close() error {
	p.mu.Lock()
	p.closing = true
	var toClose []*ACPClient
	for id, sess := range p.sessions {
		sess.mu.Lock()
		if sess.client != nil {
			toClose = append(toClose, sess.client)
			sess.client = nil
		}
		sess.mu.Unlock()
		delete(p.sessions, id)
	}
	for _, item := range p.pendingPerms {
		select {
		case item.ch <- PermissionDecision{Allow: false, Reason: "session pool closing"}:
		default:
		}
	}
	for _, t := range p.turns {
		t.mu.Lock()
		cancel := t.cancel
		t.canceled = true
		t.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
	p.mu.Unlock()

	for _, cl := range toClose {
		_ = cl.Close()
	}
	p.wg.Wait()
	return nil
}

func (p *SessionPool) Name() string { return "acp" }

func (p *SessionPool) Available() bool {
	if p == nil {
		return false
	}
	if p.customFactory {
		return true
	}
	bin := strings.TrimSpace(p.cfg.AgyBinary)
	if bin == "" {
		bin = "agy"
	}
	_, err := exec.LookPath(bin)
	return err == nil
}

func (p *SessionPool) ListModels() []modelInfo {
	return []modelInfo{
		{
			ID:        "agy-acp-default",
			Provider:  "agy-cognitor",
			ModelName: "agy-acp",
			Tags:      []string{"cognitor", "acp", "coding"},
		},
	}
}
