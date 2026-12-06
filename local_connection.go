// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0

package antigravity

import (
	"bufio"
	"context"
	"embed"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/qtopie/antigravity-sdk-go/proto"
	"google.golang.org/protobuf/encoding/protojson"
	googleproto "google.golang.org/protobuf/proto"
)

//go:generate go run download.go
//go:embed bin/localharness
var embeddedHarness embed.FS

type LocalConnectionStrategy struct {
	binaryPath         string
	toolRunner         *ToolRunner
	hookRunner         *HookRunner
	geminiConfig       GeminiConfig
	systemInstructions any
	capabilities       CapabilitiesConfig
	conversationID     string
	saveDir            string
	workspaces         []string
	policies           []Policy
	dynamicPolicies    map[string]Policy
	configErr          error
}

func NewLocalConnectionStrategy(config AgentConfig) *LocalConnectionStrategy {
	binaryPath := os.Getenv("ANTIGRAVITY_HARNESS_PATH")
	if binaryPath == "" {
		tempDir := filepath.Join(os.TempDir(), "antigravity_bin")
		os.MkdirAll(tempDir, 0755)
		binaryPath = filepath.Join(tempDir, "localharness")
		if _, err := os.Stat(binaryPath); os.IsNotExist(err) {
			data, err := embeddedHarness.ReadFile("bin/localharness")
			if err == nil {
				os.WriteFile(binaryPath, data, 0755)
			} else {
				binaryPath = "localharness"
			}
		}
	}

	strategy := &LocalConnectionStrategy{
		binaryPath:         binaryPath,
		geminiConfig:       GeminiConfig{},
		systemInstructions: config.SystemInstructions,
		capabilities:       config.Capabilities,
		workspaces:         []string{"."},
		saveDir:            filepath.Join(os.TempDir(), "antigravity"),
	}

	// Like the Python LocalAgentConfig, a nil policy list defaults to ConfirmRunCommand
	// (run_command denied, everything else allowed); an explicit empty list disables policies.
	if config.Policies == nil {
		strategy.policies = ConfirmRunCommand(nil)
	} else {
		strategy.policies, strategy.configErr = FlattenPolicies(config.Policies)
	}
	return strategy
}

