package main

type startTurnRequest struct {
	SessionID   string `json:"session_id"`
	Message     string `json:"message"`
	Mode        string `json:"mode"`             // "chat" | "copilot" | "autopilot"
	Engine      string `json:"engine,omitempty"` // optional per-turn override: "auto" | "acp" | "sdk"
	Workspace   string `json:"workspace,omitempty"`
	Model       string `json:"model,omitempty"`
	MCPURL      string `json:"mcp_url,omitempty"`
	MCPToken    string `json:"mcp_token,omitempty"`
	TraceParent string `json:"traceparent,omitempty"`
}

type startTurnResponse struct {
	TurnID string `json:"turn_id"`
	Engine string `json:"engine,omitempty"`
}

type pollTurnRequest struct {
	TurnID   string `json:"turn_id"`
	SinceSeq int    `json:"since_seq"`
	WaitMs   int    `json:"wait_ms,omitempty"`
}

type PermissionRequest struct {
	RequestID  string `json:"request_id"`
	SessionID  string `json:"session_id"`
	ToolName   string `json:"tool_name,omitempty"`
	Title      string `json:"title,omitempty"`
	Summary    string `json:"summary,omitempty"`
	RawPayload string `json:"raw_payload,omitempty"`
}

type PermissionDecision struct {
	RequestID string `json:"request_id"`
	Allow     bool   `json:"allow"`
	Reason    string `json:"reason,omitempty"`
}

type CognitorEvent struct {
	Seq         int                `json:"seq"`
	Kind        string             `json:"kind"` // "thinking" | "text" | "tool_call" | "permission_request"
	Content     string             `json:"content,omitempty"`
	Stage       string             `json:"stage,omitempty"`
	Engine      string             `json:"engine,omitempty"`
	ElapsedMs   int64              `json:"elapsed_ms,omitempty"`
	ToolName    string             `json:"tool_name,omitempty"`
	ToolID      string             `json:"tool_id,omitempty"`
	ToolStatus  string             `json:"tool_status,omitempty"`
	Arguments   string             `json:"arguments,omitempty"`
	Observation string             `json:"observation,omitempty"`
	DurationMs  int64              `json:"duration_ms,omitempty"`
	Permission  *PermissionRequest `json:"permission,omitempty"`
}

type pollTurnResponse struct {
	Events  []CognitorEvent `json:"events"`
	NextSeq int             `json:"next_seq"`
	Done    bool            `json:"done"`
	Error   string          `json:"error,omitempty"`
}

type cancelTurnRequest struct {
	TurnID string `json:"turn_id"`
}

type modelInfo struct {
	ID        string   `json:"id"`
	Provider  string   `json:"provider"`
	ModelName string   `json:"model_name"`
	Tags      []string `json:"tags,omitempty"`
}

type listModelsResponse struct {
	Models []modelInfo `json:"models"`
}

type poolStatsResponse struct {
	ActiveSessions int   `json:"active_sessions"`
	IdleSessions   int   `json:"idle_sessions"`
	ActiveTurns    int   `json:"active_turns"`
	PIDs           []int `json:"pids,omitempty"`
}

type shedIdleRequest struct {
	MaxToShed      int `json:"max_to_shed,omitempty"`
	MinIdleSeconds int `json:"min_idle_seconds,omitempty"`
}

type shedIdleResponse struct {
	ShedSessions []string `json:"shed_sessions,omitempty"`
}

type getCognitorEngineResponse struct {
	Engine          string            `json:"engine"`
	EffectiveEngine string            `json:"effective_engine"`
	ACPAvailable    bool              `json:"acp_available"`
	SDKAvailable    bool              `json:"sdk_available"`
	SDKLocalOpenAI  bool              `json:"sdk_local_openai"`
	BaseURL         string            `json:"base_url,omitempty"`
	Stats           poolStatsResponse `json:"stats"`
}

type setCognitorEngineRequest struct {
	Engine      string `json:"engine"`
	LocalOpenAI *bool  `json:"local_openai,omitempty"`
	BaseURL     string `json:"base_url,omitempty"`
}
