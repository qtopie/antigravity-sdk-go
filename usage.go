// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0
//
// Go port of the usage / sandbox reporting in the Google Antigravity Python SDK
// (Copyright 2026 Google LLC, Apache-2.0).

package antigravity

import (
	"log"

	"github.com/qtopie/antigravity-sdk-go/proto"
)

// SandboxStatus is the OS command sandbox state reported by the harness.
type SandboxStatus struct {
	// Available reports whether the sandbox actually enforces isolation. When false,
	// run_command executes unsandboxed even if EnableSandbox was requested.
	Available         bool   `json:"available"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
}

// UsageReporter is implemented by connections that report token usage and sandbox state.
// It is optional so existing Connection implementations keep working.
type UsageReporter interface {
	// CumulativeUsage returns the token usage accumulated over the whole session.
	CumulativeUsage() UsageMetadata
	// TrajectoryUsages returns cumulative usage per trajectory (main agent and subagents).
	TrajectoryUsages() map[string]UsageMetadata
	// SandboxStatus returns the sandbox state, or nil if the harness did not report it.
	SandboxStatus() *SandboxStatus
}

func intp(v int) *int { return &v }

func val(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// Add returns the field-wise sum. Counts of the result are always set.
func (u UsageMetadata) Add(o UsageMetadata) UsageMetadata {
	return UsageMetadata{
		PromptTokenCount:        intp(val(u.PromptTokenCount) + val(o.PromptTokenCount)),
		CachedContentTokenCount: intp(val(u.CachedContentTokenCount) + val(o.CachedContentTokenCount)),
		CandidatesTokenCount:    intp(val(u.CandidatesTokenCount) + val(o.CandidatesTokenCount)),
		ThoughtsTokenCount:      intp(val(u.ThoughtsTokenCount) + val(o.ThoughtsTokenCount)),
		TotalTokenCount:         intp(val(u.TotalTokenCount) + val(o.TotalTokenCount)),
		ServiceTier:             mergeTier(u.ServiceTier, o.ServiceTier),
	}
}

// Sub returns the field-wise difference u - o (for example, usage of one turn).
func (u UsageMetadata) Sub(o UsageMetadata) UsageMetadata {
	tier := u.ServiceTier
	if tier == nil {
		tier = o.ServiceTier
	}
	return UsageMetadata{
		PromptTokenCount:        intp(val(u.PromptTokenCount) - val(o.PromptTokenCount)),
		CachedContentTokenCount: intp(val(u.CachedContentTokenCount) - val(o.CachedContentTokenCount)),
		CandidatesTokenCount:    intp(val(u.CandidatesTokenCount) - val(o.CandidatesTokenCount)),
		ThoughtsTokenCount:      intp(val(u.ThoughtsTokenCount) - val(o.ThoughtsTokenCount)),
		TotalTokenCount:         intp(val(u.TotalTokenCount) - val(o.TotalTokenCount)),
		ServiceTier:             tier,
	}
}

// mergeTier mirrors Python: equal tiers are kept, a missing tier yields the other one, and
// differing tiers collapse to "standard".
func mergeTier(a, b *string) *string {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case *a == *b:
		return a
	}
	std := "standard"
	return &std
}

// IsZero reports whether no tokens were counted.
func (u UsageMetadata) IsZero() bool { return val(u.TotalTokenCount) == 0 }

func usageFromProto(p *proto.UsageMetadata) UsageMetadata {
	var u UsageMetadata
	if p == nil {
		return u
	}
	if p.HasPromptTokenCount() {
		u.PromptTokenCount = intp(int(p.GetPromptTokenCount()))
	}
	if p.HasCachedContentTokenCount() {
		u.CachedContentTokenCount = intp(int(p.GetCachedContentTokenCount()))
	}
	if p.HasCandidatesTokenCount() {
		u.CandidatesTokenCount = intp(int(p.GetCandidatesTokenCount()))
	}
	if p.HasThoughtsTokenCount() {
		u.ThoughtsTokenCount = intp(int(p.GetThoughtsTokenCount()))
	}
	if p.HasTotalTokenCount() {
		u.TotalTokenCount = intp(int(p.GetTotalTokenCount()))
	}
	if t := p.GetServiceTier(); t != "" {
		u.ServiceTier = &t
	}
	return u
}

func sandboxFromProto(p *proto.SandboxStatus) *SandboxStatus {
	if p == nil {
		return nil
	}
	return &SandboxStatus{Available: p.GetAvailable(), UnavailableReason: p.GetUnavailableReason()}
}

// warnIfSandboxUnavailable logs when the sandbox was requested but cannot be enforced.
func warnIfSandboxUnavailable(c CapabilitiesConfig, st *SandboxStatus) {
	if st == nil || st.Available {
		return
	}
	if !c.ActiveTools()[BuiltinToolRunCommand] || c.RunCommand == nil || !c.RunCommand.EnableSandbox {
		return
	}
	reason := st.UnavailableReason
	if reason == "" {
		reason = "reason unknown"
	}
	log.Printf("antigravity: EnableSandbox is set but the OS sandbox is unavailable in this harness environment (%s); run_command will execute UNSANDBOXED.", reason)
}

// usageTracker holds the latest usage snapshot reported by the harness.
type usageTracker struct {
	cumulative UsageMetadata
	perTraj    map[string]UsageMetadata
	sandbox    *SandboxStatus
}

func (t *usageTracker) setInitial(r *proto.InitializeConversationResponse) {
	t.perTraj = map[string]UsageMetadata{}
	if r == nil {
		return
	}
	if r.HasCumulativeUsage() {
		t.cumulative = usageFromProto(r.GetCumulativeUsage())
	}
	for _, e := range r.GetTrajectoryUsage() {
		if e.GetTrajectoryId() != "" && e.HasUsage() {
			t.perTraj[e.GetTrajectoryId()] = usageFromProto(e.GetUsage())
		}
	}
	t.sandbox = sandboxFromProto(r.GetSandboxStatus())
}

// apply replaces the snapshot with a UsageUpdate (the harness sends running totals, not deltas).
func (t *usageTracker) apply(u *proto.UsageUpdate) {
	if u.HasTotal() {
		t.cumulative = usageFromProto(u.GetTotal())
	}
	for _, e := range u.GetAgents() {
		if e.GetTrajectoryId() != "" && e.HasUsage() {
			t.perTraj[e.GetTrajectoryId()] = usageFromProto(e.GetUsage())
		}
	}
}
