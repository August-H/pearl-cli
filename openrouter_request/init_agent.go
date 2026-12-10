package openrouter_request

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/August-H/pearl-cli/internal/chatgpt"
	"github.com/August-H/pearl-cli/internal/resource"
	"github.com/August-H/pearl-cli/internal/verification"
	"github.com/August-H/pearl-cli/internal/workspacepath"
)

const openRouterChatURL = "https://openrouter.ai/api/v1/chat/completions"

type agentToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type agentMessage struct {
	Role             string            `json:"role"`
	Content          string            `json:"content,omitempty"`
	Reasoning        string            `json:"reasoning,omitempty"`
	ReasoningDetails []json.RawMessage `json:"reasoning_details,omitempty"`
	ToolCalls        []agentToolCall   `json:"tool_calls,omitempty"`
	ToolCallID       string            `json:"tool_call_id,omitempty"`
	Name             string            `json:"name,omitempty"`
	// Model is the model OpenRouter routed the request to. It is never sent
	// back in requests or stored in the transcript.
	Model string `json:"-"`
	// Persist complete Responses output, including encrypted reasoning, for replay.
	ResponsesOutput    []json.RawMessage `json:"responses_output,omitempty"`
	ResponsesAccountID string            `json:"responses_account_id,omitempty"`
	Phase              string            `json:"phase,omitempty"`
	ResponsesRebuilt   bool              `json:"-"`
}

type agentStreamToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type agentStreamDelta struct {
	Content          string                `json:"content"`
	Reasoning        string                `json:"reasoning"`
	ReasoningContent string                `json:"reasoning_content"`
	ReasoningDetails []json.RawMessage     `json:"reasoning_details"`
	ToolCalls        []agentStreamToolCall `json:"tool_calls"`
}

type reasoningDetailText struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Summary string `json:"summary"`
}

type agentStreamChunk struct {
	Usage *struct {
		TotalTokens      int64   `json:"total_tokens"`
		PromptTokens     int64   `json:"prompt_tokens"`
		CompletionTokens int64   `json:"completion_tokens"`
		Cost             float64 `json:"cost"`
	} `json:"usage"`
	Model   string `json:"model"`
	Choices []struct {
		Delta        agentStreamDelta `json:"delta"`
		FinishReason string           `json:"finish_reason"`
	} `json:"choices"`
	Error *APIError `json:"error,omitempty"`
}

type agentToolResult struct {
	Success bool   `json:"success"`
	Result  any    `json:"result,omitempty"`
	Error   string `json:"error,omitempty"`
}

type AgentEvent struct {
	Type string
	Data string
}

type EventSink func(AgentEvent) error

const requestUserInputTool = "request_user_input"

type UserInputRequiredError struct {
	ToolCallID string
	Question   string
}

func (e *UserInputRequiredError) Error() string {
	return "user input required: " + e.Question
}

// CheckpointStore makes a run resumable and prevents an already-recorded tool
// call from being executed a second time after a retry.
type CheckpointStore interface {
	LoadTranscript(ctx context.Context, jobID string) ([]byte, error)
	SaveTranscript(ctx context.Context, jobID string, transcript []byte) error
	LoadUserInputResponse(ctx context.Context, jobID, toolCallID string) (string, bool, error)
	LoadToolResult(ctx context.Context, jobID, toolCallID string) ([]byte, bool, error)
	SaveToolResult(
		ctx context.Context,
		jobID, toolCallID, toolName, arguments string,
		result []byte,
	) error
}

// ContextCheckpointStore is an optional extension that lets a durable store
// keep the model's compactable context separate from the complete transcript.
// CheckpointStore implementations that do not provide it remain compatible;
// they retain the full transcript and rebuild model context from it on resume.
type ContextCheckpointStore interface {
	LoadAgentContext(ctx context.Context, jobID string) ([]byte, error)
	SaveAgentCheckpoint(
		ctx context.Context,
		jobID string,
		transcript, agentContext []byte,
	) error
}

type RunOptions struct {
	// Provider and Model override the selected model for this run.
	Provider      string
	Model         string
	JobID         string
	WorkspaceRoot string
	// ApprovalWorkspaceRoot overrides the directory checked against
	// approved_workspace_roots when running inside an isolated Git worktree.
	ApprovalWorkspaceRoot   string
	MaxDuration             time.Duration
	MaxFileBytes            int64
	MaxToolDepth            int
	ContextCompactionTokens int
	ContextKeepTokens       int
	SystemPrompt            string
	Tools                   []Tool
	OnlyTools               bool
	Events                  EventSink
	State                   CheckpointStore
	// FollowUp continues a finished conversation with a new user message.
	FollowUp string
	// FollowUpSaved runs once FollowUp is part of the saved transcript.
	FollowUpSaved func() error

	access *outsideAccess
}

