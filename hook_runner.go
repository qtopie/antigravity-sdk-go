// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0
//
// This file is part of antigravity-sdk-go, a Go port of the Google Antigravity
// Python SDK (https://github.com/google-antigravity/antigravity-sdk-python), which is
// licensed under the Apache License 2.0. This port is an independent community
// contribution and is NOT affiliated with or endorsed by Google LLC.
//
// Original Python SDK: Copyright 2026 Google LLC, Apache-2.0 License.
package antigravity

import (
	"context"
	"fmt"

	"github.com/qtopie/antigravity-sdk-go/proto"
)

type HookRunner struct {
	SessionContext *HookContext

	OnSessionStartHooks    []OnSessionStartHook
	OnSessionEndHooks      []OnSessionEndHook
	PreTurnHooks           []PreTurnHook
	PostTurnHooks          []PostTurnHook
	PreToolCallDecideHooks []PreToolCallDecideHook
	PostToolCallHooks      []PostToolCallHook
	OnToolErrorHooks       []OnToolErrorHook
	OnInteractionHooks     []OnInteractionHook
	OnCompactionHooks      []OnCompactionHook
	StopHooks              []StopHook
}

func NewHookRunner() *HookRunner {
	return &HookRunner{
		SessionContext: NewHookContext(nil),
	}
}

