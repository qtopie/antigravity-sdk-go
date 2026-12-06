package main

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

type e2eToolBridge struct{}

func (e2eToolBridge) Call(_ context.Context, name string, args map[string]any) (string, error) {
	return "host-ok:" + name, nil
}

// TestSDKRunnerE2E runs against the real localharness + Gemini API when ANTIGRAVITY_E2E=1.
func TestSDKRunnerE2E(t *testing.T) {
	if os.Getenv("ANTIGRAVITY_E2E") != "1" {
		t.Skip("set ANTIGRAVITY_E2E=1 to run against real localharness")
	}

	runner := newSDKRunner(pluginConfig{GeminiAPIKey: os.Getenv("GEMINI_API_KEY")})
	mgr := NewManager(runner, e2eToolBridge{}, ManagerConfig{})
	defer mgr.Shutdown(context.Background())

	mgr.SetAgents(map[string]AgentSpec{
		"e2e-agent": {
			Name:           "e2e-agent",
			Sandbox:        SandboxReadonly,
			Model:          "gemini-4-hydrogen",
			Instructions:   "Be extremely brief. Answer in one short sentence.",
			Tools:          []string{"cosmos.ping"},
			TimeoutSeconds: 60,
		},
	})

	res, err := mgr.Run(context.Background(), RunRequest{
		Agent:  "e2e-agent",
		Prompt: "Reply with the word PONG and nothing else.",
	})
	if err != nil {
		t.Fatalf("mgr.Run failed: %v", err)
	}

	deadline := time.Now().Add(60 * time.Second)
	var st StatusResult
	for time.Now().Before(deadline) {
		st, err = mgr.Status(res.TaskID, 0)
		if err != nil {
			t.Fatalf("mgr.Status failed: %v", err)
		}
		if st.State.terminal() {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}

	if st.State != StateCompleted {
		t.Fatalf("expected COMPLETED, got %s (err=%q, steps=%d)", st.State, st.Error, len(st.Steps))
	}
	t.Logf("E2E completed: result=%q steps=%d", st.Result, len(st.Steps))

	// Verify cancellation/shutdown leaves no lingering localharness processes.
	mgr.Shutdown(context.Background())
	time.Sleep(200 * time.Millisecond)
	if out, err := exec.Command("pgrep", "-x", "localharness").Output(); err == nil && strings.TrimSpace(string(out)) != "" {
		t.Fatalf("lingering localharness process(es) found: %s", strings.TrimSpace(string(out)))
	}
}