// Tool adds a function that the model can call during a run. Parameters must
// be a JSON Schema object describing the function arguments.
type Tool struct {
	Name        string
	Description string
	Parameters  map[string]any
	Execute     func(context.Context, json.RawMessage) (any, error)
}

var sharedAgentHTTPClient = &http.Client{Timeout: 5 * time.Minute}

// Run executes one durable agent job. The caller owns process lifecycle,
// cancellation, event persistence, and checkpoint storage.
func Run(ctx context.Context, prompt string, options RunOptions) (string, error) {
	if len(strings.TrimSpace(prompt)) == 0 {
		return "", errors.New("prompt cannot be empty")
	}

	settings, err := loadAgentSettings()
	if err != nil {
		return "", err
	}
	settings = settings.WithModel(options.Provider, options.Model)
	apiKey := ""
	switch AgentProvider(settings) {
	case ProviderOpenRouter:
		apiKey, err = loadOpenRouterAPIKey()
	case ProviderChatGPT:
		var account *chatgpt.Client
		account, err = chatgpt.NewClient().Pin(ctx)
		if err == nil {
			_, err = account.AccessToken(ctx)
			ctx = context.WithValue(ctx, providerContextKey{}, account)
		}
		settings.Model = AgentModel(settings)
		if settings.Model == "" {
			return "", errors.New("choose a ChatGPT model with `pearl model`")
		}
	default:
		return "", errors.New("Pearl's own agent loop can't use this provider; choose a model with `pearl model`")
	}
	if err != nil {
		return "", err
	}

	maxDepth := options.MaxToolDepth
	if maxDepth <= 0 {
		maxDepth = settings.Max_depth
	}
	if maxDepth <= 0 {
		maxDepth = 8
	}

	maxDuration := options.MaxDuration
	if maxDuration <= 0 && settings.Max_job_seconds > 0 {
		maxDuration = time.Duration(settings.Max_job_seconds) * time.Second
	}
	if maxDuration <= 0 {
		maxDuration = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, maxDuration)
	defer cancel()

	workspaceRoot := strings.TrimSpace(options.WorkspaceRoot)
	if workspaceRoot == "" {
		workspaceRoot, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
	}
	workspaceRoot, err = filepath.Abs(workspaceRoot)
	if err != nil {
		return "", fmt.Errorf("resolve workspace root: %w", err)
	}
	workspaceInfo, err := os.Stat(workspaceRoot)
	if err != nil {
		return "", fmt.Errorf("inspect workspace root: %w", err)
	}
	if !workspaceInfo.IsDir() {
		return "", fmt.Errorf("workspace root %q is not a directory", workspaceRoot)
	}
	approvalRoot := strings.TrimSpace(options.ApprovalWorkspaceRoot)
	if approvalRoot == "" {
		approvalRoot = workspaceRoot
	}
	if err := validateApprovedWorkspace(approvalRoot, settings.Approved_workspace_roots); err != nil {
		return "", err
	}
	if err := workspacepath.CheckJobDirectory(workspaceRoot); err != nil {
		return "", err
	}

	maxFileBytes := options.MaxFileBytes
	if maxFileBytes <= 0 {
		maxFileBytes = settings.Max_file_bytes
	}
	if maxFileBytes <= 0 {
		maxFileBytes = 4 << 20
	}

	messages := make([]agentMessage, 0, 2)
	if systemPrompt := strings.TrimSpace(options.SystemPrompt); systemPrompt != "" {
		messages = append(messages, agentMessage{Role: "system", Content: systemPrompt})
	}
	if !options.OnlyTools {
		if skills, err := LoadSkills(); err == nil && len(skills) > 0 {
			messages = append(messages, agentMessage{Role: "system", Content: skillsSystemPrompt(skills)})
		}
	}
	messages = append(messages, agentMessage{Role: "user", Content: prompt})
	transcriptMessages := append([]agentMessage(nil), messages...)
	loadedTranscript := false
	if options.State != nil && options.JobID != "" {
		transcript, err := options.State.LoadTranscript(ctx, options.JobID)
		if err != nil {
			return "", fmt.Errorf("load agent transcript: %w", err)
		}
		if len(transcript) > 0 {
			loadedTranscript = true
			if err := json.Unmarshal(transcript, &transcriptMessages); err != nil {
				return "", fmt.Errorf("decode agent transcript: %w", err)
			}
			if len(transcriptMessages) == 0 {
				transcriptMessages = []agentMessage{{Role: "user", Content: prompt}}
			}
			messages = append([]agentMessage(nil), transcriptMessages...)
			if contextState, ok := options.State.(ContextCheckpointStore); ok {
				agentContext, err := contextState.LoadAgentContext(ctx, options.JobID)
				if err != nil {
					return "", fmt.Errorf("load agent context: %w", err)
				}
				if len(agentContext) > 0 {
					if err := json.Unmarshal(agentContext, &messages); err != nil {
						return "", fmt.Errorf("decode agent context: %w", err)
					}
					if len(messages) == 0 {
						messages = append([]agentMessage(nil), transcriptMessages...)
					}
				}
			}
		} else if err := saveAgentState(ctx, options, transcriptMessages, messages); err != nil {
			return "", err
		}
	}

	followUp := strings.TrimSpace(options.FollowUp)
	if followUp != "" && loadedTranscript && len(transcriptMessages) > 0 {
		lastMessage := transcriptMessages[len(transcriptMessages)-1]
		if lastMessage.Role == "user" && lastMessage.Content == followUp {
			followUp = ""
		}
	}
	if !loadedTranscript {
		followUp = ""
	}
	if !options.OnlyTools {
		options.access = newOutsideAccess(
			outsideAccessTask(transcriptMessages, followUp),
			workspacepath.CanonicalPath(workspaceRoot),
			transcriptMessages,
			func(ctx context.Context, task string, request outsideRequest) (outsideDecision, error) {
				return reviewOutsideAccess(ctx, apiKey, settings.Model, task, request)
			},
		)
	}
	if loadedTranscript && followUp == "" && len(transcriptMessages) > 0 {
		lastMessage := transcriptMessages[len(transcriptMessages)-1]
		if lastMessage.Role == "assistant" && len(lastMessage.ToolCalls) == 0 {
			return lastMessage.Content, nil
		}
	}
	completedMessages, err := completePendingToolCallsWithSave(
		ctx, messages, options, workspaceRoot, maxFileBytes,
		func(toolMessage agentMessage, activeMessages []agentMessage) error {
			if !hasToolResult(transcriptMessages, toolMessage.ToolCallID) {
				transcriptMessages = append(transcriptMessages, toolMessage)
			}
			return saveAgentState(ctx, options, transcriptMessages, activeMessages)
		},
	)
	if err != nil {
		return "", err
	}
	messages = completedMessages
	if followUp != "" {
		message := agentMessage{Role: "user", Content: followUp}
		transcriptMessages = append(transcriptMessages, message)
		messages = append(messages, message)
		if err := saveAgentState(ctx, options, transcriptMessages, messages); err != nil {
			return "", err
		}
		if options.FollowUpSaved != nil {
			if err := options.FollowUpSaved(); err != nil {
				return "", fmt.Errorf("record follow-up: %w", err)
			}
		}
	}

	toolDepth := countToolRounds(transcriptMessages)
	compactionTokens := options.ContextCompactionTokens
	if compactionTokens <= 0 {
		compactionTokens = settings.Context_compaction_tokens
	}
	if compactionTokens <= 0 {
		compactionTokens = defaultContextCompactionTokens
	}
	keepTokens := options.ContextKeepTokens
	if keepTokens <= 0 {
		keepTokens = settings.Context_keep_tokens
	}
	if keepTokens <= 0 {
		keepTokens = defaultContextKeepTokens
	}
	if keepTokens >= compactionTokens {
		keepTokens = compactionTokens / 3
		if keepTokens <= 0 {
			keepTokens = 1
		}
	}

	routedModel := ""
	for {
		compactedMessages, compaction := compactAgentContext(
			ctx,
			sharedAgentHTTPClient,
			apiKey,
			settings.Model,
			messages,
			agentTools(options),
			compactionTokens,
			keepTokens,
		)
		if compaction.Compacted {
			messages = compactedMessages
			if err := saveAgentState(ctx, options, transcriptMessages, messages); err != nil {
				return "", err
			}
			if options.Events != nil {
				data := fmt.Sprintf(
					"Compacted %d earlier messages; estimated context %d to %d tokens.",
					compaction.MessageCount,
					compaction.BeforeTokens,
					compaction.AfterTokens,
				)
				if compaction.Fallback {
					data += " Used a local fallback summary."
				}
				if err := options.Events(AgentEvent{Type: "context", Data: data}); err != nil {
					return "", fmt.Errorf("emit context event: %w", err)
				}
			}
		}

		assistantMessage, err := requestAgentCompletion(
			ctx,
			sharedAgentHTTPClient,
			apiKey,
			settings.Model,
			messages,
			options.Events,
			agentTools(options),
		)
		if err != nil {
			return "", err
		}
		if assistantMessage.ResponsesRebuilt {
			clearResponsesHistory(messages)
			clearResponsesHistory(transcriptMessages)
		}
		if (strings.TrimSpace(settings.Model) == FreeTierModel || AgentProvider(settings) == ProviderChatGPT) && options.Events != nil &&
			assistantMessage.Model != "" && assistantMessage.Model != routedModel {
			routedModel = assistantMessage.Model
			if err := options.Events(AgentEvent{Type: "model", Data: routedModel}); err != nil {
				return "", fmt.Errorf("emit model event: %w", err)
			}
		}

		messages = append(messages, assistantMessage)
		transcriptMessages = append(transcriptMessages, assistantMessage)
		if err := saveAgentState(ctx, options, transcriptMessages, messages); err != nil {
			return "", err
		}
		if len(assistantMessage.ToolCalls) == 0 {
			return assistantMessage.Content, nil
		}
		if toolDepth >= maxDepth {
			return "", fmt.Errorf("agent exceeded maximum tool depth of %d", maxDepth)
		}

		for _, call := range assistantMessage.ToolCalls {
			if options.Events != nil {
				if err := options.Events(AgentEvent{Type: "tool", Data: call.Function.Name}); err != nil {
					return "", fmt.Errorf("emit tool event: %w", err)
				}
			}
			toolMessage, err := executeAgentTool(
				ctx, call, options, workspaceRoot, maxFileBytes,
			)
			if err != nil {
				return "", err
			}
			messages = append(messages, toolMessage)
			transcriptMessages = append(transcriptMessages, toolMessage)
			if err := saveAgentState(ctx, options, transcriptMessages, messages); err != nil {
				return "", err
			}
		}
		toolDepth++
	}
}