func (s *LocalConnectionStrategy) Connect(ctx context.Context) (Connection, error) {
	if s.configErr != nil {
		return nil, fmt.Errorf("invalid agent config: %w", s.configErr)
	}
	cmd := exec.CommandContext(ctx, s.binaryPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start localharness: %w", err)
	}

	inputConfig := proto.InputConfig_builder{
		StorageDirectory: googleproto.String(s.saveDir),
		ClientInfo: proto.ClientInfo_builder{
			Language:        googleproto.String("go"),
			Version:         googleproto.String(SDKVersion),
			LanguageVersion: googleproto.String(runtime.Version()),
			Os:              googleproto.String(runtime.GOOS),
		}.Build(),
	}.Build()
	data, _ := googleproto.Marshal(inputConfig)

	binary.Write(stdin, binary.LittleEndian, uint32(len(data)))
	stdin.Write(data)

	var length uint32
	if err := binary.Read(stdout, binary.LittleEndian, &length); err != nil {
		return nil, fmt.Errorf("failed to read handshake length: %w", err)
	}
	respData := make([]byte, length)
	if _, err := io.ReadFull(stdout, respData); err != nil {
		return nil, fmt.Errorf("failed to read handshake response: %w", err)
	}

	outputConfig := &proto.OutputConfig{}
	if err := googleproto.Unmarshal(respData, outputConfig); err != nil {
		return nil, fmt.Errorf("failed to parse output config: %w", err)
	}

	header := http.Header{}
	header.Add("x-goog-api-key", outputConfig.GetApiKey())

	dialer := &websocket.Dialer{
		NetDial: func(network, addr string) (net.Conn, error) {
			return net.Dial(network, addr)
		},
		// The harness is always local; never route it through a proxy.
	}
	var ws *websocket.Conn
	var dialErr error
	for attempt := 0; attempt < 8 && ws == nil; attempt++ {
		for _, host := range []string{"localhost", "127.0.0.1"} {
			wsURL := fmt.Sprintf("ws://%s:%d/", host, outputConfig.GetPort())
			ws, _, dialErr = dialer.DialContext(ctx, wsURL, header)
			if dialErr == nil {
				break
			}
			ws = nil
		}
		if ws == nil {
			time.Sleep(100 * time.Millisecond << attempt)
		}
	}
	if ws == nil {
		_ = cmd.Process.Kill()
		return nil, fmt.Errorf("failed to connect to websocket: %w", dialErr)
	}

	hc := proto.HarnessConfig_builder{
		Models:           buildModels(s.capabilities.ImageModel),
		HarnessSideTools: buildHarnessSideTools(s.capabilities),
		AppDataDir:       googleproto.String(defaultAppDataDir()),
		CascadeId:        googleproto.String(s.conversationID),
		Workspaces:       buildWorkspaces(s.workspaces),
	}
	if si, ok := s.systemInstructions.(string); ok && si != "" {
		// Like the Python SDK, a plain string is appended to the default
		// agent system instructions rather than replacing them.
		hc.SystemInstructions = proto.SystemInstructions_builder{
			Appended: proto.AppendedSystemInstructions_builder{
				AppendedSections: []*proto.AppendedSystemInstructions_Section{
					proto.AppendedSystemInstructions_Section_builder{Content: googleproto.String(si)}.Build(),
				},
			}.Build(),
		}.Build()
	}
	if v := s.capabilities.FinishToolSchemaJSON; v != nil {
		hc.FinishToolSchemaJson = googleproto.String(*v)
	}
	if v := s.capabilities.CompactionThreshold; v != nil {
		hc.CompactionThreshold = googleproto.Uint32(uint32(*v))
	}
	if len(s.policies) > 0 {
		hc.PolicyConfig, s.dynamicPolicies = toProtoPolicyConfig(s.policies)
	}
	harnessConfig := hc.Build()

	initEvent := proto.InitializeConversationEvent_builder{Config: harnessConfig}.Build()
	initJSON, _ := protojson.Marshal(initEvent)
	if err := ws.WriteMessage(websocket.TextMessage, initJSON); err != nil {
		return nil, fmt.Errorf("failed to send init event: %w", err)
	}

	// The harness answers the init event with an InitializeConversationResponse.
	_ = ws.SetReadDeadline(time.Now().Add(60 * time.Second))
	_, rawInit, err := ws.ReadMessage()
	_ = ws.SetReadDeadline(time.Time{})
	if err != nil {
		_ = ws.Close()
		_ = cmd.Process.Kill()
		return nil, fmt.Errorf("failed to initialize conversation: %w", err)
	}
	initResp := &proto.OutputEvent{}
	if err := unmarshalOpts.Unmarshal(rawInit, initResp); err != nil {
		_ = ws.Close()
		_ = cmd.Process.Kill()
		return nil, fmt.Errorf("failed to parse initialize response: %w", err)
	}

	conn := &LocalConnection{
		cmd:       cmd,
		ws:        ws,
		stderr:    stderr,
		steps:     make(chan Step, 100),
		endResp:   make(chan struct{}, 1),
		cascadeID: initResp.GetInitializeConversationResponse().GetCascadeId(),
		policies:  s.dynamicPolicies,
	}
	conn.idle.Store(true)
	conn.usage.setInitial(initResp.GetInitializeConversationResponse())
	warnIfSandboxUnavailable(s.capabilities, conn.usage.sandbox)

	go conn.readLoop()
	go conn.stderrLoop()

	return conn, nil
}

func (s *LocalConnectionStrategy) Close(ctx context.Context) error {
	return nil
}

type LocalConnection struct {
	cmd    *exec.Cmd
	ws     *websocket.Conn
	stderr io.ReadCloser
	steps  chan Step
	mu     sync.Mutex
	closed bool

	cascadeID string
	policies  map[string]Policy
	usageMu   sync.RWMutex
	usage     usageTracker
	idle      atomic.Bool
	endResp   chan struct{}
}

func (c *LocalConnection) Send(ctx context.Context, prompt ContentPrimitive, options map[string]any) error {
	part, err := toProtoPart(prompt)
	if err != nil {
		return err
	}
	c.idle.Store(false)
	return c.sendEvent(proto.InputEvent_builder{
		UserInput: proto.UserInput_builder{Parts: []*proto.UserInput_Part{part}}.Build(),
	}.Build())
}

