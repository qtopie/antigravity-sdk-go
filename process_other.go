// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package antigravity

import "os/exec"

func configureProcessGroup(cmd *exec.Cmd) {}

func killProcessTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
