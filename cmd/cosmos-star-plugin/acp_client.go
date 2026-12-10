package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// BuildACPArgs maps execution mode and workspace to agy acp CLI flags.
// Production paths always enforce --sandbox and never pass --dangerously-skip-permissions.
func BuildACPArgs(mode, workspace string) []string {
	args := []string{"acp", "--stdio", "--sandbox"}
	normMode := strings.ToLower(strings.TrimSpace(mode))
	switch normMode {
	case "copilot":
		args = append(args, "--mode", "accept-edits")
	case "autopilot":
		args = append(args, "--mode", "auto", "--process-per-session")
	default:
		args = append(args, "--mode", "plan")
	}
	if ws := strings.TrimSpace(workspace); ws != "" {
		args = append(args, "--add-dir", ws)
	}
	return args
}

// ACPTransport abstracts a bidirectional JSON-RPC message pipe to an agy acp server.
type ACPTransport interface {
	Send(msg json.RawMessage) error
	Recv() (json.RawMessage, error)
	Close() error
	PID() int
}

// ACPTransportFactory creates an ACPTransport for an agy acp invocation.
type ACPTransportFactory func(ctx context.Context, cmdPath string, args []string, extraEnv map[string]string) (ACPTransport, error)

// ProcessTransport implements ACPTransport over a managed child OS process.
type ProcessTransport struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	scanner *bufio.Scanner
	closeMu sync.Mutex
	closed  bool
}

// DefaultProcessTransportFactory spawns agy acp --stdio in an isolated process group.
func DefaultProcessTransportFactory(ctx context.Context, cmdPath string, args []string, extraEnv map[string]string) (ACPTransport, error) {
	if strings.TrimSpace(cmdPath) == "" {
		cmdPath = "agy"
	}
	cmd := exec.CommandContext(ctx, cmdPath, args...)
	configureProcessGroup(cmd)
	cmd.Cancel = func() error {
		killProcessGroup(cmd)
		return nil
	}
	cmd.WaitDelay = 500 * time.Millisecond

	if len(extraEnv) > 0 {
		env := append([]string(nil), os.Environ()...)
		for k, v := range extraEnv {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", filepath.Base(cmdPath), err)
	}

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	return &ProcessTransport{
		cmd:     cmd,
		stdin:   stdin,
		scanner: sc,
	}, nil
}

func (t *ProcessTransport) Send(msg json.RawMessage) error {
	t.closeMu.Lock()
	closed := t.closed
	t.closeMu.Unlock()
	if closed {
		return errors.New("acp transport closed")
	}
	line := append(append([]byte(nil), msg...), '\n')
	_, err := t.stdin.Write(line)
	return err
}

func (t *ProcessTransport) Recv() (json.RawMessage, error) {
	if !t.scanner.Scan() {
		if err := t.scanner.Err(); err != nil {
			return nil, err
		}
		return nil, io.EOF
	}
	b := append([]byte(nil), t.scanner.Bytes()...)
	return json.RawMessage(b), nil
}

func (t *ProcessTransport) Close() error {
	t.closeMu.Lock()
	if t.closed {
		t.closeMu.Unlock()
		return nil
	}
	t.closed = true
	t.closeMu.Unlock()

	if t.stdin != nil {
		_ = t.stdin.Close()
	}
	killProcessGroup(t.cmd)
	if t.cmd != nil {
		_ = t.cmd.Wait()
	}
	return nil
}

func (t *ProcessTransport) PID() int {
	if t.cmd != nil && t.cmd.Process != nil {
		return t.cmd.Process.Pid
	}
	return 0
}

type acpEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *acpRPCError    `json:"error,omitempty"`
}

type acpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// PermissionHandler resolves inbound ACP session/request_permission prompts.
type PermissionHandler func(ctx context.Context, req PermissionRequest) PermissionDecision

// EventSink receives streamed ACP updates converted into CognitorEvents.
type EventSink func(ev CognitorEvent)

// ACPClient speaks JSON-RPC 2.0 ACP over an ACPTransport.
type ACPClient struct {
	transport ACPTransport

	ctx    context.Context
	cancel context.CancelFunc

	nextID atomic.Int64
	sendMu sync.Mutex

	mu          sync.Mutex
	pending     map[string]chan acpEnvelope
	sink        EventSink
	permHandler PermissionHandler
	acpSessID   string
	logicalSess string
	initialized bool
	closed      bool
	closedErr   error

	doneCh chan struct{}
}