// BuildHookRunner constructs a HookRunner from AgentConfig.Hooks.
func BuildHookRunner(hooks []any) (*HookRunner, error) {
	r := NewHookRunner()
	for _, h := range hooks {
		if err := r.RegisterHook(h); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (r *HookRunner) RegisterHook(hook Hook) error {
	switch h := hook.(type) {
	case OnSessionStartFunc:
		r.OnSessionStartHooks = append(r.OnSessionStartHooks, h)
	case OnSessionEndFunc:
		r.OnSessionEndHooks = append(r.OnSessionEndHooks, h)
	case OnCompactionFunc:
		r.OnCompactionHooks = append(r.OnCompactionHooks, h)
	case OnSessionStartHook:
		r.OnSessionStartHooks = append(r.OnSessionStartHooks, h)
	case OnSessionEndHook:
		r.OnSessionEndHooks = append(r.OnSessionEndHooks, h)
	case PreTurnHook:
		r.PreTurnHooks = append(r.PreTurnHooks, h)
	case PostTurnHook:
		r.PostTurnHooks = append(r.PostTurnHooks, h)
	case PreToolCallDecideHook:
		r.PreToolCallDecideHooks = append(r.PreToolCallDecideHooks, h)
	case PostToolCallHook:
		r.PostToolCallHooks = append(r.PostToolCallHooks, h)
	case OnToolErrorHook:
		r.OnToolErrorHooks = append(r.OnToolErrorHooks, h)
	case OnInteractionHook:
		r.OnInteractionHooks = append(r.OnInteractionHooks, h)
	case OnCompactionHook:
		r.OnCompactionHooks = append(r.OnCompactionHooks, h)
	case StopHook:
		r.StopHooks = append(r.StopHooks, h)
	default:
		return fmt.Errorf("unknown hook type: %T", hook)
	}
	return nil
}

// EnabledLifecycleHooks returns the proto LifecycleHook enum values for all
// non-empty hook collections on this runner.
func (r *HookRunner) EnabledLifecycleHooks() []proto.LifecycleHook {
	var out []proto.LifecycleHook
	if len(r.OnSessionStartHooks) > 0 {
		out = append(out, proto.LifecycleHook_LIFECYCLE_HOOK_ON_SESSION_START)
	}
	if len(r.OnSessionEndHooks) > 0 {
		out = append(out, proto.LifecycleHook_LIFECYCLE_HOOK_ON_SESSION_END)
	}
	if len(r.PreTurnHooks) > 0 {
		out = append(out, proto.LifecycleHook_LIFECYCLE_HOOK_PRE_TURN)
	}
	if len(r.PostTurnHooks) > 0 {
		out = append(out, proto.LifecycleHook_LIFECYCLE_HOOK_POST_TURN)
	}
	if len(r.PreToolCallDecideHooks) > 0 {
		out = append(out, proto.LifecycleHook_LIFECYCLE_HOOK_PRE_TOOL)
	}
	if len(r.PostToolCallHooks) > 0 {
		out = append(out, proto.LifecycleHook_LIFECYCLE_HOOK_POST_TOOL)
	}
	if len(r.OnToolErrorHooks) > 0 {
		out = append(out, proto.LifecycleHook_LIFECYCLE_HOOK_ON_TOOL_ERROR)
	}
	if len(r.OnCompactionHooks) > 0 {
		out = append(out, proto.LifecycleHook_LIFECYCLE_HOOK_ON_COMPACTION)
	}
	if len(r.StopHooks) > 0 {
		out = append(out, proto.LifecycleHook_LIFECYCLE_HOOK_STOP)
	}
	return out
}

func (r *HookRunner) DispatchSessionStart(ctx context.Context) error {
	for _, h := range r.OnSessionStartHooks {
		if err := h.Run(ctx, r.SessionContext, nil); err != nil {
			return err
		}
	}
	return nil
}

func (r *HookRunner) DispatchSessionEnd(ctx context.Context) error {
	for _, h := range r.OnSessionEndHooks {
		if err := h.Run(ctx, r.SessionContext, nil); err != nil {
			return err
		}
	}
	return nil
}

func (r *HookRunner) DispatchPreTurn(ctx context.Context, prompt ContentPrimitive) (HookResult, *HookContext, error) {
	turnContext := NewHookContext(r.SessionContext)
	for _, h := range r.PreTurnHooks {
		res, err := h.Run(ctx, turnContext, prompt)
		if err != nil {
			return HookResult{}, nil, err
		}
		if !res.Allow {
			return res, turnContext, nil
		}
	}
	return HookResult{Allow: true}, turnContext, nil
}

func (r *HookRunner) DispatchPostTurn(ctx context.Context, turnCtx *HookContext, responseText string) error {
	if turnCtx == nil {
		turnCtx = NewHookContext(r.SessionContext)
	}
	for _, h := range r.PostTurnHooks {
		if err := h.Run(ctx, turnCtx, responseText); err != nil {
			return err
		}
	}
	return nil
}

func (r *HookRunner) DispatchPreToolCall(ctx context.Context, turnCtx *HookContext, toolCall ToolCall) (HookResult, ToolCall, *HookContext, error) {
	opCtx := NewHookContext(turnCtx)
	var lastModified map[string]any
	for _, h := range r.PreToolCallDecideHooks {
		res, err := h.Run(ctx, opCtx, toolCall)
		if err != nil {
			return HookResult{}, toolCall, nil, err
		}
		if res.ModifiedArgs != nil {
			toolCall.Args = res.ModifiedArgs
			lastModified = res.ModifiedArgs
		}
		if !res.Allow {
			return res, toolCall, opCtx, nil
		}
	}
	return HookResult{Allow: true, ModifiedArgs: lastModified}, toolCall, opCtx, nil
}

func (r *HookRunner) DispatchPostToolCall(ctx context.Context, opCtx *HookContext, result ToolResult) error {
	if opCtx == nil {
		opCtx = NewHookContext(r.SessionContext)
	}
	for _, h := range r.PostToolCallHooks {
		if err := h.Run(ctx, opCtx, result); err != nil {
			return err
		}
	}
	return nil
}

func (r *HookRunner) DispatchOnToolError(ctx context.Context, opCtx *HookContext, toolErr error) (HookResult, any, error) {
	if opCtx == nil {
		opCtx = NewHookContext(r.SessionContext)
	}
	for _, h := range r.OnToolErrorHooks {
		val, err := h.Run(ctx, opCtx, toolErr)
		if err != nil {
			return HookResult{Allow: false}, nil, err
		}
		if val != nil {
			return HookResult{Allow: true}, val, nil
		}
	}
	return HookResult{Allow: false}, nil, nil
}

func (r *HookRunner) DispatchCompaction(ctx context.Context, turnCtx *HookContext, step Step) error {
	if turnCtx == nil {
		turnCtx = NewHookContext(r.SessionContext)
	}
	for _, h := range r.OnCompactionHooks {
		if err := h.Run(ctx, turnCtx, step); err != nil {
			return err
		}
	}
	return nil
}

func (r *HookRunner) DispatchStop(ctx context.Context, turnCtx *HookContext, args StopArgs) (StopHookResult, error) {
	if turnCtx == nil {
		turnCtx = NewHookContext(r.SessionContext)
	}
	for _, h := range r.StopHooks {
		res, err := h.Run(ctx, turnCtx, args)
		if err != nil {
			return StopHookResult{Decision: StopDecisionAllowStop}, err
		}
		if res.Decision == StopDecisionContinue {
			return res, nil
		}
	}
	return StopHookResult{Decision: StopDecisionAllowStop}, nil
}

func (r *HookRunner) DispatchInteraction(ctx context.Context, turnCtx *HookContext, spec AskQuestionInteractionSpec) (QuestionHookResult, bool, error) {
	if turnCtx == nil {
		turnCtx = NewHookContext(r.SessionContext)
	}
	for _, h := range r.OnInteractionHooks {
		res, err := h.Run(ctx, turnCtx, spec)
		if err != nil {
			return QuestionHookResult{}, false, err
		}
		return res, true, nil
	}
	return QuestionHookResult{}, false, nil
}