// countToolRounds counts tool rounds since the latest user message, so each
// follow-up gets its own tool budget.
func countToolRounds(messages []agentMessage) int {
	rounds := 0
	for _, message := range messages {
		switch {
		case message.Role == "user":
			rounds = 0
		case message.Role == "assistant" && len(message.ToolCalls) > 0:
			rounds++
		}
	}
	return rounds
}

func completePendingToolCalls(
	ctx context.Context,
	messages []agentMessage,
	options RunOptions,
	workspaceRoot string,
	maxFileBytes int64,
) ([]agentMessage, error) {
	return completePendingToolCallsWithSave(
		ctx,
		messages,
		options,
		workspaceRoot,
		maxFileBytes,
		func(_ agentMessage, activeMessages []agentMessage) error {
			return saveTranscript(ctx, options, activeMessages)
		},
	)
}

func completePendingToolCallsWithSave(
	ctx context.Context,
	messages []agentMessage,
	options RunOptions,
	workspaceRoot string,
	maxFileBytes int64,
	save func(agentMessage, []agentMessage) error,
) ([]agentMessage, error) {
	assistantIndex := -1
	for index := len(messages) - 1; index >= 0; index-- {
		if messages[index].Role == "assistant" {
			assistantIndex = index
			break
		}
	}
	if assistantIndex < 0 || len(messages[assistantIndex].ToolCalls) == 0 {
		return messages, nil
	}
	completed := make(map[string]bool)
	for _, message := range messages[assistantIndex+1:] {
		if message.Role == "tool" {
			completed[message.ToolCallID] = true
		}
	}
	for _, call := range messages[assistantIndex].ToolCalls {
		if completed[call.ID] {
			continue
		}
		if options.Events != nil {
			if err := options.Events(AgentEvent{Type: "tool", Data: call.Function.Name}); err != nil {
				return nil, fmt.Errorf("emit resumed tool event: %w", err)
			}
		}
		toolMessage, err := executeAgentTool(ctx, call, options, workspaceRoot, maxFileBytes)
		if err != nil {
			return nil, err
		}
		messages = append(messages, toolMessage)
		if save != nil {
			if err := save(toolMessage, messages); err != nil {
				return nil, err
			}
		}
	}
	return messages, nil
}

