// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0
//
// Go port of google.antigravity.hooks.policy (Copyright 2026 Google LLC, Apache-2.0).

package antigravity

import (
	"fmt"
	"strings"

	"github.com/qtopie/antigravity-sdk-go/proto"
	googleproto "google.golang.org/protobuf/proto"
)

// Decision is the outcome a policy produces.
type Decision string

const (
	DecisionApprove Decision = "APPROVE"
	DecisionDeny    Decision = "DENY"
	DecisionAskUser Decision = "ASK_USER"
)

const (
	policyWildcard          = "*"
	workspaceOnlyPolicyName = "workspace_only"
)

// AskUserHandler decides whether a tool call may proceed. reason is the explanation
// forwarded by the harness or the policy (may be empty).
type AskUserHandler func(call ToolCall, reason string) (bool, error)

// Policy is a single tool call rule. Static rules (no When, not AskUser) are enforced
// entirely inside the harness; dynamic rules are evaluated by the SDK on request.
type Policy struct {
	Tool     string // tool name, "server/tool", "server/*" or "*"
	Decision Decision
	Name     string
	Reason   string
	// When optionally restricts the rule to calls for which it returns true.
	When func(call ToolCall) bool
	// AskUser is consulted when set (and Decision is AskUser).
	AskUser AskUserHandler
	// Auto enables harness-side safety evaluation for this rule (use Auto()).
	Auto      bool
	AutoModel string
}

// PolicyOption customises a Policy built by Allow/Deny/AskUser.
type PolicyOption func(*Policy)

func WithName(n string) PolicyOption                   { return func(p *Policy) { p.Name = n } }
func WithReason(r string) PolicyOption                 { return func(p *Policy) { p.Reason = r } }
func WithWhen(f func(call ToolCall) bool) PolicyOption { return func(p *Policy) { p.When = f } }
func WithAutoModel(m string) PolicyOption              { return func(p *Policy) { p.AutoModel = m } }

// Auto enables auto-policy safety evaluation (at most one Auto rule per agent).
func Auto(handler AskUserHandler, opts ...PolicyOption) Policy {
	p := Policy{Tool: policyWildcard, Decision: DecisionApprove, Name: "auto", AskUser: handler, Auto: true}
	for _, o := range opts {
		o(&p)
	}
	return p
}

func newPolicy(tool string, d Decision, opts []PolicyOption) Policy {
	if tool == "start_subagent" {
		tool = string(BuiltinToolInvokeSubagent)
	}
	p := Policy{Tool: tool, Decision: d}
	for _, o := range opts {
		o(&p)
	}
	return p
}

// Allow approves calls to tool.
func Allow(tool string, opts ...PolicyOption) Policy {
	return newPolicy(tool, DecisionApprove, opts)
}

// Deny rejects calls to tool.
func Deny(tool string, opts ...PolicyOption) Policy {
	return newPolicy(tool, DecisionDeny, opts)
}

// AskUser delegates the decision to handler.
func AskUser(tool string, handler AskUserHandler, opts ...PolicyOption) Policy {
	p := newPolicy(tool, DecisionAskUser, opts)
	p.AskUser = handler
	return p
}

// AllowAll approves every tool call without confirmation (also lifts workspace containment).
func AllowAll() Policy { return Allow(policyWildcard, WithName("allow_all")) }

// ConfirmRunCommand is the safe default: allow everything, but deny run_command, or ask
// handler when one is given.
func ConfirmRunCommand(handler AskUserHandler) []Policy {
	const name = "confirm_run_command"
	run := string(BuiltinToolRunCommand)
	if handler != nil {
		return []Policy{AskUser(run, handler, WithName(name)), Allow(policyWildcard, WithName(name))}
	}
	return []Policy{Deny(run, WithName(name)), Allow(policyWildcard, WithName(name))}
}

// SafeDefaults allows read-only tools and asks handler for everything else.
func SafeDefaults(handler AskUserHandler) []Policy {
	var ps []Policy
	for _, t := range append(ReadOnlyBuiltinTools(), DeprecatedBuiltinTools()...) {
		ps = append(ps, Allow(string(t), WithName("safe_defaults")))
	}
	return append(ps, AskUser(policyWildcard, handler, WithName("safe_defaults")))
}

// WorkspaceOnly restricts file tools to the configured workspaces (enforced by the harness).
func WorkspaceOnly() []Policy {
	var ps []Policy
	for _, t := range FileBuiltinTools() {
		ps = append(ps, Deny(string(t), WithName(workspaceOnlyPolicyName)))
	}
	return ps
}

// FlattenPolicies accepts Policy, *Policy and []Policy values (as found in AgentConfig.Policies).
func FlattenPolicies(in []any) ([]Policy, error) {
	var out []Policy
	for _, v := range in {
		switch p := v.(type) {
		case Policy:
			out = append(out, p)
		case *Policy:
			if p != nil {
				out = append(out, *p)
			}
		case []Policy:
			out = append(out, p...)
		default:
			return nil, fmt.Errorf("expected Policy or []Policy, got %T", v)
		}
	}
	return out, nil
}

