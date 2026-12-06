// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0
//
// Go port of google.antigravity.connections.local.hook_router (Copyright 2026 Google LLC, Apache-2.0).

package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/qtopie/antigravity-sdk-go/proto"
	googleproto "google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// hookRouter dispatches incoming CallHookRequest messages from localharness to HookRunner.
type hookRouter struct {
	runner *HookRunner
	mu     sync.Mutex
	turn   *HookContext
}

func newHookRouter(runner *HookRunner) *hookRouter {
	return &hookRouter{runner: runner}
}

func (r *hookRouter) currentTurnContext() *HookContext {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.turn != nil {
		return r.turn
	}
	return NewHookContext(r.runner.SessionContext)
}

func (r *hookRouter) setTurnContext(ctx *HookContext) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.turn = ctx
}

func (r *hookRouter) handle(ctx context.Context, req *proto.CallHookRequest) (resp *proto.CallHookResponse) {
	b := proto.CallHookResponse_builder{
		RequestId: googleproto.String(req.GetRequestId()),
	}
	defer func() {
		if rec := recover(); rec != nil {
			b.ErrorMessage = googleproto.String(fmt.Sprintf("Hook panicked: %v", rec))
			resp = b.Build()
		}
	}()

	var err error
	switch req.GetType() {
	case proto.LifecycleHook_LIFECYCLE_HOOK_ON_SESSION_START:
		err = r.runner.DispatchSessionStart(ctx)
		if err == nil {
			b.EmptyResult = &proto.EmptyResult{}
		}
	case proto.LifecycleHook_LIFECYCLE_HOOK_ON_SESSION_END:
		err = r.runner.DispatchSessionEnd(ctx)
		if err == nil {
			b.EmptyResult = &proto.EmptyResult{}
		}
	case proto.LifecycleHook_LIFECYCLE_HOOK_PRE_TURN:
		prompt := fromProtoUserInput(req.GetPreTurnArgs().GetUserInput())
		res, turnCtx, herr := r.runner.DispatchPreTurn(ctx, prompt)
		if herr != nil {
			err = herr
			break
		}
		r.setTurnContext(turnCtx)
		ptr := proto.PreTurnResult_builder{}
		if res.Allow {
			ptr.Decision = proto.PreTurnResult_ALLOW.Enum()
		} else {
			ptr.Decision = proto.PreTurnResult_DENY.Enum()
			ptr.Reason = googleproto.String(res.Message)
		}
		b.PreTurnResult = ptr.Build()
	case proto.LifecycleHook_LIFECYCLE_HOOK_POST_TURN:
		turnCtx := r.currentTurnContext()
		err = r.runner.DispatchPostTurn(ctx, turnCtx, req.GetPostTurnArgs().GetResponseText())
		r.setTurnContext(nil)
		if err == nil {
			b.EmptyResult = &proto.EmptyResult{}
		}
	case proto.LifecycleHook_LIFECYCLE_HOOK_PRE_TOOL:
		pta := req.GetPreToolArgs()
		args := jsonArgs(pta.GetArgumentsJson())
		canonical := normalizeWirePathArgs(args)
		callID := pta.GetCallId()
		tc := ToolCall{
			Name:          pta.GetToolName(),
			Args:          args,
			StepID:        makeStepID(pta.GetTrajectoryId(), int(pta.GetStepIndex())),
			CanonicalPath: canonical,
		}
		if callID != "" {
			tc.ID = &callID
		}
		if srv := pta.GetServerName(); srv != "" {
			tc.ServerName = &srv
		}
		res, _, _, herr := r.runner.DispatchPreToolCall(ctx, r.currentTurnContext(), tc)
		if herr != nil {
			err = herr
			break
		}
		ptr := proto.PreToolResult_builder{}
		if res.Allow {
			ptr.Decision = proto.PreToolResult_ALLOW.Enum()
			if res.ModifiedArgs != nil {
				ptr.ModifiedArgs = mapToProtoStruct(res.ModifiedArgs)
			}
		} else {
			ptr.Decision = proto.PreToolResult_DENY.Enum()
			ptr.Reason = googleproto.String(res.Message)
		}
		b.PreToolResult = ptr.Build()
	case proto.LifecycleHook_LIFECYCLE_HOOK_POST_TOOL:
		pta := req.GetPostToolArgs()
		callID := pta.GetCallId()
		tr := ToolResult{
			Name: pta.GetToolName(),
		}
		if callID != "" {
			tr.ID = &callID
		}
		if pta.GetError() != "" {
			e := pta.GetError()
			tr.Error = &e
		} else if pta.GetResult() != "" {
			var v any
			if json.Unmarshal([]byte(pta.GetResult()), &v) == nil {
				tr.Result = v
			} else {
				tr.Result = pta.GetResult()
			}
		}
		opCtx := NewHookContext(r.currentTurnContext())
		err = r.runner.DispatchPostToolCall(ctx, opCtx, tr)
		if err == nil {
			b.EmptyResult = &proto.EmptyResult{}
		}
	case proto.LifecycleHook_LIFECYCLE_HOOK_ON_TOOL_ERROR:
		ote := req.GetOnToolErrorArgs()
		msg := ote.GetErrorMessage()
		if msg == "" {
			msg = "Tool failed"
		}
		opCtx := NewHookContext(r.currentTurnContext())
		res, val, herr := r.runner.DispatchOnToolError(ctx, opCtx, errors.New(msg))
		if herr != nil {
			err = herr
			break
		}
		if s, ok := val.(string); res.Allow && ok && s != "" {
			b.OnToolErrorResult = proto.OnToolErrorResult_builder{
				CustomErrorMessage: googleproto.String(s),
			}.Build()
		} else {
			b.EmptyResult = &proto.EmptyResult{}
		}
	case proto.LifecycleHook_LIFECYCLE_HOOK_ON_COMPACTION:
		oca := req.GetOnCompactionArgs()
		summary := oca.GetSummary()
		if summary == "" {
			summary = "Context compaction"
		}
		stepObj := Step{
			ID:           makeStepID(oca.GetTrajectoryId(), int(oca.GetStepIndex())),
			Type:         StepTypeCompaction,
			Status:       StepStatusDone,
			Source:       StepSourceSystem,
			Target:       StepTargetUser,
			Content:      summary,
			TrajectoryID: oca.GetTrajectoryId(),
			StepIndex:    int(oca.GetStepIndex()),
		}
		err = r.runner.DispatchCompaction(ctx, r.currentTurnContext(), stepObj)
		if err == nil {
			b.EmptyResult = &proto.EmptyResult{}
		}
	case proto.LifecycleHook_LIFECYCLE_HOOK_STOP:
		sa := req.GetStopArgs()
		stopArgs := StopArgs{
			ResponseText:      sa.GetResponseText(),
			TrajectoryID:      sa.GetTrajectoryId(),
			ContinuationCount: int(sa.GetContinuationCount()),
			StopReason:        sa.GetStopReason().String(),
			ErrorMessage:      sa.GetErrorMessage(),
		}
		res, herr := r.runner.DispatchStop(ctx, r.currentTurnContext(), stopArgs)
		if herr != nil {
			err = herr
			break
		}
		sr := proto.StopResult_builder{}
		if res.Decision == StopDecisionContinue {
			sr.Decision = proto.StopResult_CONTINUE.Enum()
			sr.Reason = googleproto.String(res.Reason)
		} else {
			r.setTurnContext(nil)
			sr.Decision = proto.StopResult_ALLOW_STOP.Enum()
		}
		b.StopResult = sr.Build()
	default:
		b.EmptyResult = &proto.EmptyResult{}
	}

	if err != nil {
		b.ErrorMessage = googleproto.String(fmt.Sprintf("Hook failed: %v", err))
	}
	return b.Build()
}

