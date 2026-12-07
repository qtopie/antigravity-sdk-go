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
	"errors"
	"mime"
	"os"
	"path/filepath"
)

// Config types

// SDKVersion is the Go SDK version reported to the harness in ClientInfo.
const SDKVersion = "0.2.0"

const (
	DefaultModel                = "gemini-4-hydrogen"
	DefaultImageGenerationModel = "gemini-3.1-flash-lite-image"
)

type ThinkingLevel string

const (
	ThinkingLevelMinimal   ThinkingLevel = "minimal"
	ThinkingLevelLow       ThinkingLevel = "low"
	ThinkingLevelMedium    ThinkingLevel = "medium"
	ThinkingLevelHigh      ThinkingLevel = "high"
	ThinkingLevelExtraHigh ThinkingLevel = "xhigh"
)

// SessionContinuationMode controls how the harness resumes or creates a conversation.
type SessionContinuationMode string

const (
	SessionContinuationModeUnspecified    SessionContinuationMode = ""
	SessionContinuationModeResume         SessionContinuationMode = "RESUME"
	SessionContinuationModeCreateOrResume SessionContinuationMode = "CREATE_OR_RESUME"
	SessionContinuationModeCreateOnly     SessionContinuationMode = "CREATE_ONLY"
)

type GenerationConfig struct {
	ThinkingLevel *ThinkingLevel `json:"thinking_level,omitempty"`
}

type ModelEntry struct {
	Name       string           `json:"name"`
	APIKey     *string          `json:"api_key,omitempty"`
	Generation GenerationConfig `json:"generation"`
}

type ModelConfig struct {
	Default         ModelEntry `json:"default"`
	ImageGeneration ModelEntry `json:"image_generation"`
}

type GeminiConfig struct {
	APIKey *string     `json:"api_key,omitempty"`
	Models ModelConfig `json:"models"`
}

type SystemInstructionSection struct {
	Content string `json:"content"`
	Title   string `json:"title"`
}

type CustomSystemInstructions struct {
	Text string `json:"text"`
}

type TemplatedSystemInstructions struct {
	Identity *string                    `json:"identity,omitempty"`
	Sections []SystemInstructionSection `json:"sections,omitempty"`
}

// BuiltinTools
type BuiltinTool string

const (
	BuiltinToolListDir        BuiltinTool = "list_directory"
	BuiltinToolSearchDir      BuiltinTool = "search_directory"
	BuiltinToolFindFile       BuiltinTool = "find_file"
	BuiltinToolViewFile       BuiltinTool = "view_file"
	BuiltinToolCreateFile     BuiltinTool = "create_file"
	BuiltinToolEditFile       BuiltinTool = "edit_file"
	BuiltinToolRunCommand     BuiltinTool = "run_command"
	BuiltinToolAskQuestion    BuiltinTool = "ask_question"
	BuiltinToolInvokeSubagent BuiltinTool = "invoke_subagent"
	BuiltinToolRunWorkflow    BuiltinTool = "run_workflow"
	BuiltinToolGenerateImage  BuiltinTool = "generate_image"
	BuiltinToolSearchWeb      BuiltinTool = "search_web"
	BuiltinToolReadURLContent BuiltinTool = "read_url_content"
	BuiltinToolSchedule       BuiltinTool = "schedule"
	BuiltinToolFinish         BuiltinTool = "finish"

	// BuiltinToolStartSubagent is the deprecated name of BuiltinToolInvokeSubagent.
	BuiltinToolStartSubagent = BuiltinToolInvokeSubagent
)

// allBuiltinTools lists every builtin tool in declaration order.
var allBuiltinTools = []BuiltinTool{
	BuiltinToolListDir, BuiltinToolSearchDir, BuiltinToolFindFile, BuiltinToolViewFile,
	BuiltinToolCreateFile, BuiltinToolEditFile, BuiltinToolRunCommand, BuiltinToolAskQuestion,
	BuiltinToolInvokeSubagent, BuiltinToolRunWorkflow, BuiltinToolGenerateImage,
	BuiltinToolSearchWeb, BuiltinToolReadURLContent, BuiltinToolSchedule, BuiltinToolFinish,
}