// parseToolTarget splits "server/tool" into (tool, server).
func parseToolTarget(tool string) (string, string) {
	if tool == policyWildcard {
		return policyWildcard, ""
	}
	if server, name, ok := strings.Cut(tool, "/"); ok {
		return name, server
	}
	return tool, ""
}

func (p Policy) displayName() string {
	if p.Name != "" {
		return p.Name
	}
	return p.Tool
}

func decisionToProto(d Decision) proto.PolicyDecision {
	switch d {
	case DecisionApprove:
		return proto.PolicyDecision_POLICY_DECISION_ALLOW
	case DecisionDeny:
		return proto.PolicyDecision_POLICY_DECISION_DENY
	case DecisionAskUser:
		return proto.PolicyDecision_POLICY_DECISION_ASK_USER
	}
	return proto.PolicyDecision_POLICY_DECISION_UNSPECIFIED
}

// toProtoPolicyConfig serialises policies. The returned map holds the dynamic rules keyed by
// rule_id, which the connection evaluates when the harness sends a PolicyDecisionRequest.
func toProtoPolicyConfig(policies []Policy) (*proto.PolicyConfig, map[string]Policy) {
	dynamic := map[string]Policy{}
	var rules []*proto.PolicyRule
	var autoPolicy *Policy
	hasWorkspaceOnly, hasAllowAll := false, false

	for i, p := range policies {
		if p.Auto {
			cp := p
			autoPolicy = &cp
			continue
		}
		tool, server := parseToolTarget(p.Tool)
		isWorkspaceOnly := p.Name == workspaceOnlyPolicyName
		if isWorkspaceOnly {
			hasWorkspaceOnly = true
		}
		if p.Name == "allow_all" && p.Tool == policyWildcard && p.Decision == DecisionApprove && p.When == nil {
			hasAllowAll = true
		}
		isDynamic := (p.When != nil || p.Decision == DecisionAskUser) && !isWorkspaceOnly
		ruleID := ""
		if isDynamic {
			ruleID = fmt.Sprintf("rule_%d", i)
			dynamic[ruleID] = p
		}
		rules = append(rules, proto.PolicyRule_builder{
			Tool:       googleproto.String(tool),
			ServerName: googleproto.String(server),
			Decision:   decisionToProto(p.Decision).Enum(),
			Name:       googleproto.String(p.displayName()),
			IsDynamic:  googleproto.Bool(isDynamic),
			RuleId:     googleproto.String(ruleID),
			DenyReason: googleproto.String(p.Reason),
		}.Build())
	}

	containment := proto.PolicyConfig_WORKSPACE_CONTAINMENT_UNSPECIFIED
	if hasAllowAll && !hasWorkspaceOnly {
		containment = proto.PolicyConfig_WORKSPACE_CONTAINMENT_DISABLED
	}
	pb := proto.PolicyConfig_builder{
		Rules:                rules,
		WorkspaceContainment: containment.Enum(),
	}
	if autoPolicy != nil {
		pb.AutoConfig = proto.AutoPolicyConfig_builder{
			Enabled: googleproto.Bool(true),
			Model:   googleproto.String(autoPolicy.AutoModel),
		}.Build()
		dynamic["auto"] = *autoPolicy
	}
	return pb.Build(), dynamic
}

// evaluateDynamicPolicy mirrors the Python event processor: it returns the outcome and a deny reason.
func evaluateDynamicPolicy(dynamic map[string]Policy, ruleID, reason string, call ToolCall) (proto.PolicyEvaluationOutcome, string) {
	p, ok := dynamic[ruleID]
	if !ok {
		return proto.PolicyEvaluationOutcome_POLICY_EVALUATION_OUTCOME_DENY, "Unknown rule_id: " + ruleID
	}
	deny := func(msg string) (proto.PolicyEvaluationOutcome, string) {
		return proto.PolicyEvaluationOutcome_POLICY_EVALUATION_OUTCOME_DENY, msg
	}
	if p.When != nil && !p.When(call) {
		return proto.PolicyEvaluationOutcome_POLICY_EVALUATION_OUTCOME_NO_MATCH, ""
	}
	switch {
	case p.AskUser != nil:
		effective := reason
		if effective == "" {
			effective = p.Reason
		}
		allow, err := p.AskUser(call, effective)
		if err != nil {
			return deny(fmt.Sprintf("Policy evaluation error: %v", err))
		}
		if allow {
			return proto.PolicyEvaluationOutcome_POLICY_EVALUATION_OUTCOME_ALLOW, ""
		}
		if effective == "" {
			effective = fmt.Sprintf("Denied by user (%s).", p.displayName())
		}
		return deny(effective)
	case p.Decision == DecisionAskUser:
		return deny(fmt.Sprintf("Policy '%s' requires ask_user handler, but none was provided.", p.displayName()))
	case p.Decision == DecisionDeny:
		if reason == "" {
			reason = fmt.Sprintf("Denied by policy '%s'.", p.displayName())
		}
		return deny(reason)
	case p.Decision == DecisionApprove:
		return proto.PolicyEvaluationOutcome_POLICY_EVALUATION_OUTCOME_ALLOW, ""
	}
	return deny(fmt.Sprintf("Unhandled policy decision '%s' for '%s'.", p.Decision, p.displayName()))
}
