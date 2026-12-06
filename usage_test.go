// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0

package antigravity

import (
	"bytes"
	"context"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qtopie/antigravity-sdk-go/proto"
	googleproto "google.golang.org/protobuf/proto"
)

func str(s string) *string { return &s }

func TestUsageAddSub(t *testing.T) {
	a := UsageMetadata{PromptTokenCount: intp(10), TotalTokenCount: intp(12), ServiceTier: str("priority")}
	b := UsageMetadata{PromptTokenCount: intp(5), ThoughtsTokenCount: intp(3), TotalTokenCount: intp(8)}

	sum := a.Add(b)
	if *sum.PromptTokenCount != 15 || *sum.ThoughtsTokenCount != 3 || *sum.TotalTokenCount != 20 {
		t.Errorf("sum wrong: %+v", sum)
	}
	// Missing counters become 0, not nil, so callers can print totals safely.
	if sum.CandidatesTokenCount == nil || *sum.CandidatesTokenCount != 0 {
		t.Error("Add must materialise missing counters as 0")
	}
	if sum.ServiceTier == nil || *sum.ServiceTier != "priority" {
		t.Error("a missing tier yields the other tier")
	}
	if got := a.Add(UsageMetadata{ServiceTier: str("flex")}).ServiceTier; *got != "standard" {
		t.Errorf("differing tiers collapse to standard, got %q", *got)
	}
	if got := a.Add(UsageMetadata{ServiceTier: str("priority")}).ServiceTier; *got != "priority" {
		t.Errorf("equal tiers are kept, got %q", *got)
	}

	diff := sum.Sub(a)
	if *diff.PromptTokenCount != 5 || *diff.TotalTokenCount != 8 {
		t.Errorf("diff wrong: %+v", diff)
	}
	if !a.Sub(a).IsZero() {
		t.Error("x - x must be zero")
	}
	// Add/Sub must not mutate their operands (pointer fields are easy to alias).
	if *a.PromptTokenCount != 10 || *b.PromptTokenCount != 5 {
		t.Error("operands were mutated")
	}
}

func TestUsageFromProtoPresence(t *testing.T) {
	// Present-zero must stay 0, absent must stay nil.
	u := usageFromProto(proto.UsageMetadata_builder{
		PromptTokenCount: googleproto.Uint64(0),
		TotalTokenCount:  googleproto.Uint64(42),
		ServiceTier:      googleproto.String("standard"),
	}.Build())
	if u.PromptTokenCount == nil || *u.PromptTokenCount != 0 {
		t.Error("explicit zero lost")
	}
	if u.CandidatesTokenCount != nil || u.ThoughtsTokenCount != nil || u.CachedContentTokenCount != nil {
		t.Error("absent counters must be nil")
	}
	if *u.TotalTokenCount != 42 || *u.ServiceTier != "standard" {
		t.Errorf("got %+v", u)
	}
	if got := usageFromProto(nil); got.TotalTokenCount != nil {
		t.Error("nil proto must give empty usage")
	}
}

func usageProto(total uint64) *proto.UsageMetadata {
	return proto.UsageMetadata_builder{TotalTokenCount: googleproto.Uint64(total)}.Build()
}

func TestUsageTrackerInitAndUpdates(t *testing.T) {
	var tr usageTracker
	tr.setInitial(proto.InitializeConversationResponse_builder{
		CumulativeUsage: usageProto(100),
		TrajectoryUsage: []*proto.TrajectoryUsageEntry{
			proto.TrajectoryUsageEntry_builder{TrajectoryId: googleproto.String("main"), Usage: usageProto(100)}.Build(),
			proto.TrajectoryUsageEntry_builder{Usage: usageProto(7)}.Build(), // no id: ignored
			proto.TrajectoryUsageEntry_builder{TrajectoryId: googleproto.String("noUsage")}.Build(),
		},
		SandboxStatus: proto.SandboxStatus_builder{
			Available: googleproto.Bool(false), UnavailableReason: googleproto.String("no bwrap"),
		}.Build(),
	}.Build())
	if *tr.cumulative.TotalTokenCount != 100 || len(tr.perTraj) != 1 {
		t.Fatalf("init wrong: %+v %v", tr.cumulative, tr.perTraj)
	}
	if tr.sandbox == nil || tr.sandbox.Available || tr.sandbox.UnavailableReason != "no bwrap" {
		t.Errorf("sandbox wrong: %+v", tr.sandbox)
	}

	// Updates carry running totals: they replace, they must not accumulate.
	tr.apply(proto.UsageUpdate_builder{
		Total: usageProto(150),
		Agents: []*proto.TrajectoryUsageEntry{
			proto.TrajectoryUsageEntry_builder{TrajectoryId: googleproto.String("main"), Usage: usageProto(120)}.Build(),
			proto.TrajectoryUsageEntry_builder{TrajectoryId: googleproto.String("sub"), Usage: usageProto(30)}.Build(),
		},
	}.Build())
	if *tr.cumulative.TotalTokenCount != 150 || *tr.perTraj["main"].TotalTokenCount != 120 || *tr.perTraj["sub"].TotalTokenCount != 30 {
		t.Errorf("update wrong: %+v %v", tr.cumulative, tr.perTraj)
	}
	// An update without `total` keeps the previous cumulative.
	tr.apply(proto.UsageUpdate_builder{}.Build())
	if *tr.cumulative.TotalTokenCount != 150 {
		t.Error("empty update must not reset usage")
	}

	// Nil initial response (older harness) leaves a usable empty tracker.
	var empty usageTracker
	empty.setInitial(nil)
	empty.apply(proto.UsageUpdate_builder{Agents: []*proto.TrajectoryUsageEntry{
		proto.TrajectoryUsageEntry_builder{TrajectoryId: googleproto.String("x"), Usage: usageProto(1)}.Build(),
	}}.Build())
	if len(empty.perTraj) != 1 {
		t.Error("tracker must tolerate a nil initial response")
	}
}

