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
	"io/fs"
	"path/filepath"
	"sync"
	"time"
)

// MCPBridge represents the bridge to MCP servers.
type MCPBridge struct {
	// Implementation would manage connections to stdio/sse/http servers.
}

func NewMCPBridge() *MCPBridge {
	return &MCPBridge{}
}

func (b *MCPBridge) Connect(ctx context.Context, config McpServerConfig) error {
	return nil
}

func (b *MCPBridge) Tools() []any {
	return nil
}

func (b *MCPBridge) Stop(ctx context.Context) error {
	return nil
}

// Trigger represents a condition that can trigger an agent action.
type Trigger interface {
	Run(ctx context.Context, delivery func(ContentPrimitive) error) error
}

// TriggerFunc adapts a function into a Trigger.
type TriggerFunc func(ctx context.Context, delivery func(ContentPrimitive) error) error

func (f TriggerFunc) Run(ctx context.Context, delivery func(ContentPrimitive) error) error {
	return f(ctx, delivery)
}

// TriggerRunner manages the lifecycle of triggers.
type TriggerRunner struct {
	triggers []Trigger
	mu       sync.Mutex
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func NewTriggerRunner(triggers []Trigger) *TriggerRunner {
	return &TriggerRunner{triggers: triggers}
}

// BuildTriggerRunner constructs a TriggerRunner from AgentConfig.Triggers.
func BuildTriggerRunner(items []any) (*TriggerRunner, error) {
	triggers := make([]Trigger, 0, len(items))
	for _, item := range items {
		switch t := item.(type) {
		case Trigger:
			if t == nil {
				return nil, fmt.Errorf("nil Trigger in AgentConfig.Triggers")
			}
			triggers = append(triggers, t)
		case func(context.Context, func(ContentPrimitive) error) error:
			triggers = append(triggers, TriggerFunc(t))
		default:
			return nil, fmt.Errorf("expected Trigger, got %T", item)
		}
	}
	return NewTriggerRunner(triggers), nil
}

// Start launches every trigger in its own goroutine until ctx is canceled or Stop is called.
func (r *TriggerRunner) Start(ctx context.Context, delivery func(ContentPrimitive) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel != nil {
		return fmt.Errorf("trigger runner already started")
	}
	runCtx, cancel := context.WithCancel(ctx)
	r.cancel = cancel
	for _, trig := range r.triggers {
		tr := trig
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			defer func() { _ = recover() }()
			_ = tr.Run(runCtx, delivery)
		}()
	}
	return nil
}

func (r *TriggerRunner) Stop(ctx context.Context) error {
	r.mu.Lock()
	cancel := r.cancel
	r.cancel = nil
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WatchDirTrigger polls dir every interval and emits a FileChange batch whenever files
// are added, modified, or deleted.
func WatchDirTrigger(dir string, interval time.Duration, onChange func([]FileChange) ContentPrimitive) Trigger {
	if interval <= 0 {
		interval = time.Second
	}
	return TriggerFunc(func(ctx context.Context, delivery func(ContentPrimitive) error) error {
		snapshot := func() map[string]time.Time {
			m := map[string]time.Time{}
			_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return nil
				}
				if info, err := d.Info(); err == nil {
					m[p] = info.ModTime()
				}
				return nil
			})
			return m
		}
		prev := snapshot()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
				curr := snapshot()
				var changes []FileChange
				for p, mt := range curr {
					old, ok := prev[p]
					if !ok {
						changes = append(changes, FileChange{Kind: FileChangeKindAdded, Path: p})
					} else if !mt.Equal(old) {
						changes = append(changes, FileChange{Kind: FileChangeKindModified, Path: p})
					}
				}
				for p := range prev {
					if _, ok := curr[p]; !ok {
						changes = append(changes, FileChange{Kind: FileChangeKindDeleted, Path: p})
					}
				}
				prev = curr
				if len(changes) > 0 && onChange != nil {
					if msg := onChange(changes); msg != nil {
						if err := delivery(msg); err != nil {
							return err
						}
					}
				}
			}
		}
	})
}
