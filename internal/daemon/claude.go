package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/resource"
	"github.com/August-H/pearl-cli/internal/store"
	"github.com/August-H/pearl-cli/internal/verification"
	"github.com/August-H/pearl-cli/internal/workspacepath"
)

const (
	claudePathEnvironment = "PEARL_CLAUDE_PATH"
	claudeSessionEvent    = "claude_session"
)

// ClaudeRunner runs jobs with the Claude Code CLI the user installed, signed in
// with their own account. Pearl only starts the process and talks to it over
// its stream-json interface, the same one T3 Code uses.
type ClaudeRunner struct {
	Executable string
}

// FindClaude locates the installed Claude Code CLI. Pearl never installs it.
func FindClaude() (string, error) {
	if path, ok := findInstalledCLI(claudePathEnvironment, "claude"); ok {
		return path, nil
	}
	return "", errors.New("Claude Code is not installed; install it from https://claude.com/claude-code and sign in by running `claude`, or set " + claudePathEnvironment)
}

func (r ClaudeRunner) Run(
	ctx context.Context,
	job store.Job,
	events agent.EventSink,
	state agent.CheckpointStore,
) (string, error) {
	executable := strings.TrimSpace(r.Executable)
	if executable == "" {
		found, err := FindClaude()
		if err != nil {
			return "", err
		}
		executable = found
	}
	job.Harness = store.HarnessClaude
	run, cancel, err := startExternalRun(ctx, job, events, state, claudeSessionEvent)
	if err != nil {
		return "", err
	}
	defer cancel()
	permissions, err := agent.LoadCommandPermissions()
	if err != nil {
		return "", err
	}
	arguments, err := claudeArguments(run.settings.ClaudeModel, run.sessionID, permissions.AllowNetwork)
	if err != nil {
		return "", err
	}
	command := exec.CommandContext(run.ctx, executable, arguments...)
	command.Dir = job.ExecutionRoot()
	command.Env = ClaudeEnvironment()
	command.WaitDelay = 5 * time.Second
	var stderr codexTailBuffer
	command.Stderr = &stderr
	stdin, err := command.StdinPipe()
	if err != nil {
		return "", fmt.Errorf("connect to Claude Code: %w", err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("connect to Claude Code: %w", err)
	}
	stop, err := agent.StartProcessGroup(command)
	if err != nil {
		return "", fmt.Errorf("start Claude Code: %w", err)
	}
	defer stop()

	session := &claudeSession{
		parser: run.parser, permissions: permissions, stdin: stdin,
		pending: map[string]claudePendingTool{},
	}
	message := map[string]any{"type": "user", "message": map[string]any{
		"role": "user", "content": []map[string]string{{"type": "text", "text": run.prompt + codexQuestionReminder}},
	}}
	writeErr := session.write(message)
	readErr := session.read(stdout)
	// Preserve the read error when cancellation is only process cleanup.
	readContextErr := run.ctx.Err()
	if readErr != nil {
		cancel()
	}
	session.closeInput()
	waitErr := command.Wait()
	run.parser.saveTranscript(run.sessionID != "")

	switch {
	case readErr != nil && readContextErr == nil:
		return "", readErr
	case run.ctx.Err() != nil:
		return "", fmt.Errorf("Claude Code stopped: %w", run.ctx.Err())
	case readErr != nil:
		return "", readErr
	case session.failure != "":
		return "", errors.New(session.failure)
	case !session.finished:
		detail := strings.TrimSpace(stderr.String())
		if detail == "" && writeErr != nil {
			detail = writeErr.Error()
		}
		if detail == "" && waitErr != nil {
			detail = waitErr.Error()
		}
		if detail == "" {
			detail = "it exited before finishing the task"
		}
		return "", errors.New("Claude Code failed: " + detail)
	}
	return run.result()
}

func ClaudeEnvironment() []string {
	return agent.ProviderEnvironment("ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CONFIG_DIR",
		"DISPLAY", "WAYLAND_DISPLAY", "XDG_RUNTIME_DIR")
}

func claudeIsolationArguments(settings string) []string {
	return []string{"--setting-sources", "user", "--strict-mcp-config", "--settings", settings}
}

func claudeArguments(model, sessionID string, network bool) ([]string, error) {
	if err := validateProviderArguments(model, sessionID); err != nil {
		return nil, err
	}
	tools := "Read,Write,Edit,NotebookEdit,Glob,Grep,TodoWrite"
	if network {
		tools += ",WebFetch,WebSearch"
	}
	var deny []string
	for _, pattern := range []string{"**/.git/**", "**/.git", "**/.claude/**", "**/.mcp.json", "**/.env*"} {
		deny = append(deny, "Read("+pattern+")", "Edit("+pattern+")")
	}
	sandbox, err := json.Marshal(map[string]any{
		"disableAllHooks": true,
		"permissions":     map[string]any{"deny": deny},
		"sandbox": map[string]any{
			"enabled":                  true,
			"autoAllowBashIfSandboxed": false,
			"allowUnsandboxedCommands": false,
			"filesystem":               map[string]any{"denyRead": workspacepath.DeniedRoots(), "denyWrite": workspacepath.DeniedWriteRoots()},
		},
	})
	if err != nil {
		return nil, err
	}
	skills, _ := agent.LoadSkills()
	arguments := []string{
		"-p", "--output-format", "stream-json", "--verbose", "--input-format", "stream-json",
		"--tools", tools, "--permission-prompt-tool", "stdio", "--permission-mode", "default",
		"--append-system-prompt", codexDeveloperInstructions(skills),
	}
	arguments = append(arguments, claudeIsolationArguments(string(sandbox))...)
	if model = strings.TrimSpace(model); model != "" {
		arguments = append(arguments, "--model", model)
	}
	if sessionID != "" {
		arguments = append(arguments, "--resume", sessionID)
	}
	return arguments, nil
}

// claudeToolDecision answers one permission request. Anything Pearl doesn't
// recognize is refused, and the reason goes back to the model.
func claudeToolDecision(tool string, input map[string]any, workspace string, permissions agent.CommandPermissions) error {
	switch tool {
	case "Read", "Glob", "Grep", "LS", "NotebookRead":
		recursive := tool == "Glob" || tool == "Grep" || tool == "LS"
		key := "file_path"
		if recursive {
			key = "path"
		} else if tool == "NotebookRead" {
			key = "notebook_path"
		}
		path, err := claudeToolPath(input, key, recursive)
		if err != nil {
			return err
		}
		if tool == "Glob" {
			if err := claudeSearchPattern(input, "pattern"); err != nil {
				return err
			}
		} else if tool == "Grep" {
			if err := claudeSearchPattern(input, "glob"); err != nil {
				return err
			}
		}
		return agentMayRead(workspace, path, recursive)
	case "Edit", "MultiEdit", "Write", "NotebookEdit":
		key := "file_path"
		if tool == "NotebookEdit" {
			key = "notebook_path"
		}
		path, err := claudeToolPath(input, key, false)
		if err != nil {
			return err
		}
		return agentMayWrite(workspace, path)
	case "WebFetch", "WebSearch":
		if permissions.AllowNetwork {
			return nil
		}
		return errors.New("network access is off for Pearl jobs. Set allow_command_network in Pearl's settings to allow it")
	case "TodoWrite":
		return nil
	case "Task", "Agent", "TaskOutput", "TaskStop":
		return fmt.Errorf("Pearl doesn't allow unmanaged subagent delegation (%s) in unattended jobs", tool)
	case "ToolSearch", "Skill":
		return fmt.Errorf("Pearl doesn't allow %s in unattended jobs because ambient server and plugin tools are disabled", tool)
	case "AskUserQuestion":
		return errors.New("nobody can answer during this turn. End your turn with a final message that starts with " + codexQuestionMarker + " and your question")
	}
	return fmt.Errorf("Pearl doesn't allow %s in unattended jobs", tool)
}

func claudeSearchPattern(input map[string]any, key string) error {
	raw, present := input[key]
	if !present {
		return nil
	}
	pattern, ok := raw.(string)
	if !ok {
		return fmt.Errorf("invalid %s", key)
	}
	trimmed := strings.TrimSpace(pattern)
	if trimmed == "" {
		return nil
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) || strings.HasPrefix(trimmed, "~") {
		return errors.New("search pattern must stay inside the workspace")
	}
	if workspacepath.HasProtectedSegment(trimmed) {
		return errors.New("Pearl doesn't let agents search protected files (.git, .claude, .mcp.json, .env)")
	}
	for _, part := range strings.Split(strings.ReplaceAll(trimmed, `\`, "/"), "/") {
		if part == ".." {
			return errors.New("search pattern must stay inside the workspace")
		}
		if workspacepath.Protected(part) {
			return errors.New("Pearl doesn't let agents search protected files (.git, .claude, .mcp.json, .env)")
		}
	}
	return nil
}

func claudeToolPath(input map[string]any, key string, optional bool) (string, error) {
	for _, other := range []string{"file_path", "path", "notebook_path"} {
		if _, present := input[other]; present && other != key {
			return "", errors.New("ambiguous file paths in tool request")
		}
	}
	if _, present := input[key]; !present && optional {
		return ".", nil
	}
	path, ok := input[key].(string)
	if !ok || strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("missing or invalid %s", key)
	}
	return path, nil
}

type claudePendingTool struct {
	name      string
	command   string
	path      string
	arguments string
}

type claudeEvent struct {
	Usage        *resource.ProviderUsage `json:"usage"`
	TotalCostUSD float64                 `json:"total_cost_usd"`
	Type         string                  `json:"type"`
	Subtype      string                  `json:"subtype"`
	SessionID    string                  `json:"session_id"`
	Model        string                  `json:"model"`
	RequestID    string                  `json:"request_id"`
	Parent       string                  `json:"parent_tool_use_id"`
	Result       string                  `json:"result"`
	IsError      bool                    `json:"is_error"`
	Errors       []any                   `json:"errors"`
	Request      *struct {
		Subtype  string         `json:"subtype"`
		ToolName string         `json:"tool_name"`
		Input    map[string]any `json:"input"`
	} `json:"request"`
	Message *struct {
		Content claudeMessageContent `json:"content"`
	} `json:"message"`
}

// Decode nested content while the JSONL line is available. Keeping it as a
// RawMessage at each level copies the entire tool output twice before use.
type claudeMessageContent []claudeBlock

func (c *claudeMessageContent) UnmarshalJSON(data []byte) error {
	var blocks []claudeBlock
	// Claude can also send plain user text and other non-block content.
	// Ignore those messages without discarding the rest of the envelope.
	if len(data) > 0 && data[0] == '[' && json.Unmarshal(data, &blocks) == nil {
		*c = blocks
	} else {
		*c = nil
	}
	return nil
}

type claudeBlock struct {
	Type      string            `json:"type"`
	Text      string            `json:"text"`
	Thinking  string            `json:"thinking"`
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Input     map[string]any    `json:"input"`
	ToolUseID string            `json:"tool_use_id"`
	Content   claudeToolContent `json:"content"`
	IsError   bool              `json:"is_error"`
}

type claudeSession struct {
	parser      *codexEventParser
	permissions agent.CommandPermissions
	stdin       io.WriteCloser
	writeLock   sync.Mutex
	closeOnce   sync.Once
	pending     map[string]claudePendingTool
	reported    bool
	finished    bool
	failure     string
}

func (s *claudeSession) write(value any) error {
	s.writeLock.Lock()
	defer s.writeLock.Unlock()
	return json.NewEncoder(s.stdin).Encode(value)
}

func (s *claudeSession) closeInput() {
	s.closeOnce.Do(func() { _ = s.stdin.Close() })
}

func (s *claudeSession) read(output io.Reader) error {
	reader := bufio.NewReaderSize(output, providerReadBufferBytes)
	for {
		line, err := readProviderLine(reader)
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			var event claudeEvent
			if json.Unmarshal(trimmed, &event) == nil {
				if handleErr := s.handle(event); handleErr != nil {
					return handleErr
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read Claude Code output: %w", err)
		}
	}
}

func (s *claudeSession) handle(event claudeEvent) error {
	switch event.Type {
	case "system":
		if event.Subtype == "init" {
			return s.started(event)
		}
	case "control_request":
		return s.answerControlRequest(event)
	case "assistant":
		return s.assistantMessage(event)
	case "user":
		return s.toolResults(event)
	case "result":
		s.finished = true
		// Nothing more will be asked, so let the process exit.
		s.closeInput()
		var tokens int64
		if event.Usage != nil {
			tokens = event.Usage.Total()
		}
		if err := resource.Report(s.parser.ctx, resource.Usage{Tokens: tokens, CostUSD: event.TotalCostUSD}); err != nil {
			return err
		}
		if event.IsError || (event.Subtype != "" && event.Subtype != "success") {
			detail := strings.TrimSpace(event.Result)
			if detail == "" && len(event.Errors) > 0 {
				detail = strings.TrimSpace(fmt.Sprint(event.Errors...))
			}
			if detail == "" {
				detail = event.Subtype
			}
			s.failure = "Claude Code failed: " + detail
			return nil
		}
		if s.parser.lastAnswer == "" && s.parser.question == "" {
			return s.parser.completeItem(codexItem{Type: "agent_message", Text: event.Result})
		}
	}
	return nil
}

func (s *claudeSession) started(event claudeEvent) error {
	if event.SessionID != "" {
		if err := s.parser.emit(claudeSessionEvent, event.SessionID); err != nil {
			return err
		}
	}
	if event.Model != "" && !s.reported {
		s.reported = true
		return s.parser.emit("model", event.Model)
	}
	return nil
}

func (s *claudeSession) answerControlRequest(event claudeEvent) error {
	if event.Request == nil || event.Request.Subtype != "can_use_tool" {
		return s.write(map[string]any{"type": "control_response", "response": map[string]any{
			"subtype": "error", "request_id": event.RequestID, "error": "Pearl doesn't support this request",
		}})
	}
	input := event.Request.Input
	if input == nil {
		input = map[string]any{}
	}
	decision := map[string]any{"behavior": "allow", "updatedInput": input}
	if err := claudeToolDecision(event.Request.ToolName, input, s.parser.job.ExecutionRoot(), s.permissions); err != nil {
		decision = map[string]any{"behavior": "deny", "message": err.Error()}
	}
	return s.write(map[string]any{"type": "control_response", "response": map[string]any{
		"subtype": "success", "request_id": event.RequestID, "response": decision,
	}})
}

func claudeBlocks(event claudeEvent) []claudeBlock {
	if event.Message == nil {
		return nil
	}
	return event.Message.Content
}

func (s *claudeSession) assistantMessage(event claudeEvent) error {
	for _, block := range claudeBlocks(event) {
		var err error
		switch block.Type {
		case "text":
			// A subagent's messages are working notes, not the job's answer.
			if event.Parent == "" {
				err = s.parser.completeItem(codexItem{Type: "agent_message", Text: block.Text})
			}
		case "thinking":
			err = s.parser.completeItem(codexItem{Type: "reasoning", Text: block.Thinking})
		case "tool_use":
			err = s.toolStarted(block)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *claudeSession) toolStarted(block claudeBlock) error {
	// A Write or Edit input can include the entire file. Only keep what
	// the transcript and verification events will use when the result arrives.
	tool := claudePendingTool{name: block.Name}
	switch block.Name {
	case "Bash":
		tool.command, _ = block.Input["command"].(string)
	case "Write", "Edit", "MultiEdit", "Read":
		tool.path, _ = block.Input["file_path"].(string)
	default:
		tool.arguments = "{}"
		if data, err := json.Marshal(block.Input); err == nil {
			tool.arguments = codexTruncate(string(data))
		}
	}
	s.pending[block.ID] = tool
	switch block.Name {
	case "Bash":
		command := tool.command
		if verification.Shell(command) {
			if err := s.parser.emit("verification", verification.Event("running", command)); err != nil {
				return err
			}
		}
		return s.parser.emit("tool", "shell: "+command)
	case "Edit", "MultiEdit", "Write":
		if verification.AffectsTests(tool.path) {
			if err := s.parser.emit("verification", verification.Event("not_run", "")); err != nil {
				return err
			}
		}
		return s.parser.emit("tool", "edit: "+codexRelativePath(s.parser.job.ExecutionRoot(), tool.path))
	}
	return s.parser.emit("tool", block.Name)
}

func (s *claudeSession) toolResults(event claudeEvent) error {
	for _, block := range claudeBlocks(event) {
		if block.Type != "tool_result" {
			continue
		}
		tool, ok := s.pending[block.ToolUseID]
		if !ok {
			continue
		}
		delete(s.pending, block.ToolUseID)
		if err := s.recordTool(block, tool); err != nil {
			return err
		}
	}
	return nil
}

func (s *claudeSession) recordTool(block claudeBlock, tool claudePendingTool) error {
	output := string(block.Content)
	failure := ""
	if block.IsError {
		failure = strings.TrimSpace(output)
		if failure == "" {
			failure = "tool failed"
		}
	}
	name, arguments := claudeToolRecord(tool, s.parser.job.ExecutionRoot())
	if tool.name == "Bash" {
		command := tool.command
		if verification.Shell(command) {
			status := "passed"
			if block.IsError {
				status = "failed"
			}
			if err := s.parser.emit("verification", verification.Event(status, command)); err != nil {
				return err
			}
		}
	}
	return s.parser.recordTool(block.ToolUseID, name, arguments, codexTruncate(output), !block.IsError, failure)
}

// claudeToolRecord names a tool the way Pearl's job view expects, so changed
// files show up the same as with the other harnesses.
func claudeToolRecord(tool claudePendingTool, workspace string) (name, arguments string) {
	relative := func() string {
		data, _ := json.Marshal(map[string]string{"relative_path": codexRelativePath(workspace, tool.path)})
		return string(data)
	}
	switch tool.name {
	case "Bash":
		data, _ := json.Marshal(map[string]string{"command": tool.command})
		return "run_command", string(data)
	case "Write":
		return "create_file", relative()
	case "Edit", "MultiEdit":
		return "apply_patch", relative()
	case "Read":
		return "read_file", relative()
	}
	return tool.name, tool.arguments
}

// A tool result can be either a string or a list of content blocks.
type claudeToolContent string

func (c *claudeToolContent) UnmarshalJSON(content []byte) error {
	*c = ""
	if len(content) == 0 {
		return nil
	}
	if content[0] == '"' {
		return json.Unmarshal(content, (*string)(c))
	}
	if content[0] != '[' {
		return nil
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return nil
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	*c = claudeToolContent(strings.Join(parts, "\n"))
	return nil
}