// fakeConn is a Connection + UsageReporter whose usage the test controls.
type fakeConn struct {
	mu      sync.Mutex
	usage   UsageMetadata
	steps   chan Step
	idle    chan struct{}
	sandbox *SandboxStatus
}

func newFakeConn() *fakeConn {
	return &fakeConn{usage: UsageMetadata{TotalTokenCount: intp(0)}, steps: make(chan Step, 10), idle: make(chan struct{})}
}
func (f *fakeConn) Send(context.Context, ContentPrimitive, map[string]any) error { return nil }
func (f *fakeConn) ReceiveSteps(context.Context) (<-chan Step, error)            { return f.steps, nil }
func (f *fakeConn) IsIdle() bool                                                 { return false }
func (f *fakeConn) WaitForIdle(ctx context.Context) error {
	select {
	case <-f.idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (f *fakeConn) Close(context.Context) error { return nil }
func (f *fakeConn) CumulativeUsage() UsageMetadata {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.usage
}
func (f *fakeConn) TrajectoryUsages() map[string]UsageMetadata {
	return map[string]UsageMetadata{"m": f.usage}
}
func (f *fakeConn) SandboxStatus() *SandboxStatus { return f.sandbox }
func (f *fakeConn) setTotal(n int) {
	f.mu.Lock()
	f.usage = UsageMetadata{TotalTokenCount: intp(n)}
	f.mu.Unlock()
}

func TestLastTurnUsageWaitsForFinalUpdate(t *testing.T) {
	f := newFakeConn()
	f.setTotal(100) // usage from earlier turns
	cs := NewConversationState(f)

	resp, err := cs.Chat(context.Background(), TextContent("hi"))
	if err != nil {
		t.Fatal(err)
	}
	done := true
	f.steps <- Step{Source: StepSourceModel, Target: StepTargetUser, Status: StepStatusDone, Content: "ok", IsCompleteResponse: &done}

	// The usage update and idle signal land shortly *after* the final text step. The chunk
	// stream must not close before that, otherwise LastTurnUsage would read a stale total.
	go func() {
		time.Sleep(50 * time.Millisecond)
		f.setTotal(130)
		close(f.idle)
	}()
	for range resp.Chunks() {
	}

	u := cs.LastTurnUsage()
	if u == nil || *u.TotalTokenCount != 30 {
		t.Fatalf("LastTurnUsage = %+v, want 30 tokens", u)
	}
	if total, ok := cs.TotalUsage(); !ok || *total.TotalTokenCount != 130 {
		t.Errorf("TotalUsage = %+v %v", total, ok)
	}
	if len(cs.TrajectoryUsages()) != 1 {
		t.Error("trajectory usages not forwarded")
	}
}

func TestLastTurnUsageNilCases(t *testing.T) {
	f := newFakeConn()
	cs := NewConversationState(f)
	if cs.LastTurnUsage() != nil {
		t.Error("no turn yet => nil")
	}
	if _, err := cs.Chat(context.Background(), TextContent("hi")); err != nil {
		t.Fatal(err)
	}
	if cs.LastTurnUsage() != nil {
		t.Error("a turn that used no tokens => nil")
	}

	// A connection without usage support degrades gracefully.
	plain := NewConversationState(plainConn{})
	if _, ok := plain.TotalUsage(); ok {
		t.Error("TotalUsage must report ok=false without UsageReporter")
	}
	if plain.LastTurnUsage() != nil || plain.SandboxStatus() != nil || len(plain.TrajectoryUsages()) != 0 {
		t.Error("non-reporting connection must yield empty results")
	}
}

type plainConn struct{}

func (plainConn) Send(context.Context, ContentPrimitive, map[string]any) error { return nil }
func (plainConn) ReceiveSteps(context.Context) (<-chan Step, error)            { return nil, nil }
func (plainConn) IsIdle() bool                                                 { return true }
func (plainConn) WaitForIdle(context.Context) error                            { return nil }
func (plainConn) Close(context.Context) error                                  { return nil }

func TestWarnIfSandboxUnavailable(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(nil)
	caps := CapabilitiesConfig{RunCommand: &RunCommandConfig{EnableSandbox: true}}
	bad := &SandboxStatus{Available: false, UnavailableReason: "no kernel support"}

	warnIfSandboxUnavailable(caps, bad)
	if !strings.Contains(buf.String(), "UNSANDBOXED") || !strings.Contains(buf.String(), "no kernel support") {
		t.Errorf("expected a warning, got %q", buf.String())
	}

	for name, c := range map[string]struct {
		caps CapabilitiesConfig
		st   *SandboxStatus
	}{
		"sandbox not requested": {CapabilitiesConfig{RunCommand: &RunCommandConfig{}}, bad},
		"no run config":         {CapabilitiesConfig{}, bad},
		"run_command disabled": {CapabilitiesConfig{
			DisabledTools: []BuiltinTool{BuiltinToolRunCommand}, RunCommand: &RunCommandConfig{EnableSandbox: true}}, bad},
		"sandbox available":   {caps, &SandboxStatus{Available: true}},
		"status not reported": {caps, nil},
	} {
		buf.Reset()
		warnIfSandboxUnavailable(c.caps, c.st)
		if buf.Len() != 0 {
			t.Errorf("%s: unexpected warning %q", name, buf.String())
		}
	}
}