// DeprecatedBuiltinTools returns the legacy tools that are off unless explicitly enabled.
func DeprecatedBuiltinTools() []BuiltinTool {
	return []BuiltinTool{BuiltinToolListDir, BuiltinToolSearchDir, BuiltinToolFindFile}
}

// DefaultBuiltinTools returns the default tool set for autonomous agents: everything
// except ask_question and the deprecated tools.
func DefaultBuiltinTools() []BuiltinTool {
	excluded := toolSet(append(DeprecatedBuiltinTools(), BuiltinToolAskQuestion))
	var out []BuiltinTool
	for _, t := range allBuiltinTools {
		if !excluded[t] {
			out = append(out, t)
		}
	}
	return out
}

// ReadOnlyBuiltinTools returns the tools that only read state.
func ReadOnlyBuiltinTools() []BuiltinTool {
	return []BuiltinTool{BuiltinToolViewFile, BuiltinToolReadURLContent, BuiltinToolSchedule, BuiltinToolFinish}
}

// FileBuiltinTools returns the tools that operate on a file path.
func FileBuiltinTools() []BuiltinTool {
	return []BuiltinTool{BuiltinToolViewFile, BuiltinToolCreateFile, BuiltinToolEditFile}
}

func toolSet(ts []BuiltinTool) map[BuiltinTool]bool {
	m := make(map[BuiltinTool]bool, len(ts))
	for _, t := range ts {
		m[t] = true
	}
	return m
}

// RunCommandConfig tunes the run_command builtin tool.
type RunCommandConfig struct {
	TimeoutSeconds *float64 `json:"timeout_seconds,omitempty"`
	EnableDaemons  bool     `json:"enable_daemons"`
	EnableSandbox  bool     `json:"enable_sandbox"`
}

type CapabilitiesConfig struct {
	EnableSubagents      bool                        `json:"enable_subagents"`
	EnabledTools         []BuiltinTool               `json:"enabled_tools,omitempty"`
	DisabledTools        []BuiltinTool               `json:"disabled_tools,omitempty"`
	CompactionThreshold  *int                        `json:"compaction_threshold,omitempty"`
	ImageModel           string                      `json:"image_model"`
	FinishToolSchemaJSON *string                     `json:"finish_tool_schema_json,omitempty"`
	MaxSubagentDepth     *int                        `json:"max_subagent_depth,omitempty"`
	AllowedSubagents     []string                    `json:"allowed_subagents,omitempty"`
	RunCommand           *RunCommandConfig           `json:"run_command,omitempty"`
	AgentBehavior        AgentBehavior               `json:"agent_behavior,omitempty"`
	ToolOutputTruncation *ToolOutputTruncationConfig `json:"tool_output_truncation,omitempty"`
	MCPMaxOutputBytes    *int32                      `json:"mcp_max_output_bytes,omitempty"`
}

// AgentBehavior controls how the agent operates.
type AgentBehavior string

const (
	AgentBehaviorAutonomous  AgentBehavior = "autonomous"
	AgentBehaviorInteractive AgentBehavior = "interactive"
	AgentBehaviorMinimal     AgentBehavior = "minimal"
)

// ToolOutputTruncationConfig caps large tool outputs.
type ToolOutputTruncationConfig struct {
	MaxTokens int32 `json:"max_tokens"`
}

// CompactionConfig configures context compaction thresholds and limits.
type CompactionConfig struct {
	TokenThreshold             *uint32 `json:"token_threshold,omitempty"`
	CheckpointIntervalTokens   *uint32 `json:"checkpoint_interval_tokens,omitempty"`
	MaxContextTokens           *uint32 `json:"max_context_tokens,omitempty"`
	SummaryPromptOverride      *string `json:"summary_prompt_override,omitempty"`
	UseModelReportedTokenCount *bool   `json:"use_model_reported_token_count,omitempty"`
	IncludeLastUserMessage     *bool   `json:"include_last_user_message,omitempty"`
}

// ModelAPIRetryConfig configures exponential backoff for transient API errors.
type ModelAPIRetryConfig struct {
	MaxRetries             *uint32  `json:"max_retries,omitempty"`
	InitialSleepDurationMs *uint32  `json:"initial_sleep_duration_ms,omitempty"`
	ExponentialMultiplier  *float64 `json:"exponential_multiplier,omitempty"`
	JitterRange            *float64 `json:"jitter_range,omitempty"`
}