func hasToolResult(messages []agentMessage, toolCallID string) bool {
	for _, message := range messages {
		if message.Role == "tool" && message.ToolCallID == toolCallID {
			return true
		}
	}
	return false
}

func saveTranscript(ctx context.Context, options RunOptions, messages []agentMessage) error {
	if options.State == nil || options.JobID == "" {
		return nil
	}
	transcript, err := json.Marshal(messages)
	if err != nil {
		return fmt.Errorf("encode agent transcript: %w", err)
	}
	if err := options.State.SaveTranscript(ctx, options.JobID, transcript); err != nil {
		return fmt.Errorf("save agent transcript: %w", err)
	}
	return nil
}

func saveAgentState(
	ctx context.Context,
	options RunOptions,
	transcriptMessages, contextMessages []agentMessage,
) error {
	if options.State == nil || options.JobID == "" {
		return nil
	}
	transcript, err := json.Marshal(transcriptMessages)
	if err != nil {
		return fmt.Errorf("encode agent transcript: %w", err)
	}
	contextState, ok := options.State.(ContextCheckpointStore)
	if !ok {
		if err := options.State.SaveTranscript(ctx, options.JobID, transcript); err != nil {
			return fmt.Errorf("save agent transcript: %w", err)
		}
		return nil
	}
	agentContext, err := json.Marshal(contextMessages)
	if err != nil {
		return fmt.Errorf("encode agent context: %w", err)
	}
	if err := contextState.SaveAgentCheckpoint(
		ctx, options.JobID, transcript, agentContext,
	); err != nil {
		return fmt.Errorf("save agent checkpoint: %w", err)
	}
	return nil
}

