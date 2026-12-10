package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// CognitorTurnEngine abstracts one interactive cognitor execution core ("acp" CLI or "sdk" Go SDK).
type CognitorTurnEngine interface {
	Name() string
	Available() bool
	StartTurn(ctx context.Context, req startTurnRequest) (startTurnResponse, error)
	PollTurn(ctx context.Context, req pollTurnRequest) (pollTurnResponse, error)
	ResolvePermission(dec PermissionDecision) error
	CancelTurn(turnID string) error
	ListModels() []modelInfo
	Stats() poolStatsResponse
	ShedIdle(req shedIdleRequest) shedIdleResponse
	Close() error
}

type configurableCognitorEngine interface {
	UpdateConfig(cfg pluginConfig)
}

// CognitorDispatcher routes interactive cognitor turns across ACP and SDK engines
// and supports zero-restart runtime switching without interrupting in-flight turns.
type CognitorDispatcher struct {
	mu          sync.RWMutex
	cfg         pluginConfig
	acp         CognitorTurnEngine
	sdk         CognitorTurnEngine
	turnEngines map[string]CognitorTurnEngine
}

func NewCognitorDispatcher(cfg pluginConfig, acp, sdk CognitorTurnEngine) *CognitorDispatcher {
	if strings.TrimSpace(cfg.CognitorEngine) == "" {
		cfg.CognitorEngine = "auto"
	} else {
		cfg.CognitorEngine = strings.ToLower(strings.TrimSpace(cfg.CognitorEngine))
	}
	return &CognitorDispatcher{
		cfg:         cfg,
		acp:         acp,
		sdk:         sdk,
		turnEngines: make(map[string]CognitorTurnEngine),
	}
}

func (d *CognitorDispatcher) resolveEngineLocked(override string) (CognitorTurnEngine, string, error) {
	mode := strings.ToLower(strings.TrimSpace(override))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(d.cfg.CognitorEngine))
	}
	if mode == "" {
		mode = "auto"
	}

	switch mode {
	case "acp":
		if d.acp == nil || !d.acp.Available() {
			return nil, "", fmt.Errorf("cognitor engine %q is unavailable", "acp")
		}
		return d.acp, "acp", nil
	case "sdk":
		if d.sdk == nil || !d.sdk.Available() {
			return nil, "", fmt.Errorf("cognitor engine %q is unavailable (configure gemini_api_key or local_openai + base_url)", "sdk")
		}
		return d.sdk, "sdk", nil
	case "auto":
		if d.acp != nil && d.acp.Available() {
			return d.acp, "acp", nil
		}
		if d.sdk != nil && d.sdk.Available() {
			return d.sdk, "sdk", nil
		}
		return nil, "", fmt.Errorf("no cognitor engine available (neither acp nor sdk is ready)")
	default:
		return nil, "", fmt.Errorf("invalid cognitor engine %q (want auto, acp, or sdk)", mode)
	}
}

func (d *CognitorDispatcher) StartTurn(ctx context.Context, req startTurnRequest) (startTurnResponse, error) {
	d.mu.RLock()
	eng, name, err := d.resolveEngineLocked(req.Engine)
	d.mu.RUnlock()
	if err != nil {
		return startTurnResponse{}, err
	}

	resp, err := eng.StartTurn(ctx, req)
	if err != nil {
		return resp, err
	}
	if resp.Engine == "" {
		resp.Engine = name
	}

	d.mu.Lock()
	d.turnEngines[resp.TurnID] = eng
	d.mu.Unlock()
	return resp, nil
}

func (d *CognitorDispatcher) PollTurn(ctx context.Context, req pollTurnRequest) (pollTurnResponse, error) {
	d.mu.RLock()
	eng := d.turnEngines[req.TurnID]
	acp := d.acp
	sdk := d.sdk
	d.mu.RUnlock()

	if eng != nil {
		resp, err := eng.PollTurn(ctx, req)
		if err == nil && resp.Done {
			d.mu.Lock()
			delete(d.turnEngines, req.TurnID)
			d.mu.Unlock()
		}
		return resp, err
	}
	if acp != nil {
		if resp, err := acp.PollTurn(ctx, req); err == nil {
			return resp, nil
		}
	}
	if sdk != nil {
		return sdk.PollTurn(ctx, req)
	}
	return pollTurnResponse{}, fmt.Errorf("unknown turn_id %q", req.TurnID)
}

