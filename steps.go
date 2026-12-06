// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0
//
// Go port of LocalConnectionStep.from_dict in the Google Antigravity Python SDK
// (Copyright 2026 Google LLC, Apache-2.0).

package antigravity

import (
	"encoding/json"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/qtopie/antigravity-sdk-go/proto"
	"google.golang.org/protobuf/encoding/protojson"
	googleproto "google.golang.org/protobuf/proto"
)

// wirePathKeys carry file:/// or cns:// URIs that must become plain paths.
var wirePathKeys = []string{"path", "file_path", "directory_path", "TargetFile", "output_path", "script_path", "ScriptPath"}

// normalizeWirePath turns wire-format URIs into clean absolute filesystem paths.
func normalizeWirePath(p string) string {
	if p == "" {
		return p
	}
	u, err := url.Parse(p)
	if err == nil {
		switch u.Scheme {
		case "file":
			return filepath.Clean(u.Path)
		case "cns":
			sub := path.Clean("/" + strings.TrimLeft(u.Host+u.Path, "/"))
			if sub == "/" {
				return "/cns"
			}
			return "/cns" + sub
		case "":
			return filepath.Clean(p)
		}
	}
	return p // Windows drive paths etc. are returned as-is.
}

func makeStepID(trajectoryID string, stepIndex int) string {
	if trajectoryID != "" {
		return trajectoryID + ":" + itoa(stepIndex)
	}
	return itoa(stepIndex)
}

func itoa(i int) string { return strconv.Itoa(i) }

// stepAction describes one StepUpdate action field that is surfaced as a builtin tool call.
type stepAction struct {
	sdkName BuiltinTool
	msg     func(*proto.StepUpdate) googleproto.Message // nil when the field is unset
}

// stepActions follows the Python PROTO_FIELD_TO_SDK_NAME order.
var stepActions = []stepAction{
	{BuiltinToolCreateFile, func(s *proto.StepUpdate) googleproto.Message { return nilIf(s.HasCreateFile(), s.GetCreateFile()) }},
	{BuiltinToolEditFile, func(s *proto.StepUpdate) googleproto.Message { return nilIf(s.HasEditFile(), s.GetEditFile()) }},
	{BuiltinToolFindFile, func(s *proto.StepUpdate) googleproto.Message { return nilIf(s.HasFindFile(), s.GetFindFile()) }},
	{BuiltinToolListDir, func(s *proto.StepUpdate) googleproto.Message {
		return nilIf(s.HasListDirectory(), s.GetListDirectory())
	}},
	{BuiltinToolRunCommand, func(s *proto.StepUpdate) googleproto.Message { return nilIf(s.HasRunCommand(), s.GetRunCommand()) }},
	{BuiltinToolSearchDir, func(s *proto.StepUpdate) googleproto.Message {
		return nilIf(s.HasSearchDirectory(), s.GetSearchDirectory())
	}},
	{BuiltinToolViewFile, func(s *proto.StepUpdate) googleproto.Message { return nilIf(s.HasViewFile(), s.GetViewFile()) }},
	{BuiltinToolInvokeSubagent, func(s *proto.StepUpdate) googleproto.Message {
		return nilIf(s.HasInvokeSubagent(), s.GetInvokeSubagent())
	}},
	{BuiltinToolRunWorkflow, func(s *proto.StepUpdate) googleproto.Message { return nilIf(s.HasRunWorkflow(), s.GetRunWorkflow()) }},
	{BuiltinToolGenerateImage, func(s *proto.StepUpdate) googleproto.Message {
		return nilIf(s.HasGenerateImage(), s.GetGenerateImage())
	}},
	{BuiltinToolSearchWeb, func(s *proto.StepUpdate) googleproto.Message { return nilIf(s.HasSearchWeb(), s.GetSearchWeb()) }},
	{BuiltinToolReadURLContent, func(s *proto.StepUpdate) googleproto.Message {
		return nilIf(s.HasReadUrlContent(), s.GetReadUrlContent())
	}},
	{BuiltinToolFinish, func(s *proto.StepUpdate) googleproto.Message { return nilIf(s.HasFinish(), s.GetFinish()) }},
	{"skill_lookup", func(s *proto.StepUpdate) googleproto.Message { return nilIf(s.HasSkillLookup(), s.GetSkillLookup()) }},
}

func nilIf(has bool, m googleproto.Message) googleproto.Message {
	if !has {
		return nil
	}
	return m
}

var protoNamesJSON = protojson.MarshalOptions{UseProtoNames: true}

// messageToArgs converts a proto message to a generic map keyed by proto field names.
func messageToArgs(m googleproto.Message) map[string]any {
	args := map[string]any{}
	if m == nil {
		return args
	}
	if b, err := protoNamesJSON.Marshal(m); err == nil {
		_ = json.Unmarshal(b, &args)
	}
	return args
}