func validateApprovedWorkspace(workspaceRoot string, approvedRoots []string) error {
	if len(approvedRoots) == 0 {
		return nil
	}
	workspaceRoot, err := workspacepath.Canonical(workspaceRoot)
	if err != nil {
		return err
	}
	for _, approvedRoot := range approvedRoots {
		approvedRoot = strings.TrimSpace(approvedRoot)
		if approvedRoot == "" {
			continue
		}
		absoluteRoot, err := workspacepath.Canonical(approvedRoot)
		if err != nil {
			continue
		}
		relative, err := filepath.Rel(absoluteRoot, workspaceRoot)
		if err == nil && relative != ".." &&
			!strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
			return nil
		}
	}
	return fmt.Errorf("workspace %q is not beneath an approved workspace root", workspaceRoot)
}

func ValidateApprovedWorkspace(workspaceRoot string, approvedRoots []string) error {
	return validateApprovedWorkspace(workspaceRoot, approvedRoots)
}

func LoadAgentSettings() (Settings, error) {
	return loadAgentSettings()
}

func loadAgentSettings() (Settings, error) {
	settingsFiles := pearlConfigFiles("settings.json", false)
	for _, settingsPath := range settingsFiles {
		settingsFile, err := os.Open(settingsPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return Settings{}, fmt.Errorf("open %s: %w", settingsPath, err)
		}

		var settings Settings
		decodeErr := json.NewDecoder(settingsFile).Decode(&settings)
		closeErr := settingsFile.Close()
		if decodeErr != nil {
			return Settings{}, fmt.Errorf("decode %s: %w", settingsPath, decodeErr)
		}
		if closeErr != nil {
			return Settings{}, fmt.Errorf("close %s: %w", settingsPath, closeErr)
		}
		if settings.Model == "" {
			return Settings{}, fmt.Errorf("%s does not specify a model", settingsPath)
		}
		return settings, nil
	}

	return Settings{}, fmt.Errorf(
		"settings.json not found; create %s",
		settingsFiles[0],
	)
}

func requestAgentCompletion(
	ctx context.Context,
	client *http.Client,
	apiKey string,
	model string,
	messages []agentMessage,
	events EventSink,
	tools []map[string]any,
) (agentMessage, error) {
	return requestAgentCompletionWithReasoning(
		ctx, client, apiKey, model, messages, events, tools, true,
	)
}

