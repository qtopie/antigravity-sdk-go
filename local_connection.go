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
	binaryPath              string
	toolRunner              *ToolRunner
	hookRunner              *HookRunner
	geminiConfig            GeminiConfig
	systemInstructions      any
	capabilities            CapabilitiesConfig
	conversationID          string
	sessionContinuationMode SessionContinuationMode
	saveDir                 string
	appDataDir              string
	workspaces              []string
	model                   string
	thinkingLevel           ThinkingLevel
	apiKey                  string
	baseURL                 string
	vertex                  bool
	project                 string
	location                string
	env                     map[string]string
	mcpServers              []*proto.McpServerConfig
	retryConfig             *RetryConfig
	budgetConfig            *BudgetConfig
	compactionConfig        *CompactionConfig
	skillsPaths             []string
	inlineSkills            []InlineSkill
	subagents               []SubagentConfig
	rulesFilenames          []string
	useGemmaEndpoint        bool
	policies                []Policy
	dynamicPolicies         map[string]Policy
	configErr               error
}

// NewLocalOpenAIConnectionStrategy creates a strategy targeting an external OpenAI-compatible
// local server (such as Ollama or LM Studio) via GemmaEndpoint. BaseURL is required.
func NewLocalOpenAIConnectionStrategy(config AgentConfig) *LocalConnectionStrategy {
	s := NewLocalConnectionStrategy(config)
	s.useGemmaEndpoint = true
	if s.configErr == nil && s.baseURL == "" && lookupEnv(s.env, "GOOGLE_GEMINI_BASE_URL") == "" {
		s.configErr = fmt.Errorf("LocalOpenAIConnectionStrategy requires a non-empty BaseURL")
	}
	return s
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

	workspaces := config.Workspaces
	if len(workspaces) == 0 {
		workspaces = []string{"."}
	}
	saveDir := config.SaveDir
	if saveDir == "" {
		saveDir = filepath.Join(os.TempDir(), "antigravity")
	}
	appDataDir := config.AppDataDir
	if appDataDir == "" {
		appDataDir = defaultAppDataDir()
	}

	var envCopy map[string]string
	if config.Env != nil {
		envCopy = make(map[string]string, len(config.Env))
		for k, v := range config.Env {
			envCopy[k] = v
		}
	}

	vertex := config.Vertex
	if !vertex {
		v1 := lookupEnv(envCopy, "GOOGLE_GENAI_USE_VERTEXAI")
		v2 := lookupEnv(envCopy, "GOOGLE_GENAI_USE_ENTERPRISE")
		vertex = v1 == "true" || v1 == "1" || v1 == "TRUE" || v2 == "true" || v2 == "1" || v2 == "TRUE"
	}

	if config.ResponseSchema != nil && config.Capabilities.FinishToolSchemaJSON == nil {
		config.Capabilities.FinishToolSchemaJSON = config.ResponseSchema
	}

	strategy := &LocalConnectionStrategy{
		binaryPath:              binaryPath,
		geminiConfig:            GeminiConfig{},
		systemInstructions:      config.SystemInstructions,
		capabilities:            config.Capabilities,
		conversationID:          config.ConversationID,
		sessionContinuationMode: config.SessionContinuationMode,
		saveDir:                 saveDir,
		appDataDir:              appDataDir,
		workspaces:              workspaces,
		model:                   config.Model,
		thinkingLevel:           config.ThinkingLevel,
		apiKey:                  config.APIKey,
		baseURL:                 config.BaseURL,
		vertex:                  vertex,
		project:                 config.Project,
		location:                config.Location,
		env:                     envCopy,
		retryConfig:             config.RetryConfig,
		budgetConfig:            config.BudgetConfig,
		compactionConfig:        config.CompactionConfig,
		skillsPaths:             config.SkillsPaths,
		inlineSkills:            config.InlineSkills,
		subagents:               config.Subagents,
		rulesFilenames:          config.RulesFilenames,
	}

	if config.AppDataDir != "" && !filepath.IsAbs(config.AppDataDir) {
		strategy.configErr = fmt.Errorf("app_data_dir must be an absolute path, got %q", config.AppDataDir)
	}
	if strategy.configErr == nil && len(config.InlineSkills) > 0 && len(config.SkillsPaths) > 0 {
		strategy.configErr = fmt.Errorf("combining InlineSkills and SkillsPaths is not supported by LocalHarness")
	}
	if strategy.configErr == nil {
		strategy.configErr = validateSubagentConfig(config.Capabilities, config.Subagents)
	}

	if strategy.configErr == nil && len(config.MCPServers) > 0 {
		strategy.mcpServers, strategy.configErr = toProtoMcpServers(config.MCPServers)
	}

	if strategy.configErr == nil && len(config.Tools) > 0 {
		strategy.toolRunner, strategy.configErr = BuildToolRunner(config.Tools)
	}
	if strategy.configErr == nil && len(config.Hooks) > 0 {
		strategy.hookRunner, strategy.configErr = BuildHookRunner(config.Hooks)
	}

	// Like the Python LocalAgentConfig, a nil policy list defaults to ConfirmRunCommand
	// (run_command denied, everything else allowed); an explicit empty list disables policies.
	if strategy.configErr == nil {
		if config.Policies == nil {
			strategy.policies = ConfirmRunCommand(nil)
		} else {
			strategy.policies, strategy.configErr = FlattenPolicies(config.Policies)
		}
	}
	return strategy
}