func (d *CognitorDispatcher) ResolvePermission(dec PermissionDecision) error {
	d.mu.RLock()
	acp := d.acp
	sdk := d.sdk
	d.mu.RUnlock()

	var lastErr error
	if acp != nil {
		if err := acp.ResolvePermission(dec); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	if sdk != nil {
		if err := sdk.ResolvePermission(dec); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("unknown permission request_id %q", dec.RequestID)
}

func (d *CognitorDispatcher) CancelTurn(turnID string) error {
	d.mu.RLock()
	eng := d.turnEngines[turnID]
	acp := d.acp
	sdk := d.sdk
	d.mu.RUnlock()

	if eng != nil {
		return eng.CancelTurn(turnID)
	}
	if acp != nil {
		if err := acp.CancelTurn(turnID); err == nil {
			return nil
		}
	}
	if sdk != nil {
		return sdk.CancelTurn(turnID)
	}
	return fmt.Errorf("unknown turn_id %q", turnID)
}

func (d *CognitorDispatcher) ListModels() []modelInfo {
	d.mu.RLock()
	acp := d.acp
	sdk := d.sdk
	d.mu.RUnlock()

	var models []modelInfo
	if acp != nil && acp.Available() {
		models = append(models, acp.ListModels()...)
	}
	if sdk != nil && sdk.Available() {
		models = append(models, sdk.ListModels()...)
	}
	return models
}

func (d *CognitorDispatcher) Stats() poolStatsResponse {
	d.mu.RLock()
	acp := d.acp
	sdk := d.sdk
	d.mu.RUnlock()

	var out poolStatsResponse
	if acp != nil {
		s := acp.Stats()
		out.ActiveSessions += s.ActiveSessions
		out.IdleSessions += s.IdleSessions
		out.ActiveTurns += s.ActiveTurns
		out.PIDs = append(out.PIDs, s.PIDs...)
	}
	if sdk != nil {
		s := sdk.Stats()
		out.ActiveSessions += s.ActiveSessions
		out.IdleSessions += s.IdleSessions
		out.ActiveTurns += s.ActiveTurns
		out.PIDs = append(out.PIDs, s.PIDs...)
	}
	return out
}

func (d *CognitorDispatcher) ShedIdle(req shedIdleRequest) shedIdleResponse {
	d.mu.RLock()
	acp := d.acp
	sdk := d.sdk
	d.mu.RUnlock()

	var out shedIdleResponse
	if acp != nil {
		r := acp.ShedIdle(req)
		out.ShedSessions = append(out.ShedSessions, r.ShedSessions...)
	}
	if sdk != nil {
		r := sdk.ShedIdle(req)
		out.ShedSessions = append(out.ShedSessions, r.ShedSessions...)
	}
	return out
}

func (d *CognitorDispatcher) GetEngineStatus() getCognitorEngineResponse {
	d.mu.RLock()
	cfg := d.cfg
	acp := d.acp
	sdk := d.sdk
	_, effName, _ := d.resolveEngineLocked("")
	d.mu.RUnlock()

	acpAvail := acp != nil && acp.Available()
	sdkAvail := sdk != nil && sdk.Available()
	return getCognitorEngineResponse{
		Engine:          cfg.CognitorEngine,
		EffectiveEngine: effName,
		ACPAvailable:    acpAvail,
		SDKAvailable:    sdkAvail,
		SDKLocalOpenAI:  cfg.LocalOpenAI,
		BaseURL:         cfg.BaseURL,
		Stats:           d.Stats(),
	}
}

func (d *CognitorDispatcher) SetEngine(req setCognitorEngineRequest) (getCognitorEngineResponse, error) {
	eng := strings.ToLower(strings.TrimSpace(req.Engine))
	if eng == "" {
		return getCognitorEngineResponse{}, fmt.Errorf("engine is required (want auto, acp, or sdk)")
	}
	switch eng {
	case "auto", "acp", "sdk":
	default:
		return getCognitorEngineResponse{}, fmt.Errorf("invalid cognitor engine %q (want auto, acp, or sdk)", req.Engine)
	}

	d.mu.Lock()
	nextCfg := d.cfg
	nextCfg.CognitorEngine = eng
	if req.LocalOpenAI != nil {
		nextCfg.LocalOpenAI = *req.LocalOpenAI
	}
	if strings.TrimSpace(req.BaseURL) != "" {
		nextCfg.BaseURL = strings.TrimSpace(req.BaseURL)
	}
	if nextCfg.LocalOpenAI && strings.TrimSpace(nextCfg.BaseURL) == "" {
		d.mu.Unlock()
		return getCognitorEngineResponse{}, fmt.Errorf("base_url is required when local_openai is true")
	}
	d.cfg = nextCfg
	if upd, ok := d.sdk.(configurableCognitorEngine); ok {
		upd.UpdateConfig(nextCfg)
	}
	d.mu.Unlock()

	return d.GetEngineStatus(), nil
}

func (d *CognitorDispatcher) Close() error {
	d.mu.RLock()
	acp := d.acp
	sdk := d.sdk
	d.mu.RUnlock()

	var firstErr error
	if acp != nil {
		if err := acp.Close(); err != nil {
			firstErr = err
		}
	}
	if sdk != nil {
		if err := sdk.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