func requestAgentCompletionWithReasoning(
	ctx context.Context,
	client *http.Client,
	apiKey string,
	model string,
	messages []agentMessage,
	events EventSink,
	tools []map[string]any,
	reasoningEnabled bool,
) (agentMessage, error) {
	release, err := resource.Acquire(ctx)
	if err != nil {
		return agentMessage{}, err
	}
	defer release()
	if _, ok := ctx.Value(providerContextKey{}).(*chatgpt.Client); ok {
		return requestChatGPTCompletion(ctx, client, model, messages, events, tools)
	}
	// Responses replay state belongs only to ChatGPT, never to OpenRouter.
	messages = append([]agentMessage(nil), messages...)
	for i := range messages {
		messages[i].ResponsesOutput = nil
		messages[i].ResponsesAccountID = ""
		messages[i].Phase = ""
	}
	payload := map[string]any{
		"model":     model,
		"messages":  messages,
		"reasoning": Reasoning{Enabled: reasoningEnabled},
		"stream":    true,
	}
	if len(tools) > 0 {
		payload["tools"] = tools
		payload["tool_choice"] = "auto"
		payload["parallel_tool_calls"] = false
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return agentMessage{}, fmt.Errorf("encode agent request: %w", err)
	}

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		openRouterChatURL,
		bytes.NewReader(body),
	)
	if err != nil {
		return agentMessage{}, fmt.Errorf("create OpenRouter request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := client.Do(req)
	if err != nil {
		return agentMessage{}, fmt.Errorf("send OpenRouter request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		responseBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if readErr != nil {
			return agentMessage{}, fmt.Errorf("read OpenRouter error response: %w", readErr)
		}
		return agentMessage{}, fmt.Errorf(
			"OpenRouter returned %s: %s",
			resp.Status,
			strings.TrimSpace(string(responseBody)),
		)
	}

	assistantMessage := agentMessage{Role: "assistant"}
	streamScanner := bufio.NewScanner(resp.Body)
	streamScanner.Buffer(make([]byte, 64*1024), 4<<20)
	sawChoice := false
	sawDone := false
	finishReason := ""
	emit := func(eventType, data string) error {
		if data == "" || events == nil {
			return nil
		}
		return events(AgentEvent{Type: eventType, Data: data})
	}

	for streamScanner.Scan() {
		line := streamScanner.Text()
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}

		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			sawDone = true
			break
		}

		var chunk agentStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return agentMessage{}, fmt.Errorf("decode OpenRouter stream: %w", err)
		}
		if chunk.Error != nil {
			return agentMessage{}, fmt.Errorf(
				"OpenRouter stream error (%v): %s",
				chunk.Error.Code,
				chunk.Error.Message,
			)
		}
		if chunk.Usage != nil {
			tokens := chunk.Usage.TotalTokens
			if tokens == 0 {
				tokens = chunk.Usage.PromptTokens + chunk.Usage.CompletionTokens
			}
			if err := resource.Report(ctx, resource.Usage{Tokens: tokens, CostUSD: chunk.Usage.Cost}); err != nil {
				return agentMessage{}, err
			}
		}
		if assistantMessage.Model == "" {
			assistantMessage.Model = strings.TrimSpace(chunk.Model)
		}

		for _, choice := range chunk.Choices {
			sawChoice = true
			if choice.FinishReason != "" {
				finishReason = choice.FinishReason
			}
			reasoning := choice.Delta.Reasoning
			if reasoning == "" {
				reasoning = choice.Delta.ReasoningContent
			}
			if reasoning != "" {
				assistantMessage.Reasoning += reasoning
				if err := emit("reasoning", reasoning); err != nil {
					return agentMessage{}, fmt.Errorf("emit reasoning event: %w", err)
				}
			}

			for _, detail := range choice.Delta.ReasoningDetails {
				assistantMessage.ReasoningDetails = append(
					assistantMessage.ReasoningDetails,
					detail,
				)
				if reasoning == "" {
					if err := emit("reasoning", printableReasoningDetail(detail)); err != nil {
						return agentMessage{}, fmt.Errorf("emit reasoning event: %w", err)
					}
				}
			}

			if choice.Delta.Content != "" {
				assistantMessage.Content += choice.Delta.Content
				if err := emit("answer", choice.Delta.Content); err != nil {
					return agentMessage{}, fmt.Errorf("emit answer event: %w", err)
				}
			}
			for _, toolCallDelta := range choice.Delta.ToolCalls {
				if err := mergeAgentToolCall(
					&assistantMessage.ToolCalls,
					toolCallDelta,
				); err != nil {
					return agentMessage{}, err
				}
			}
		}
	}

	if err := streamScanner.Err(); err != nil {
		return agentMessage{}, fmt.Errorf("read OpenRouter stream: %w", err)
	}
	if !sawChoice {
		return agentMessage{}, errors.New("OpenRouter stream returned no choices")
	}
	if !sawDone {
		return agentMessage{}, errors.New("OpenRouter stream ended before completion; retry the job to continue")
	}
	if finishReason != "" && finishReason != "stop" && finishReason != "tool_calls" {
		return agentMessage{}, fmt.Errorf("OpenRouter response is incomplete (finish_reason=%s); retry the job to continue", finishReason)
	}
	if len(assistantMessage.ReasoningDetails) > 0 {
		assistantMessage.Reasoning = ""
	}

	return assistantMessage, nil
}

func printableReasoningDetail(detail json.RawMessage) string {
	var reasoningDetail reasoningDetailText
	if err := json.Unmarshal(detail, &reasoningDetail); err != nil {
		return ""
	}

	switch reasoningDetail.Type {
	case "reasoning.text":
		return reasoningDetail.Text
	case "reasoning.summary":
		return reasoningDetail.Summary
	default:
		return ""
	}
}

