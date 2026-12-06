package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakeInvoker struct {
	resp    string
	err     error
	gotApp  string
	gotMeth string
	gotData any
}

func (f *fakeInvoker) Invoke(_ context.Context, appID, method string, data any) ([]byte, error) {
	f.gotApp, f.gotMeth, f.gotData = appID, method, data
	return []byte(f.resp), f.err
}

func TestHostBridge_SuccessForwardsActorAndTrace(t *testing.T) {
	f := &fakeInvoker{resp: `{"success":true,"output":"hello","decision":"executed"}`}
	ctx := context.WithValue(context.Background(), traceKey{}, "00-abc-def-01")
	out, err := (&hostBridge{star: f}).Call(ctx, "cosmos.agent_list", map[string]any{"node": "x"})
	if err != nil || out != "hello" {
		t.Fatalf("unexpected: %q %v", out, err)
	}
	if f.gotApp != "cosmos-star" || f.gotMeth != "InvokeTool" {
		t.Fatalf("wrong target: %s/%s", f.gotApp, f.gotMeth)
	}
	req := f.gotData.(hostInvokeRequest)
	if req.Actor != "agent:ext.cosmos.agents" || req.TraceParent != "00-abc-def-01" || req.Tool != "cosmos.agent_list" {
		t.Fatalf("actor/traceparent/tool must be forwarded, got %+v", req)
	}
}

func TestHostBridge_GateRefusalsAreReadableErrors(t *testing.T) {
	cases := map[string]string{
		`{"success":false,"decision":"denied","reason":"nope"}`:   "denied",
		`{"success":false,"decision":"deferred","task_id":"t-1"}`: "human approval",
		`{"success":false,"decision":"needs_calibration"}`:        "calibrate",
		`{"success":false,"error":"tool exploded"}`:               "tool exploded",
		`{"success":false}`: "failed",
		`{"error":"tool \"x\" not found or not executable on node"}`: "failed",
	}
	for body, want := range cases {
		_, err := (&hostBridge{star: &fakeInvoker{resp: body}}).Call(context.Background(), "t", nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("body %s: want error containing %q, got %v", body, want, err)
		}
	}
}

func TestHostBridge_TransportAndMalformedErrors(t *testing.T) {
	if _, err := (&hostBridge{star: &fakeInvoker{err: errors.New("net down")}}).Call(context.Background(), "t", nil); err == nil {
		t.Fatal("transport error must surface")
	}
	if _, err := (&hostBridge{star: &fakeInvoker{resp: "not json"}}).Call(context.Background(), "t", nil); err == nil {
		t.Fatal("malformed response must surface")
	}
	if _, err := (&hostBridge{}).Call(context.Background(), "t", nil); err == nil {
		t.Fatal("nil client must fail closed")
	}
}