func fromProtoUserInput(ui *proto.UserInput) ContentPrimitive {
	if ui == nil {
		return TextContent("")
	}
	for _, part := range ui.GetParts() {
		switch part.WhichPart() {
		case proto.UserInput_Part_Text_case:
			return TextContent(part.GetText())
		case proto.UserInput_Part_Media_case:
			m := part.GetMedia()
			var desc *string
			if m.HasDescription() {
				d := m.GetDescription()
				desc = &d
			}
			base := BaseMedia{Data: m.GetData(), MimeType: m.GetMimeType(), Description: desc}
			switch {
			case strings.HasPrefix(base.MimeType, "image/"):
				return Image{base}
			case strings.HasPrefix(base.MimeType, "audio/"):
				return Audio{base}
			case strings.HasPrefix(base.MimeType, "video/"):
				return Video{base}
			default:
				return Document{base}
			}
		}
	}
	return TextContent("")
}

func normalizeWirePathArgs(args map[string]any) *string {
	var canonical *string
	for _, k := range wirePathKeys {
		if v, ok := args[k].(string); ok && v != "" {
			n := normalizeWirePath(v)
			args[k] = n
			if canonical == nil {
				canonical = &n
			}
		}
	}
	return canonical
}

func mapToProtoStruct(m map[string]any) *proto.Struct {
	fields := make([]*proto.Field, 0, len(m))
	for k, v := range m {
		name := k
		fields = append(fields, &proto.Field{
			Name:  &name,
			Value: anyToProtoValue(v),
		})
	}
	return &proto.Struct{Fields: fields}
}

func anyToProtoValue(v any) *proto.Value {
	if v == nil {
		return &proto.Value{Kind: &proto.Value_NullValue{NullValue: structpb.NullValue_NULL_VALUE}}
	}
	switch x := v.(type) {
	case bool:
		return &proto.Value{Kind: &proto.Value_BoolValue{BoolValue: x}}
	case string:
		return &proto.Value{Kind: &proto.Value_StringValue{StringValue: x}}
	case int:
		return &proto.Value{Kind: &proto.Value_NumberValue{NumberValue: float64(x)}}
	case int64:
		return &proto.Value{Kind: &proto.Value_NumberValue{NumberValue: float64(x)}}
	case float64:
		return &proto.Value{Kind: &proto.Value_NumberValue{NumberValue: x}}
	case map[string]any:
		return &proto.Value{Kind: &proto.Value_StructValue{StructValue: mapToProtoStruct(x)}}
	case []any:
		vals := make([]*proto.Value, len(x))
		for i, item := range x {
			vals[i] = anyToProtoValue(item)
		}
		return &proto.Value{Kind: &proto.Value_ListValue{ListValue: &proto.ListValue{Values: vals}}}
	default:
		b, _ := json.Marshal(x)
		return &proto.Value{Kind: &proto.Value_StringValue{StringValue: string(b)}}
	}
}