func mergeAgentToolCall(
	toolCalls *[]agentToolCall,
	delta agentStreamToolCall,
) error {
	if delta.Index < 0 || delta.Index > 1000 {
		return fmt.Errorf("invalid streamed tool-call index %d", delta.Index)
	}

	for len(*toolCalls) <= delta.Index {
		*toolCalls = append(*toolCalls, agentToolCall{})
	}

	toolCall := &(*toolCalls)[delta.Index]
	if delta.ID != "" {
		toolCall.ID = delta.ID
	}
	if delta.Type != "" {
		toolCall.Type = delta.Type
	}
	toolCall.Function.Name += delta.Function.Name
	toolCall.Function.Arguments += delta.Function.Arguments

	return nil
}

func newAgentTool(
	name string,
	description string,
	properties map[string]any,
	required ...string,
) map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        name,
			"description": description,
			"parameters": map[string]any{
				"type":                 "object",
				"properties":           properties,
				"required":             required,
				"additionalProperties": false,
			},
		},
	}
}

func allowedAgentTools() []map[string]any {
	path := map[string]any{
		"type":        "string",
		"description": agentPathDescription,
	}

	return []map[string]any{
		newAgentTool(
			requestUserInputTool,
			"Pause this job and ask the user one concrete question when their decision, clarification, or authorization is required before work can safely continue. The job resumes with the same context after the user responds.",
			map[string]any{
				"question": map[string]any{
					"type":        "string",
					"description": "The specific question the user must answer to unblock the job",
				},
			},
			"question",
		),
		newAgentTool(
			"view_file_tree",
			"List files and directories beneath a project directory.",
			map[string]any{"relative_path": path},
			"relative_path",
		),
		newAgentTool(
			"read_file_contents",
			"Read the complete contents of a project file before editing it.",
			map[string]any{"relative_path": path},
			"relative_path",
		),
		newAgentTool(
			"create_file",
			"Create a new empty file. If it already exists, report that without changing it.",
			map[string]any{"relative_path": path},
			"relative_path",
		),
		newAgentTool(
			"write_to_file",
			"Replace the complete contents of an existing project file.",
			map[string]any{
				"relative_path": path,
				"content": map[string]any{
					"type":        "string",
					"description": "Complete replacement contents for the file",
				},
			},
			"relative_path",
			"content",
		),
	}
}

func agentTools(options RunOptions) []map[string]any {
	tools := make([]map[string]any, 0, len(options.Tools)+5)
	if !options.OnlyTools {
		tools = append(tools, allowedAgentTools()...)
		tools = append(tools, workspaceToolDefinitions()...)
		tools = append(tools, requestOutsideAccessToolDefinition())
		if skills, err := LoadSkills(); err == nil && len(skills) > 0 {
			tools = append(tools, readSkillToolDefinition())
		}
	}
	for _, tool := range options.Tools {
		if strings.TrimSpace(tool.Name) == "" || tool.Execute == nil {
			continue
		}
		parameters := tool.Parameters
		if parameters == nil {
			parameters = map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			}
		}
		tools = append(tools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        tool.Name,
				"description": tool.Description,
				"parameters":  parameters,
			},
		})
	}
	return tools
}