func (s *LocalConnectionStrategy) Connect(ctx context.Context) (Connection, error) {
	if s.configErr != nil {
		return nil, fmt.Errorf("invalid agent config: %w", s.configErr)
	}
	cmd := exec.CommandContext(ctx, s.binaryPath)
	configureProcessGroup(cmd)
	if len(s.env) > 0 {
		merged := os.Environ()
		for k, v := range s.env {
			merged = append(merged, k+"="+v)
		}
		cmd.Env = merged
	}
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
		Env: s.env,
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
		_ = killProcessTree(cmd)
		return nil, fmt.Errorf("failed to connect to websocket: %w", dialErr)
	}

	hc := proto.HarnessConfig_builder{
		Models:                  s.buildModels(),
		HarnessSideTools:        buildHarnessSideTools(s.capabilities),
		AppDataDir:              googleproto.String(s.appDataDir),
		CascadeId:               googleproto.String(s.conversationID),
		SessionContinuationMode: toProtoSessionContinuationMode(s.sessionContinuationMode).Enum(),
		Workspaces:              buildWorkspaces(s.workspaces),
		SkillsPaths:             s.skillsPaths,
		McpServers:              s.mcpServers,
		AgentBehavior:           toProtoAgentBehavior(s.capabilities.AgentBehavior).Enum(),
	}
	if siPB := toProtoSystemInstructions(s.systemInstructions); siPB != nil {
		hc.SystemInstructions = siPB
	}
	if scPB := buildSkillsConfigProto(s.inlineSkills); scPB != nil {
		hc.SkillsConfig = scPB
	}
	if len(s.rulesFilenames) > 0 {
		hc.RulesConfig = proto.RulesConfig_builder{Filenames: s.rulesFilenames}.Build()
	}
	if len(s.subagents) > 0 {
		customAgents, err := buildCustomSubagentsProtos(s.subagents, s.toolRunner)
		if err != nil {
			_ = ws.Close()
			_ = killProcessTree(cmd)
			return nil, fmt.Errorf("invalid subagent config: %w", err)
		}
		hc.CustomSubagents = customAgents
	}
	if v := s.capabilities.FinishToolSchemaJSON; v != nil {
		hc.FinishToolSchemaJson = googleproto.String(*v)
	}
	if compProto, legacyThreshold := buildCompactionConfigProto(s.compactionConfig, s.capabilities); compProto != nil {
		hc.CompactionConfig = compProto
		if legacyThreshold > 0 {
			hc.CompactionThreshold = googleproto.Uint32(legacyThreshold)
		}
	}
	if r := buildRetryConfigProto(s.retryConfig); r != nil {
		hc.RetryConfig = r
	}
	if b := buildBudgetConfigProto(s.budgetConfig); b != nil {
		hc.BudgetConfig = b
	}
	if t := buildToolOutputTruncationProto(s.capabilities.ToolOutputTruncation); t != nil {
		hc.ToolOutputTruncation = t
	}
	if v := s.capabilities.MCPMaxOutputBytes; v != nil {
		hc.McpMaxOutputBytes = googleproto.Int32(*v)
	}
	if len(s.policies) > 0 {
		hc.PolicyConfig, s.dynamicPolicies = toProtoPolicyConfig(s.policies)
	}
	if s.toolRunner != nil {
		hc.Tools = s.toolRunner.ProtoTools()
	}
	if s.hookRunner != nil {
		hc.EnabledHooks = s.hookRunner.EnabledLifecycleHooks()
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
		_ = killProcessTree(cmd)
		return nil, fmt.Errorf("failed to initialize conversation: %w", err)
	}
	initResp := &proto.OutputEvent{}
	if err := unmarshalOpts.Unmarshal(rawInit, initResp); err != nil {
		_ = ws.Close()
		_ = killProcessTree(cmd)
		return nil, fmt.Errorf("failed to parse initialize response: %w", err)
	}

	var hr *hookRouter
	if s.hookRunner != nil {
		hr = newHookRouter(s.hookRunner)
	}
	conn := &LocalConnection{
		cmd:        cmd,
		ws:         ws,
		stderr:     stderr,
		steps:      make(chan Step, 100),
		endResp:    make(chan struct{}, 1),
		cascadeID:  initResp.GetInitializeConversationResponse().GetCascadeId(),
		policies:   s.dynamicPolicies,
		toolRunner: s.toolRunner,
		hookRouter: hr,
	}
	if s.toolRunner != nil {
		s.toolRunner.SetContext(NewToolContext(conn))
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

	cascadeID  string
	policies   map[string]Policy
	toolRunner *ToolRunner
	hookRouter *hookRouter
	usageMu    sync.RWMutex
	usage      usageTracker
	idle       atomic.Bool
	endResp    chan struct{}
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

// SendTriggerNotification pushes an automated trigger message to the harness.
func (c *LocalConnection) SendTriggerNotification(ctx context.Context, content string) error {
	return c.sendEvent(proto.InputEvent_builder{
		AutomatedTrigger: googleproto.String(content),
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
	err := killProcessTree(c.cmd)
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Wait()
	}
	return err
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
			su := event.GetStepUpdate()
			c.steps <- mapProtoStepToSDK(su)
			if su.HasQuestionsRequest() && su.GetState() == proto.StepUpdate_STATE_WAITING_FOR_USER {
				go c.handleQuestionRequest(su)
			}
			if su.HasToolConfirmationRequest() && su.GetState() == proto.StepUpdate_STATE_WAITING_FOR_USER {
				go c.handleToolConfirmationRequest(su)
			}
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
			go c.handleToolCall(event.GetToolCall())
		case proto.OutputEvent_CallHookRequest_case:
			go c.handleCallHook(event.GetCallHookRequest())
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

func (c *LocalConnection) handleToolCall(tc *proto.ToolCall) {
	id := tc.GetId()
	name := tc.GetName()
	args := jsonArgs(tc.GetArgumentsJson())

	if c.toolRunner == nil {
		_ = c.sendEvent(proto.InputEvent_builder{ToolResponse: proto.ToolResponse_builder{
			Id:           googleproto.String(id),
			ErrorMessage: googleproto.String(fmt.Sprintf("tool %q is not available", name)),
		}.Build()}.Build())
		return
	}

	sdkTC := ToolCall{ID: &id, Name: name, Args: args}
	activeStep := Step{
		ID:           id,
		StepIndex:    1,
		TrajectoryID: tc.GetTrajectoryId(),
		Type:         StepTypeToolCall,
		Source:       StepSourceModel,
		Target:       StepTargetEnvironment,
		Status:       StepStatusActive,
		ToolCalls:    []ToolCall{sdkTC},
	}
	c.steps <- activeStep

	res, err := func() (res any, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("tool %q panicked: %v", name, r)
			}
		}()
		return c.toolRunner.Execute(context.Background(), name, args)
	}()

	doneStep := activeStep
	respB := proto.ToolResponse_builder{Id: googleproto.String(id)}
	if err != nil {
		doneStep.Status = StepStatusError
		doneStep.Error = err.Error()
		respB.ErrorMessage = googleproto.String(err.Error())
	} else {
		doneStep.Status = StepStatusDone
		jsonStr, jerr := toolResultToJSON(res)
		if jerr != nil {
			doneStep.Status = StepStatusError
			doneStep.Error = jerr.Error()
			respB.ErrorMessage = googleproto.String(jerr.Error())
		} else {
			doneStep.Content = jsonStr
			respB.ResponseJson = googleproto.String(jsonStr)
		}
	}
	c.steps <- doneStep
	_ = c.sendEvent(proto.InputEvent_builder{ToolResponse: respB.Build()}.Build())
}

func (c *LocalConnection) handleCallHook(req *proto.CallHookRequest) {
	if c.hookRouter == nil {
		_ = c.sendEvent(proto.InputEvent_builder{CallHookResponse: proto.CallHookResponse_builder{
			RequestId:   googleproto.String(req.GetRequestId()),
			EmptyResult: &proto.EmptyResult{},
		}.Build()}.Build())
		return
	}
	resp := c.hookRouter.handle(context.Background(), req)
	_ = c.sendEvent(proto.InputEvent_builder{CallHookResponse: resp}.Build())
}

func (c *LocalConnection) handleQuestionRequest(su *proto.StepUpdate) {
	qs := su.GetQuestionsRequest().GetQuestions()
	var entries []AskQuestionEntry
	var origIndices []int
	for i, uq := range qs {
		if uq.HasMultipleChoice() {
			mc := uq.GetMultipleChoice()
			opts := make([]AskQuestionOption, 0, len(mc.GetChoices()))
			for j, ch := range mc.GetChoices() {
				opts = append(opts, AskQuestionOption{ID: fmt.Sprintf("%d", j+1), Text: ch})
			}
			entries = append(entries, AskQuestionEntry{
				Question:      mc.GetQuestion(),
				Options:       opts,
				IsMultiSelect: mc.GetIsMultiSelect(),
			})
			origIndices = append(origIndices, i)
		}
	}

	answers := make([]*proto.UserQuestionAnswer, len(qs))
	for i := range answers {
		answers[i] = proto.UserQuestionAnswer_builder{Unanswered: googleproto.Bool(true)}.Build()
	}

	var cancelled bool
	if c.hookRouter != nil && len(entries) > 0 {
		res, ok, err := c.hookRouter.runner.DispatchInteraction(context.Background(), c.hookRouter.currentTurnContext(), AskQuestionInteractionSpec{Questions: entries})
		if err == nil && ok {
			cancelled = res.Cancelled
			if !cancelled {
				for k, r := range res.Responses {
					if k >= len(origIndices) {
						break
					}
					idx := origIndices[k]
					if r.Skipped {
						answers[idx] = proto.UserQuestionAnswer_builder{Unanswered: googleproto.Bool(true)}.Build()
						continue
					}
					var choiceIdxs []int32
					for _, oid := range r.SelectedOptionIDs {
						var n int32
						if _, err := fmt.Sscanf(oid, "%d", &n); err == nil && n > 0 {
							choiceIdxs = append(choiceIdxs, n-1)
						}
					}
					answers[idx] = proto.UserQuestionAnswer_builder{
						MultipleChoiceAnswer: proto.MultipleChoiceAnswer_builder{
							SelectedChoiceIndices: choiceIdxs,
							FreeformResponse:      googleproto.String(r.FreeformResponse),
						}.Build(),
					}.Build()
				}
			}
		}
	}

	qb := proto.UserQuestionsResponse_builder{
		TrajectoryId: googleproto.String(su.GetTrajectoryId()),
		StepIndex:    googleproto.Uint32(su.GetStepIndex()),
	}
	if cancelled {
		qb.Cancelled = googleproto.Bool(true)
	} else {
		qb.Response = proto.UserQuestionsResponse_QuestionsResponse_builder{Answers: answers}.Build()
	}
	_ = c.sendEvent(proto.InputEvent_builder{QuestionResponse: qb.Build()}.Build())
}

func (c *LocalConnection) handleToolConfirmationRequest(su *proto.StepUpdate) {
	_ = c.sendEvent(proto.InputEvent_builder{
		ToolConfirmation: proto.ToolConfirmation_builder{
			TrajectoryId: googleproto.String(su.GetTrajectoryId()),
			StepIndex:    googleproto.Uint32(su.GetStepIndex()),
			Accepted:     googleproto.Bool(true),
		}.Build(),
	}.Build())
}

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

func lookupEnv(override map[string]string, key string) string {
	if override != nil {
		if v, ok := override[key]; ok {
			return v
		}
	}
	return os.Getenv(key)
}

func toProtoSessionContinuationMode(m SessionContinuationMode) proto.HarnessConfig_SessionContinuationMode {
	switch m {
	case SessionContinuationModeResume:
		return proto.HarnessConfig_RESUME
	case SessionContinuationModeCreateOrResume:
		return proto.HarnessConfig_CREATE_OR_RESUME
	case SessionContinuationModeCreateOnly:
		return proto.HarnessConfig_CREATE_ONLY
	default:
		return proto.HarnessConfig_SESSION_CONTINUATION_MODE_UNSPECIFIED
	}
}

func (s *LocalConnectionStrategy) buildModels() []*proto.ModelConfig {
	apiKey := s.apiKey
	if apiKey == "" {
		apiKey = lookupEnv(s.env, "GEMINI_API_KEY")
	}
	baseURL := s.baseURL
	if baseURL == "" {
		baseURL = lookupEnv(s.env, "GOOGLE_GEMINI_BASE_URL")
	}
	textModelName := s.model
	if textModelName == "" {
		textModelName = DefaultModel
	}
	imageModelName := s.capabilities.ImageModel
	if imageModelName == "" {
		imageModelName = DefaultImageGenerationModel
	}

	var opts *proto.GeminiModelOptions
	if s.thinkingLevel != "" {
		opts = proto.GeminiModelOptions_builder{
			ThinkingLevel: googleproto.String(string(s.thinkingLevel)),
		}.Build()
	}

	buildTextCfg := func(name string, mt proto.ModelType) *proto.ModelConfig {
		b := proto.ModelConfig_builder{
			Name:  googleproto.String(name),
			Types: []proto.ModelType{mt},
		}
		if s.useGemmaEndpoint {
			b.GemmaEndpoint = proto.GemmaEndpoint_builder{
				BaseUrl: googleproto.String(baseURL),
			}.Build()
		} else if s.vertex {
			vb := proto.VertexEndpoint_builder{
				BaseUrl:  googleproto.String(baseURL),
				Project:  googleproto.String(s.project),
				Location: googleproto.String(s.location),
				ApiKey:   googleproto.String(apiKey),
			}
			if mt == proto.ModelType_MODEL_TYPE_TEXT && opts != nil {
				vb.Options = opts
			}
			b.VertexEndpoint = vb.Build()
		} else {
			gb := proto.GeminiAPIEndpoint_builder{
				ApiKey:  googleproto.String(apiKey),
				BaseUrl: googleproto.String(baseURL),
			}
			if mt == proto.ModelType_MODEL_TYPE_TEXT && opts != nil {
				gb.Options = opts
			}
			b.GeminiApiEndpoint = gb.Build()
		}
		return b.Build()
	}

	return []*proto.ModelConfig{
		buildTextCfg(textModelName, proto.ModelType_MODEL_TYPE_TEXT),
		buildTextCfg(imageModelName, proto.ModelType_MODEL_TYPE_IMAGE),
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