func (c *LocalConnection) sendEvent(ev *proto.InputEvent) error {
	data, err := protojson.Marshal(ev)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ws.WriteMessage(websocket.TextMessage, data)
}

func toProtoPart(p ContentPrimitive) (*proto.UserInput_Part, error) {
	var media BaseMedia
	switch v := p.(type) {
	case TextContent:
		return proto.UserInput_Part_builder{Text: googleproto.String(string(v))}.Build(), nil
	case Image:
		media = v.BaseMedia
	case Document:
		media = v.BaseMedia
	case Audio:
		media = v.BaseMedia
	case Video:
		media = v.BaseMedia
	default:
		return nil, fmt.Errorf("unsupported prompt content type: %T", p)
	}
	m := proto.UserInput_Media_builder{MimeType: googleproto.String(media.MimeType), Data: media.Data}
	if media.Description != nil {
		m.Description = googleproto.String(*media.Description)
	}
	return proto.UserInput_Part_builder{Media: m.Build()}.Build(), nil
}

func (c *LocalConnection) ReceiveSteps(ctx context.Context) (<-chan Step, error) {
	return c.steps, nil
}

func (c *LocalConnection) IsIdle() bool { return c.idle.Load() }

func (c *LocalConnection) WaitForIdle(ctx context.Context) error {
	for !c.idle.Load() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	return nil
}

func (c *LocalConnection) Close(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	// Ask the harness to shut down its session cleanly before tearing down.
	if data, err := protojson.Marshal(proto.InputEvent_builder{SessionEndRequest: googleproto.Bool(true)}.Build()); err == nil {
		c.mu.Lock()
		_ = c.ws.WriteMessage(websocket.TextMessage, data)
		c.mu.Unlock()
		select {
		case <-c.endResp:
		case <-time.After(2 * time.Second):
		}
	}
	c.mu.Lock()
	c.ws.Close()
	if c.cmd != nil && c.cmd.Process != nil {
		return c.cmd.Process.Kill()
	}
	return nil
}

func (c *LocalConnection) readLoop() {
	defer close(c.steps)
	for {
		messageType, message, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		if messageType != websocket.TextMessage {
			continue
		}

		event := &proto.OutputEvent{}
		if err := unmarshalOpts.Unmarshal(message, event); err != nil {
			continue
		}

		switch event.WhichEvent() {
		case proto.OutputEvent_StepUpdate_case:
			c.steps <- mapProtoStepToSDK(event.GetStepUpdate())
		case proto.OutputEvent_TrajectoryStateUpdate_case:
			u := event.GetTrajectoryStateUpdate()
			if u.GetParentTrajectoryId() != "" {
				continue
			}
			switch u.GetState() {
			case proto.TrajectoryStateUpdate_STATE_RUNNING:
				c.idle.Store(false)
			case proto.TrajectoryStateUpdate_STATE_FULLY_IDLE, proto.TrajectoryStateUpdate_STATE_CANCELLED:
				c.idle.Store(true)
			}
		case proto.OutputEvent_ToolCall_case:
			// Custom tools are not registered with the harness yet, so reply with
			// an error instead of leaving the harness waiting forever.
			tc := event.GetToolCall()
			_ = c.sendEvent(proto.InputEvent_builder{ToolResponse: proto.ToolResponse_builder{
				Id:           googleproto.String(tc.GetId()),
				ErrorMessage: googleproto.String(fmt.Sprintf("tool %q is not available", tc.GetName())),
			}.Build()}.Build())
		case proto.OutputEvent_CallHookRequest_case:
			// No hooks are enabled in HarnessConfig, so this is unexpected; allow.
			_ = c.sendEvent(proto.InputEvent_builder{CallHookResponse: proto.CallHookResponse_builder{
				RequestId:   googleproto.String(event.GetCallHookRequest().GetRequestId()),
				EmptyResult: &proto.EmptyResult{},
			}.Build()}.Build())
		case proto.OutputEvent_PolicyDecisionRequest_case:
			// Dynamic rules may block on user handlers, so evaluate off the read loop.
			go c.handlePolicyRequest(event.GetPolicyDecisionRequest())
		case proto.OutputEvent_UsageUpdate_case:
			c.usageMu.Lock()
			c.usage.apply(event.GetUsageUpdate())
			c.usageMu.Unlock()
		case proto.OutputEvent_SessionEndResponse_case:
			select {
			case c.endResp <- struct{}{}:
			default:
			}
		}
	}
}