// NewACPClient wraps transport and starts its background JSON-RPC read loop.
func NewACPClient(transport ACPTransport) *ACPClient {
	ctx, cancel := context.WithCancel(context.Background())
	c := &ACPClient{
		transport: transport,
		ctx:       ctx,
		cancel:    cancel,
		pending:   make(map[string]chan acpEnvelope),
		doneCh:    make(chan struct{}),
	}
	go c.readLoop()
	return c
}

func (c *ACPClient) SetCallbacks(logicalSessionID string, sink EventSink, permHandler PermissionHandler) {
	c.mu.Lock()
	c.logicalSess = logicalSessionID
	c.sink = sink
	c.permHandler = permHandler
	c.mu.Unlock()
}

func (c *ACPClient) PID() int {
	if c.transport == nil {
		return 0
	}
	return c.transport.PID()
}

func (c *ACPClient) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		<-c.doneCh
		return nil
	}
	c.closed = true
	if c.closedErr == nil {
		c.closedErr = errors.New("acp client closed")
	}
	c.mu.Unlock()

	c.cancel()
	var err error
	if c.transport != nil {
		err = c.transport.Close()
	}
	<-c.doneCh
	return err
}

func (c *ACPClient) readLoop() {
	defer close(c.doneCh)
	defer func() {
		c.mu.Lock()
		if c.closedErr == nil {
			c.closedErr = errors.New("acp transport EOF")
		}
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		c.mu.Unlock()
	}()

	for {
		raw, err := c.transport.Recv()
		if err != nil {
			c.mu.Lock()
			c.closedErr = err
			c.mu.Unlock()
			return
		}
		var msg acpEnvelope
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}

		hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
		if msg.Method != "" && hasID {
			go c.handleInboundRequest(msg)
			continue
		}
		if msg.Method != "" {
			c.handleInboundNotification(msg)
			continue
		}
		if hasID {
			idKey := normalizeIDKey(msg.ID)
			c.mu.Lock()
			ch := c.pending[idKey]
			delete(c.pending, idKey)
			c.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
		}
	}
}

func normalizeIDKey(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		var unq string
		if json.Unmarshal(raw, &unq) == nil {
			return unq
		}
	}
	return s
}

func (c *ACPClient) sendJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	return c.transport.Send(json.RawMessage(raw))
}

func (c *ACPClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	idKey := strconv.FormatInt(id, 10)

	ch := make(chan acpEnvelope, 1)
	c.mu.Lock()
	if c.closed || c.closedErr != nil {
		err := c.closedErr
		c.mu.Unlock()
		return nil, err
	}
	c.pending[idKey] = ch
	c.mu.Unlock()

	err := c.sendJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		c.mu.Lock()
		delete(c.pending, idKey)
		c.mu.Unlock()
		return nil, err
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			c.mu.Lock()
			cerr := c.closedErr
			c.mu.Unlock()
			if cerr == nil {
				cerr = errors.New("acp connection closed")
			}
			return nil, cerr
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("acp %s error (%d): %s", method, resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, idKey)
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *ACPClient) notify(method string, params any) error {
	return c.sendJSON(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func (c *ACPClient) Initialize(ctx context.Context) error {
	c.mu.Lock()
	already := c.initialized
	c.mu.Unlock()
	if already {
		return nil
	}

	_, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs":       map[string]bool{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
		"clientInfo": map[string]string{
			"name":    pluginID,
			"version": pluginVersion,
		},
	})
	if err != nil {
		return err
	}
	_ = c.notify("notifications/initialized", map[string]any{})

	c.mu.Lock()
	c.initialized = true
	c.mu.Unlock()
	return nil
}

func (c *ACPClient) NewSession(ctx context.Context, workspace, mcpURL, mcpToken, model, traceparent string) (string, error) {
	c.mu.Lock()
	existing := c.acpSessID
	c.mu.Unlock()
	if existing != "" {
		return existing, nil
	}

	params := map[string]any{}
	if strings.TrimSpace(workspace) != "" {
		params["cwd"] = strings.TrimSpace(workspace)
	}
	if strings.TrimSpace(model) != "" {
		params["model"] = strings.TrimSpace(model)
	}
	if strings.TrimSpace(mcpURL) != "" {
		serverCfg := map[string]any{
			"type": "http",
			"name": "cosmos-star",
			"url":  strings.TrimSpace(mcpURL),
		}
		if strings.TrimSpace(mcpToken) != "" {
			serverCfg["headers"] = []map[string]string{
				{"name": "Authorization", "value": "Bearer " + mcpToken},
			}
		}
		params["mcpServers"] = []map[string]any{serverCfg}
	}
	if strings.TrimSpace(traceparent) != "" {
		params["_meta"] = map[string]string{"traceparent": strings.TrimSpace(traceparent)}
	}

	raw, err := c.call(ctx, "session/new", params)
	if err != nil {
		return "", err
	}
	var res struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(raw, &res)
	if res.SessionID == "" {
		res.SessionID = randomHex("acp")
	}

	c.mu.Lock()
	c.acpSessID = res.SessionID
	c.mu.Unlock()
	return res.SessionID, nil
}

