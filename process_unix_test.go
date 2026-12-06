// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package antigravity

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestKillProcessTreeReapsChildren(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Spawn a parent shell that forks a long-lived child and prints its PID.
	cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 60 & echo $!; wait")
	configureProcessGroup(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, 32)
	n, err := stdout.Read(buf)
	if err != nil {
		_ = killProcessTree(cmd)
		t.Fatal(err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	if err != nil || childPID <= 0 {
		_ = killProcessTree(cmd)
		t.Fatalf("failed to read child pid from %q: %v", string(buf[:n]), err)
	}

	// Verify child is alive before cancellation.
	if err := syscall.Kill(childPID, 0); err != nil {
		_ = killProcessTree(cmd)
		t.Fatalf("expected child %d to be alive: %v", childPID, err)
	}

	cancel()
	_ = cmd.Wait()

	// Poll briefly for kernel process teardown.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(childPID, 0); err == syscall.ESRCH {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(childPID, syscall.SIGKILL)
	t.Fatal(fmt.Sprintf("orphan child process %d survived ctx cancel", childPID))
}