var unmarshalOpts = protojson.UnmarshalOptions{DiscardUnknown: true}

func (c *LocalConnection) handlePolicyRequest(req *proto.PolicyDecisionRequest) {
	args := req.GetToolArgs()
	call := ToolCall{Name: args.GetToolName(), Args: jsonArgs(args.GetArgumentsJson())}
	if srv := args.GetServerName(); srv != "" {
		call.ServerName = &srv
	}
	outcome, reason := func() (outcome proto.PolicyEvaluationOutcome, reason string) {
		defer func() {
			if r := recover(); r != nil { // a panicking predicate/handler must fail closed
				outcome, reason = proto.PolicyEvaluationOutcome_POLICY_EVALUATION_OUTCOME_DENY, fmt.Sprintf("Policy evaluation error: %v", r)
			}
		}()
		return evaluateDynamicPolicy(c.policies, req.GetRuleId(), req.GetReason(), call)
	}()
	_ = c.sendEvent(proto.InputEvent_builder{PolicyDecisionResponse: proto.PolicyDecisionResponse_builder{
		RequestId:  googleproto.String(req.GetRequestId()),
		Outcome:    outcome.Enum(),
		DenyReason: googleproto.String(reason),
	}.Build()}.Build())
}

func buildModels(imageModel string) []*proto.ModelConfig {
	apiKey := os.Getenv("GEMINI_API_KEY")
	imageModelName := DefaultImageGenerationModel
	if imageModel != "" {
		imageModelName = imageModel
	}
	endpoint := func() *proto.GeminiAPIEndpoint {
		return proto.GeminiAPIEndpoint_builder{
			ApiKey:  googleproto.String(apiKey),
			BaseUrl: googleproto.String(os.Getenv("GOOGLE_GEMINI_BASE_URL")),
		}.Build()
	}
	return []*proto.ModelConfig{
		proto.ModelConfig_builder{
			Name:              googleproto.String(DefaultModel),
			Types:             []proto.ModelType{proto.ModelType_MODEL_TYPE_TEXT},
			GeminiApiEndpoint: endpoint(),
		}.Build(),
		proto.ModelConfig_builder{
			Name:              googleproto.String(imageModelName),
			Types:             []proto.ModelType{proto.ModelType_MODEL_TYPE_IMAGE},
			GeminiApiEndpoint: endpoint(),
		}.Build(),
	}
}

func buildWorkspaces(dirs []string) []*proto.Workspace {
	var out []*proto.Workspace
	for _, d := range dirs {
		if abs, err := filepath.Abs(d); err == nil {
			d = abs
		}
		out = append(out, proto.Workspace_builder{
			FilesystemWorkspace: proto.FilesystemWorkspace_builder{Directory: googleproto.String(filepath.ToSlash(d))}.Build(),
		}.Build())
	}
	return out
}

func defaultAppDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity")
}

func (c *LocalConnection) stderrLoop() {
	scanner := bufio.NewScanner(c.stderr)
	for scanner.Scan() {
		line := scanner.Text()
		if line != "" {
			fmt.Printf("[Harness] %s\n", line)
		}
	}
}

// CumulativeUsage implements UsageReporter.
func (c *LocalConnection) CumulativeUsage() UsageMetadata {
	c.usageMu.RLock()
	defer c.usageMu.RUnlock()
	return c.usage.cumulative
}

// TrajectoryUsages implements UsageReporter.
func (c *LocalConnection) TrajectoryUsages() map[string]UsageMetadata {
	c.usageMu.RLock()
	defer c.usageMu.RUnlock()
	out := make(map[string]UsageMetadata, len(c.usage.perTraj))
	for k, v := range c.usage.perTraj {
		out[k] = v
	}
	return out
}

// SandboxStatus implements UsageReporter.
func (c *LocalConnection) SandboxStatus() *SandboxStatus {
	c.usageMu.RLock()
	defer c.usageMu.RUnlock()
	return c.usage.sandbox
}
