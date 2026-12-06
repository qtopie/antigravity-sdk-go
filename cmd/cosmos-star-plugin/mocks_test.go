package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// mockSession emits scripted events; if block is true it waits for Close/ctx.
type mockSession struct {
	events    chan Event
	done      chan struct{}
	producer  sync.WaitGroup
	closed    atomic.Int32
	closeOnce sync.Once
	evOnce    sync.Once
}

func (s *mockSession) Events() <-chan Event { return s.events }
func (s *mockSession) closeEvents()         { s.evOnce.Do(func() { close(s.events) }) }
func (s *mockSession) Close(context.Context) error {
	s.closed.Add(1)
	s.closeOnce.Do(func() { close(s.done) })
	s.producer.Wait()
	s.closeEvents()
	return nil
}

type mockRunner struct {
	mu       sync.Mutex
	script   []Event
	block    bool
	startErr error
	starts   int
	sessions []*mockSession
	bridge   ToolBridge
	onStart  func(spec AgentSpec, prompt string, tools ToolBridge)
}

func (r *mockRunner) Start(ctx context.Context, spec AgentSpec, prompt string, tools ToolBridge) (Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.starts++
	if r.startErr != nil {
		return nil, r.startErr
	}
	r.bridge = tools
	if r.onStart != nil {
		r.onStart(spec, prompt, tools)
	}
	s := &mockSession{events: make(chan Event, 64), done: make(chan struct{})}
	r.sessions = append(r.sessions, s)
	script := append([]Event(nil), r.script...)
	block := r.block
	s.producer.Add(1)
	go func() {
		defer s.producer.Done()
		for _, ev := range script {
			select {
			case s.events <- ev:
			case <-s.done:
				return
			case <-ctx.Done():
				return
			}
		}
		if !block {
			s.closeEvents()
		}
	}()
	return s, nil
}

func (r *mockRunner) startCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.starts
}

func (r *mockRunner) session(i int) *mockSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessions[i]
}

type mockBridge struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (b *mockBridge) Call(_ context.Context, name string, _ map[string]any) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, name)
	if b.err != nil {
		return "", b.err
	}
	return "bridge-ok", nil
}

func (b *mockBridge) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.calls)
}

var errBoom = errors.New("boom")

func waitState(m *Manager, id string, want TaskState, d time.Duration) (StatusResult, bool) {
	deadline := time.Now().Add(d)
	var last StatusResult
	for time.Now().Before(deadline) {
		st, err := m.Status(id, 0)
		if err == nil {
			last = st
			if st.State == want {
				return st, true
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	return last, false
}