// ModelOutputRetryConfig configures retries for invalid model output.
type ModelOutputRetryConfig struct {
	MaxRetries *uint32 `json:"max_retries,omitempty"`
}

// RetryConfig combines API and model output retry settings.
type RetryConfig struct {
	APIRetry         *ModelAPIRetryConfig    `json:"api_retry,omitempty"`
	ModelOutputRetry *ModelOutputRetryConfig `json:"model_output_retry,omitempty"`
}

// BudgetScope controls how budget caps are evaluated.
type BudgetScope string

const (
	BudgetScopeLifetime       BudgetScope = "LIFETIME"
	BudgetScopeForwardLooking BudgetScope = "FORWARD_LOOKING"
)

// InlineSkill defines an in-memory skill passed directly in AgentConfig.InlineSkills.
type InlineSkill struct {
	Name            string            `json:"name"`
	Description     string            `json:"description"`
	Content         string            `json:"content"`
	AllowedTools    []string          `json:"allowed_tools,omitempty"`
	DependentTools  []string          `json:"dependent_tools,omitempty"`
	DependentSkills []string          `json:"dependent_skills,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
}

// SubagentCapabilities configures builtin tools and behavior for a subagent.
type SubagentCapabilities struct {
	AgentBehavior    AgentBehavior     `json:"agent_behavior,omitempty"`
	AllowedSubagents []string          `json:"allowed_subagents,omitempty"`
	EnabledTools     []BuiltinTool     `json:"enabled_tools,omitempty"`
	DisabledTools    []BuiltinTool     `json:"disabled_tools,omitempty"`
	RunCommand       *RunCommandConfig `json:"run_command,omitempty"`
}

// SubagentInheritSkillsConfig inherits parent skills, optionally filtered or augmented.
type SubagentInheritSkillsConfig struct {
	ExtraSkillsPaths []string `json:"extra_skills_paths,omitempty"`
	SkillNames       []string `json:"skill_names,omitempty"`
}

// SubagentNoneSkillsConfig disables all skills for a subagent.
type SubagentNoneSkillsConfig struct{}

// SubagentOverrideSkillsConfig replaces parent skills with explicit skill paths.
type SubagentOverrideSkillsConfig struct {
	SkillsPaths []string `json:"skills_paths,omitempty"`
}

// SubagentSkillsConfig controls how a subagent discovers skills (at most one field set).
type SubagentSkillsConfig struct {
	InheritConfig  *SubagentInheritSkillsConfig  `json:"inherit_config,omitempty"`
	NoneConfig     *SubagentNoneSkillsConfig     `json:"none_config,omitempty"`
	OverrideConfig *SubagentOverrideSkillsConfig `json:"override_config,omitempty"`
}

// SubagentConfig configures a static subagent (mapped to proto.CustomAgent).
type SubagentConfig struct {
	Name               string                `json:"name"`
	Description        string                `json:"description"`
	SystemInstructions any                   `json:"system_instructions,omitempty"`
	Capabilities       *SubagentCapabilities `json:"capabilities,omitempty"`
	Tools              []any                 `json:"tools,omitempty"`
	Model              string                `json:"model,omitempty"`
	SkillsConfig       *SubagentSkillsConfig `json:"skills_config,omitempty"`
}

// BudgetConfig sets session-level call and token limits.
type BudgetConfig struct {
	MaxModelCalls   *int32      `json:"max_model_calls,omitempty"`
	MaxToolCalls    *int32      `json:"max_tool_calls,omitempty"`
	MaxInputTokens  *int64      `json:"max_input_tokens,omitempty"`
	MaxOutputTokens *int64      `json:"max_output_tokens,omitempty"`
	MaxTotalTokens  *int64      `json:"max_total_tokens,omitempty"`
	Scope           BudgetScope `json:"scope,omitempty"`
}

// ActiveTools resolves the set of enabled builtin tools: EnabledTools wins, otherwise
// the defaults minus DisabledTools.
func (c CapabilitiesConfig) ActiveTools() map[BuiltinTool]bool {
	if c.EnabledTools != nil {
		return toolSet(c.EnabledTools)
	}
	active := toolSet(DefaultBuiltinTools())
	for _, t := range c.DisabledTools {
		delete(active, t)
	}
	return active
}

type McpStdioServer struct {
	Name               string            `json:"name"`
	Command            string            `json:"command"`
	Type               string            `json:"type"` // always "stdio"
	Args               []string          `json:"args,omitempty"`
	Env                map[string]string `json:"env,omitempty"`
	EnabledTools       []string          `json:"enabled_tools,omitempty"`
	DisabledTools      []string          `json:"disabled_tools,omitempty"`
	TimeoutSeconds     *int32            `json:"timeout_seconds,omitempty"`
	ForceAllToolsEager bool              `json:"force_all_tools_eager,omitempty"`
}

type McpSseServer struct {
	Name    string            `json:"name"`
	URL     string            `json:"url"`
	Type    string            `json:"type"` // always "sse"
	Headers map[string]string `json:"headers,omitempty"`
}

type McpStreamableHttpServer struct {
	Name               string            `json:"name"`
	URL                string            `json:"url"`
	Type               string            `json:"type"` // always "http"
	Headers            map[string]string `json:"headers,omitempty"`
	Timeout            float64           `json:"timeout"`
	SSEReadTimeout     float64           `json:"sse_read_timeout"`
	TerminateOnClose   bool              `json:"terminate_on_close"`
	EnabledTools       []string          `json:"enabled_tools,omitempty"`
	DisabledTools      []string          `json:"disabled_tools,omitempty"`
	TimeoutSeconds     *int32            `json:"timeout_seconds,omitempty"`
	ForceAllToolsEager bool              `json:"force_all_tools_eager,omitempty"`
}

type McpServerConfig interface {
	IsMcpServerConfig()
}

func (McpStdioServer) IsMcpServerConfig()          {}
func (McpSseServer) IsMcpServerConfig()            {}
func (McpStreamableHttpServer) IsMcpServerConfig() {}

// Tool types

type ToolCall struct {
	Name          string         `json:"name"`
	Args          map[string]any `json:"args,omitempty"`
	ID            *string        `json:"id,omitempty"`
	CanonicalPath *string        `json:"canonical_path,omitempty"`
	StepID        string         `json:"step_id,omitempty"`
	ServerName    *string        `json:"server_name,omitempty"`
}

type ToolResult struct {
	Name      string  `json:"name"`
	ID        *string `json:"id,omitempty"`
	Result    any     `json:"result,omitempty"`
	Error     *string `json:"error,omitempty"`
	Exception error   `json:"-"`
}

// Step types

type UsageMetadata struct {
	PromptTokenCount        *int `json:"prompt_token_count,omitempty"`
	CachedContentTokenCount *int `json:"cached_content_token_count,omitempty"`
	CandidatesTokenCount    *int `json:"candidates_token_count,omitempty"`
	ThoughtsTokenCount      *int `json:"thoughts_token_count,omitempty"`
	TotalTokenCount         *int `json:"total_token_count,omitempty"`
	// ServiceTier is the tier the backend reported (for example "standard"), if any.
	ServiceTier *string `json:"service_tier,omitempty"`
}

type StepType string

const (
	StepTypeTextResponse  StepType = "TEXT_RESPONSE"
	StepTypeToolCall      StepType = "TOOL_CALL"
	StepTypeSystemMessage StepType = "SYSTEM_MESSAGE"
	StepTypeCompaction    StepType = "COMPACTION"
	StepTypeFinish        StepType = "FINISH"
	StepTypeThinking      StepType = "THINKING"
	StepTypeUnknown       StepType = "UNKNOWN"
)

type StepSource string

const (
	StepSourceSystem  StepSource = "SYSTEM"
	StepSourceUser    StepSource = "USER"
	StepSourceModel   StepSource = "MODEL"
	StepSourceUnknown StepSource = "UNKNOWN"
)

type StepTarget string

const (
	StepTargetUser        StepTarget = "TARGET_USER"
	StepTargetModel       StepTarget = "TARGET_MODEL"
	StepTargetEnvironment StepTarget = "TARGET_ENVIRONMENT"
	StepTargetUnspecified StepTarget = "TARGET_UNSPECIFIED"
	StepTargetUnknown     StepTarget = "UNKNOWN"
)

type StepStatus string

const (
	StepStatusActive         StepStatus = "ACTIVE"
	StepStatusDone           StepStatus = "DONE"
	StepStatusWaitingForUser StepStatus = "WAITING_FOR_USER"
	StepStatusError          StepStatus = "ERROR"
	StepStatusCanceled       StepStatus = "CANCELED"
	StepStatusUnknown        StepStatus = "UNKNOWN"
)

type Step struct {
	ID                 string         `json:"id"`
	TrajectoryID       string         `json:"trajectory_id,omitempty"`
	ParentTrajectoryID string         `json:"parent_trajectory_id,omitempty"`
	HTTPCode           int            `json:"http_code,omitempty"`
	StepIndex          int            `json:"step_index"`
	Type               StepType       `json:"type"`
	Source             StepSource     `json:"source"`
	Target             StepTarget     `json:"target"`
	Status             StepStatus     `json:"status"`
	Content            string         `json:"content"`
	ContentDelta       string         `json:"content_delta"`
	Thinking           string         `json:"thinking"`
	ThinkingDelta      string         `json:"thinking_delta"`
	ToolCalls          []ToolCall     `json:"tool_calls"`
	Error              string         `json:"error"`
	IsCompleteResponse *bool          `json:"is_complete_response,omitempty"`
	StructuredOutput   any            `json:"structured_output,omitempty"`
	UsageMetadata      *UsageMetadata `json:"usage_metadata,omitempty"`
}

// Hook types

type HookResult struct {
	Allow        bool           `json:"allow"`
	Message      string         `json:"message"`
	ModifiedArgs map[string]any `json:"modified_args,omitempty"`
}

type QuestionResponse struct {
	SelectedOptionIDs []string `json:"selected_option_ids,omitempty"`
	FreeformResponse  string   `json:"freeform_response"`
	Skipped           bool     `json:"skipped"`
}

type QuestionHookResult struct {
	Responses []QuestionResponse `json:"responses"`
	Cancelled bool               `json:"cancelled"`
}

type AskQuestionOption struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type AskQuestionEntry struct {
	Question      string              `json:"question"`
	Options       []AskQuestionOption `json:"options"`
	IsMultiSelect bool                `json:"is_multi_select"`
}

type AskQuestionInteractionSpec struct {
	Questions []AskQuestionEntry `json:"questions"`
}

// Trigger types

type TriggerDelivery string

const (
	TriggerDeliverySendImmediately TriggerDelivery = "send_immediately"
	TriggerDeliveryWaitIdle        TriggerDelivery = "wait_idle"
)

type FileChangeKind string

const (
	FileChangeKindAdded    FileChangeKind = "added"
	FileChangeKindModified FileChangeKind = "modified"
	FileChangeKindDeleted  FileChangeKind = "deleted"
)

type FileChange struct {
	Kind FileChangeKind `json:"kind"`
	Path string         `json:"path"`
}

// Content types

type ContentPrimitive interface {
	IsContentPrimitive()
}

type TextContent string

func (TextContent) IsContentPrimitive() {}

type BaseMedia struct {
	Data        []byte  `json:"data"`
	MimeType    string  `json:"mime_type"`
	Description *string `json:"description,omitempty"`
}

type Image struct {
	BaseMedia
}

func (Image) IsContentPrimitive() {}

type Document struct {
	BaseMedia
}

func (Document) IsContentPrimitive() {}

type Audio struct {
	BaseMedia
}

func (Audio) IsContentPrimitive() {}

type Video struct {
	BaseMedia
}

func (Video) IsContentPrimitive() {}

func MediaFromFile(path string, description *string) (ContentPrimitive, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	mimeType := mime.TypeByExtension(filepath.Ext(path))
	if mimeType == "" {
		return nil, errors.New("could not infer a valid MIME type for extension")
	}

	base := BaseMedia{
		Data:        data,
		MimeType:    mimeType,
		Description: description,
	}

	switch {
	case mimeType == "image/jpeg" || mimeType == "image/png" || mimeType == "image/webp" || mimeType == "image/bmp":
		return Image{base}, nil
	case mimeType == "application/pdf" || mimeType == "text/plain" || mimeType == "application/json" || mimeType == "text/html":
		return Document{base}, nil
	case mimeType == "audio/wav" || mimeType == "audio/mp3":
		return Audio{base}, nil
	case mimeType == "video/mp4" || mimeType == "video/mpeg":
		return Video{base}, nil
	default:
		return nil, errors.New("unsupported MIME type")
	}
}