func (c *ACPClient) Prompt(ctx context.Context, message string) error {
	c.mu.Lock()
	sessID := c.acpSessID
	c.mu.Unlock()

	_, err := c.call(ctx, "session/prompt", map[string]any{
		"sessionId": sessID,
		"prompt": []map[string]string{
			{"type": "text", "text": message},
		},
	})
	return err
}

func (c *ACPClient) CancelSession() error {
	c.mu.Lock()
	sessID := c.acpSessID
	c.mu.Unlock()
	return c.notify("session/cancel", map[string]any{
		"sessionId": sessID,
	})
}

func (c *ACPClient) handleInboundNotification(msg acpEnvelope) {
	if msg.Method != "session/update" {
		return
	}
	c.mu.Lock()
	sink := c.sink
	c.mu.Unlock()
	if sink == nil {
		return
	}

	var p struct {
		Kind    string `json:"kind"`
		Content string `json:"content"`
		Tool    string `json:"toolName"`
		ToolID  string `json:"toolCallId"`
		Status  string `json:"status"`
		Update  struct {
			SessionUpdate string `json:"sessionUpdate"`
			Title         string `json:"title"`
			ToolCallID    string `json:"toolCallId"`
			Status        string `json:"status"`
			Content       struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"update"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		return
	}

	kind := strings.ToLower(strings.TrimSpace(p.Kind))
	su := strings.ToLower(strings.TrimSpace(p.Update.SessionUpdate))
	switch {
	case kind == "thought" || kind == "thinking" || su == "agent_thought_chunk":
		text := p.Content
		if text == "" {
			text = p.Update.Content.Text
		}
		sink(CognitorEvent{Kind: "thinking", Content: text, Engine: "agy", Stage: "thought"})
	case kind == "tool_call" || su == "tool_call" || su == "tool_call_update":
		tName := p.Tool
		if tName == "" {
			tName = p.Update.Title
		}
		tID := p.ToolID
		if tID == "" {
			tID = p.Update.ToolCallID
		}
		tStatus := p.Status
		if tStatus == "" {
			tStatus = p.Update.Status
		}
		sink(CognitorEvent{Kind: "tool_call", ToolName: tName, ToolID: tID, ToolStatus: tStatus})
	case kind == "text" || su == "agent_message_chunk" || p.Content != "" || p.Update.Content.Text != "":
		text := p.Content
		if text == "" {
			text = p.Update.Content.Text
		}
		sink(CognitorEvent{Kind: "text", Content: text})
	}
}

func (c *ACPClient) handleInboundRequest(msg acpEnvelope) {
	if msg.Method != "session/request_permission" {
		_ = c.sendJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"error": map[string]any{
				"code":    -32601,
				"message": fmt.Sprintf("unsupported method %q", msg.Method),
			},
		})
		return
	}

	var raw struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			Title      string `json:"title"`
			ToolCallID string `json:"toolCallId"`
			Kind       string `json:"kind"`
		} `json:"toolCall"`
		ToolName string `json:"toolName"`
		Title    string `json:"title"`
		Summary  string `json:"summary"`
	}
	_ = json.Unmarshal(msg.Params, &raw)

	c.mu.Lock()
	handler := c.permHandler
	logicalSess := c.logicalSess
	c.mu.Unlock()

	if logicalSess == "" {
		logicalSess = raw.SessionID
	}
	toolName := raw.ToolName
	if toolName == "" {
		toolName = raw.ToolCall.Title
	}
	if toolName == "" {
		toolName = raw.Title
	}
	summary := raw.Summary
	if summary == "" {
		summary = raw.ToolCall.Title
	}

	dec := PermissionDecision{
		RequestID: randomHex("perm"),
		Allow:     false,
		Reason:    "no permission handler configured",
	}
	if handler != nil {
		dec = handler(c.ctx, PermissionRequest{
			RequestID:  dec.RequestID,
			SessionID:  logicalSess,
			ToolName:   toolName,
			Title:      raw.Title,
			Summary:    summary,
			RawPayload: string(msg.Params),
		})
	}

	outcome := map[string]any{"outcome": "cancelled"}
	if dec.Allow {
		outcome = map[string]any{
			"outcome":  "selected",
			"optionId": "allow_once",
		}
	}
	_ = c.sendJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"result": map[string]any{
			"outcome": outcome,
		},
	})
}

func randomHex(prefix string) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)
}