func jsonArgs(s string) map[string]any {
	args := map[string]any{}
	if strings.TrimSpace(s) != "" {
		var parsed map[string]any
		if json.Unmarshal([]byte(s), &parsed) == nil && parsed != nil {
			return parsed
		}
	}
	return args
}

// extractToolCalls finds the builtin / MCP / custom tool payload of a step.
func extractToolCall(pb *proto.StepUpdate, stepID string) (ToolCall, bool) {
	var (
		name   string
		args   = map[string]any{}
		id     string
		server *string
	)
	for _, a := range stepActions {
		if m := a.msg(pb); m != nil {
			name, args = string(a.sdkName), messageToArgs(m)
			break
		}
	}
	switch {
	case name != "":
		if name == string(BuiltinToolRunWorkflow) {
			// Only the request-side fields are tool arguments; output is progress.
			filtered := map[string]any{}
			for _, k := range []string{"script_path", "script", "description"} {
				if v, ok := args[k]; ok {
					filtered[k] = v
				}
			}
			args = filtered
		}
	case pb.HasMcpTool():
		mcp := pb.GetMcpTool()
		name, args = mcp.GetToolName(), jsonArgs(mcp.GetArgumentsJson())
		srv := mcp.GetServerName()
		server = &srv
	case pb.HasCustomTool():
		tc := pb.GetCustomTool().GetToolCall()
		name, id, args = tc.GetName(), tc.GetId(), jsonArgs(tc.GetArgumentsJson())
	}
	if name == "" {
		return ToolCall{}, false
	}
	var canonical *string
	for _, k := range wirePathKeys {
		if v, ok := args[k].(string); ok {
			n := normalizeWirePath(v)
			args[k] = n
			canonical = &n
		}
	}
	if id == "" {
		id = stepID
	}
	return ToolCall{Name: name, Args: args, ID: &id, StepID: stepID, CanonicalPath: canonical, ServerName: server}, true
}

func mapProtoStepToSDK(pb *proto.StepUpdate) Step {
	id := makeStepID(pb.GetTrajectoryId(), int(pb.GetStepIndex()))
	s := Step{
		ID:                 id,
		TrajectoryID:       pb.GetTrajectoryId(),
		ParentTrajectoryID: pb.GetParentTrajectoryId(),
		StepIndex:          int(pb.GetStepIndex()),
		Content:            pb.GetText(),
		ContentDelta:       pb.GetTextDelta(),
		Thinking:           pb.GetThinking(),
		ThinkingDelta:      pb.GetThinkingDelta(),
		Error:              pb.GetErrorMessage(),
		Type:               StepTypeUnknown,
	}
	if pb.HasError() {
		if msg := pb.GetError().GetErrorMessage(); msg != "" {
			s.Error = msg
		}
		s.HTTPCode = int(pb.GetError().GetHttpCode())
	}

	tc, hasTool := extractToolCall(pb, id)
	if hasTool {
		s.ToolCalls = []ToolCall{tc}
	}

	switch {
	case pb.HasCompaction():
		s.Type = StepTypeCompaction
	case pb.HasFinish():
		s.Type = StepTypeFinish
		if out := pb.GetFinish().GetOutputString(); out != "" {
			var v any
			if json.Unmarshal([]byte(out), &v) == nil {
				s.StructuredOutput = v
			}
		}
	case hasTool:
		s.Type = StepTypeToolCall
	case pb.GetText() != "":
		s.Type = StepTypeTextResponse
	case pb.GetThinking() != "":
		s.Type = StepTypeThinking
	}

	switch pb.GetSource() {
	case proto.StepUpdate_SOURCE_SYSTEM:
		s.Source = StepSourceSystem
	case proto.StepUpdate_SOURCE_USER:
		s.Source = StepSourceUser
	case proto.StepUpdate_SOURCE_MODEL:
		s.Source = StepSourceModel
	default:
		s.Source = StepSourceUnknown
	}

	switch pb.GetTarget() {
	case proto.StepUpdate_TARGET_USER:
		s.Target = StepTargetUser
	case proto.StepUpdate_TARGET_MODEL:
		s.Target = StepTargetModel
	case proto.StepUpdate_TARGET_ENVIRONMENT:
		s.Target = StepTargetEnvironment
	default:
		s.Target = StepTargetUnknown
	}

	switch pb.GetState() {
	case proto.StepUpdate_STATE_ACTIVE:
		s.Status = StepStatusActive
	case proto.StepUpdate_STATE_DONE:
		s.Status = StepStatusDone
	case proto.StepUpdate_STATE_WAITING_FOR_USER:
		s.Status = StepStatusWaitingForUser
	case proto.StepUpdate_STATE_ERROR:
		s.Status = StepStatusError
	default:
		s.Status = StepStatusUnknown
	}

	complete := s.Source == StepSourceModel && s.Status == StepStatusDone &&
		pb.GetText() != "" && s.Target == StepTargetUser
	s.IsCompleteResponse = &complete
	return s
}