func executeAgentTool(
	ctx context.Context,
	call agentToolCall,
	options RunOptions,
	workspaceRoot string,
	maxFileBytes int64,
) (agentMessage, error) {
	if err := ctx.Err(); err != nil {
		return agentMessage{}, err
	}
	if options.State != nil && options.JobID != "" && call.ID != "" {
		cached, found, err := options.State.LoadToolResult(ctx, options.JobID, call.ID)
		if err != nil {
			return agentMessage{}, fmt.Errorf("load tool result: %w", err)
		}
		if found {
			if call.Function.Name == requestOutsideAccessTool {
				options.access.remember(cached)
			}
			if options.Events != nil {
				if err := options.Events(AgentEvent{Type: "tool_cached", Data: call.Function.Name}); err != nil {
					return agentMessage{}, fmt.Errorf("emit cached tool event: %w", err)
				}
			}
			return toolResultMessage(call, cached), nil
		}
	}

	var result agentToolResult
	if call.Function.Name == requestUserInputTool {
		resolved, err := resolveUserInputTool(ctx, call, options)
		if err != nil {
			return agentMessage{}, err
		}
		result = resolved
	} else if call.Function.Name == requestOutsideAccessTool && !options.OnlyTools {
		resolved, err := options.access.handle(ctx, call, options)
		if err != nil {
			return agentMessage{}, err
		}
		result = resolved
	} else if custom, found := customAgentTool(options.Tools, call.Function.Name); found {
		value, err := custom.Execute(ctx, json.RawMessage(call.Function.Arguments))
		if err != nil {
			result = agentToolResult{Error: err.Error()}
		} else {
			result = agentToolResult{Success: true, Result: value}
		}
	} else if options.OnlyTools {
		result = agentToolResult{Error: "tool is unavailable for this run"}
	} else if call.Function.Name == readSkillTool {
		result = runReadSkillTool(ctx, call)
	} else if call.Function.Name == "run_command" {
		result = runWorkspaceCommandWithEvents(ctx, call, workspaceRoot, options.access, options.Events)
	} else {
		result = runFileTool(ctx, call, workspaceRoot, maxFileBytes, options.access)
	}
	content, err := json.Marshal(result)
	if err != nil {
		content = []byte(`{"success":false,"error":"could not encode tool result"}`)
	}
	if options.State != nil && options.JobID != "" && call.ID != "" {
		if err := options.State.SaveToolResult(
			ctx, options.JobID, call.ID, call.Function.Name,
			call.Function.Arguments, content,
		); err != nil {
			return agentMessage{}, fmt.Errorf("save tool result: %w", err)
		}
	}
	if options.Events != nil {
		if result.Success && (call.Function.Name == "write_to_file" || call.Function.Name == "apply_patch" || call.Function.Name == "create_file") {
			var input struct {
				Path string `json:"relative_path"`
			}
			_ = json.Unmarshal([]byte(call.Function.Arguments), &input)
			if verification.AffectsTests(input.Path) {
				if err := options.Events(AgentEvent{Type: "verification", Data: verification.Event("not_run", "")}); err != nil {
					return agentMessage{}, err
				}
			}
		}
		if command, ok := result.Result.(commandResult); ok && call.Function.Name == "run_command" {
			var input struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			}
			_ = json.Unmarshal([]byte(call.Function.Arguments), &input)
			if verification.Command(input.Command, input.Args) {
				status := "failed"
				if command.ExitCode == 0 && !command.TimedOut && !command.Cancelled {
					status = "passed"
				}
				if err := options.Events(AgentEvent{Type: "verification", Data: verification.Event(status, strings.Join(append([]string{input.Command}, input.Args...), " "))}); err != nil {
					return agentMessage{}, err
				}
			}
		}
		if err := options.Events(AgentEvent{Type: "tool_result", Data: string(content)}); err != nil {
			return agentMessage{}, fmt.Errorf("emit tool result event: %w", err)
		}
	}
	return toolResultMessage(call, content), nil
}

func customAgentTool(tools []Tool, name string) (Tool, bool) {
	for _, tool := range tools {
		if tool.Name == name && tool.Execute != nil {
			return tool, true
		}
	}
	return Tool{}, false
}

func resolveUserInputTool(
	ctx context.Context,
	call agentToolCall,
	options RunOptions,
) (agentToolResult, error) {
	var arguments struct {
		Question string `json:"question"`
	}
	if err := json.Unmarshal([]byte(call.Function.Arguments), &arguments); err != nil {
		return agentToolResult{Error: fmt.Sprintf("decode arguments: %v", err)}, nil
	}
	question := strings.TrimSpace(arguments.Question)
	if question == "" {
		return agentToolResult{Error: "question cannot be empty"}, nil
	}
	if len(question) > 16<<10 {
		return agentToolResult{Error: "question is too long"}, nil
	}
	if call.ID == "" {
		return agentToolResult{}, errors.New("request_user_input tool call is missing an ID")
	}
	if options.State == nil || options.JobID == "" {
		return agentToolResult{Error: "interactive user input is unavailable for this run"}, nil
	}
	response, found, err := options.State.LoadUserInputResponse(ctx, options.JobID, call.ID)
	if err != nil {
		return agentToolResult{}, fmt.Errorf("load user input response: %w", err)
	}
	if !found {
		return agentToolResult{}, &UserInputRequiredError{
			ToolCallID: call.ID,
			Question:   question,
		}
	}
	return agentToolResult{
		Success: true,
		Result:  map[string]string{"answer": response},
	}, nil
}

func toolResultMessage(call agentToolCall, content []byte) agentMessage {
	return agentMessage{
		Role:       "tool",
		Content:    string(content),
		ToolCallID: call.ID,
		Name:       call.Function.Name,
	}
}

func runAgentTool(call agentToolCall, workspaceRoot string, maxFileBytes int64) agentToolResult {
	return runFileTool(context.Background(), call, workspaceRoot, maxFileBytes, nil)
}

func safeAgentPath(workspaceRoot, relativePath string) (string, error) {
	return workspacepath.Resolve(workspaceRoot, relativePath)
}
