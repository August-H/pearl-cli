package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/resource"
	"github.com/August-H/pearl-cli/internal/store"
	"github.com/August-H/pearl-cli/internal/workspacepath"
)

const maxProviderLineBytes = 16 << 20

// The returned line is valid only until the next read from reader.
func readProviderLine(reader *bufio.Reader) ([]byte, error) {
	var line bytes.Buffer
	for {
		part, err := reader.ReadSlice('\n')
		if len(part) > maxProviderLineBytes-line.Len() {
			return nil, errors.New("provider message exceeds 16 MiB")
		}
		if line.Len() == 0 && err != bufio.ErrBufferFull {
			return part, err
		}
		line.Write(part)
		if err != bufio.ErrBufferFull {
			return line.Bytes(), err
		}
	}
}

func validateProviderArguments(model, sessionID string) error {
	for _, value := range []string{model, sessionID} {
		if strings.HasPrefix(strings.TrimSpace(value), "-") || strings.ContainsAny(value, "\x00\r\n") {
			return errors.New("invalid provider model or session ID")
		}
	}
	return nil
}

// externalRun is the setup shared by harnesses that drive a CLI the user
// installed and signed in to themselves.
type externalRun struct {
	ctx       context.Context
	settings  agent.Settings
	sessionID string
	answer    string
	prompt    string
	parser    *codexEventParser
}

func startExternalRun(
	ctx context.Context,
	job store.Job,
	events agent.EventSink,
	state agent.CheckpointStore,
	sessionEvent string,
) (*externalRun, context.CancelFunc, error) {
	release, err := resource.Acquire(ctx)
	if err != nil {
		return nil, nil, err
	}
	success := false
	defer func() {
		if !success {
			release()
		}
	}()
	settings, err := agent.LoadAgentSettings()
	if err != nil {
		return nil, nil, err
	}
	settings = settings.WithModel(job.AssignedProvider, job.AssignedModel)
	if err := agent.ValidateApprovedWorkspace(job.WorkspaceRoot, settings.Approved_workspace_roots); err != nil {
		return nil, nil, err
	}
	if err := workspacepath.CheckJobDirectory(job.ExecutionRoot()); err != nil {
		return nil, nil, err
	}
	maxDuration := time.Duration(settings.Max_job_seconds) * time.Second
	if maxDuration <= 0 {
		maxDuration = 30 * time.Minute
	}
	ctx, timeoutCancel := context.WithTimeout(ctx, maxDuration)
	var releaseOnce sync.Once
	cancel := func() { timeoutCancel(); releaseOnce.Do(release) }

	sessionID, answer, err := codexResumeState(ctx, job, state, sessionEvent)
	if err != nil {
		timeoutCancel()
		return nil, nil, err
	}
	prompt := resumePrompt(job, sessionID, answer)
	var transcript []codexTranscriptMessage
	if sessionID != "" {
		if saved, err := state.LoadTranscript(ctx, job.ID); err == nil && len(saved) > 0 {
			_ = json.Unmarshal(saved, &transcript)
		}
	}
	var eventLock sync.Mutex
	lockedEvents := func(event agent.AgentEvent) error {
		if events == nil {
			return nil
		}
		eventLock.Lock()
		defer eventLock.Unlock()
		return events(event)
	}
	if answer != "" {
		if err := lockedEvents(agent.AgentEvent{Type: codexInputUsedEvent, Data: job.InputToolCallID}); err != nil {
			timeoutCancel()
			return nil, nil, fmt.Errorf("record answer: %w", err)
		}
	}
	success = true
	return &externalRun{
		ctx: ctx, settings: settings, sessionID: sessionID, answer: answer, prompt: prompt,
		parser: &codexEventParser{
			ctx: ctx, job: job, events: lockedEvents, state: state,
			transcript: append(transcript, codexTranscriptMessage{Role: "user", Content: prompt}),
			idPrefix:   fmt.Sprintf("%s-%d-", job.Harness, time.Now().UnixNano()),
		},
	}, cancel, nil
}

func (r *externalRun) saveTranscript(state agent.CheckpointStore) {
	saved, err := json.Marshal(r.parser.transcript)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = state.SaveTranscript(ctx, r.parser.job.ID, saved)
}

// result turns the finished run into what the worker expects, including a
// question for the user when the agent ended its turn with one.
func (r *externalRun) result() (string, error) {
	if question := r.parser.question; question != "" {
		return "", &agent.UserInputRequiredError{
			ToolCallID: fmt.Sprintf("%s%d", codexQuestionIDPrefix, time.Now().UnixNano()),
			Question:   question,
		}
	}
	return r.parser.lastAnswer, nil
}

// findInstalledCLI locates a CLI the user installed. The daemon may run with a
// minimal PATH, so common install locations are checked as well.
func findInstalledCLI(pathEnvironment, name string) (string, bool) {
	if path := strings.TrimSpace(os.Getenv(pathEnvironment)); path != "" {
		return path, true
	}
	if path, err := exec.LookPath(name); err == nil {
		return path, true
	}
	candidates := []string{filepath.Join("/opt/homebrew/bin", name), filepath.Join("/usr/local/bin", name)}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append([]string{
			filepath.Join(home, ".local", "bin", name),
			filepath.Join(home, ".npm-global", "bin", name),
			filepath.Join(home, ".bun", "bin", name),
		}, candidates...)
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, true
		}
	}
	return "", false
}

// agentPath makes a path from a tool call absolute against the workspace.
func agentPath(workspace, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(workspace, path)
}

// workspaceRelativePath returns target's path relative to workspace without
// following symlinks inside workspace. It returns ok=false when target is
// outside workspace.
func workspaceRelativePath(workspace, target string) (string, string, bool) {
	canonWS, err := workspacepath.Canonical(workspace)
	if err != nil {
		return "", "", false
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", "", false
	}
	for _, base := range []string{filepath.Clean(workspace), canonWS} {
		if rel, err := filepath.Rel(base, absTarget); err == nil && filepath.IsLocal(rel) {
			return canonWS, filepath.Clean(rel), true
		}
	}
	cur := absTarget
	var tail []string
	for {
		if resolved, err := workspacepath.Canonical(cur); err == nil && resolved == canonWS {
			if len(tail) == 0 {
				return canonWS, ".", true
			}
			for i, j := 0, len(tail)-1; i < j; i, j = i+1, j-1 {
				tail[i], tail[j] = tail[j], tail[i]
			}
			rel := filepath.Join(tail...)
			if filepath.IsLocal(rel) {
				return canonWS, filepath.Clean(rel), true
			}
			return "", "", false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
	return "", "", false
}

func checkAgentRead(path, canonical string, recursive bool) error {
	if workspacepath.HasProtectedSegment(path) || workspacepath.HasProtectedSegment(canonical) {
		return fmt.Errorf("Pearl doesn't let agents read %s because access to .git and .env files is not allowed", path)
	}
	if directory, err := agent.SkillsDirectory(); err == nil && !recursive {
		skills := filepath.Join(workspacepath.CanonicalPath(filepath.Dir(directory)), "skills")
		if workspacepath.Contains(skills, canonical) && strings.EqualFold(filepath.Ext(canonical), ".md") {
			return nil
		}
	}
	if workspacepath.DeniedCanonical(canonical, recursive) {
		return fmt.Errorf("Pearl doesn't let agents read %s because it may hold credentials", path)
	}
	return nil
}

func agentMayRead(workspace, path string, recursive bool) error {
	path = agentPath(workspace, path)
	return checkAgentRead(path, workspacepath.CanonicalPath(path), recursive)
}

// agentMayWrite allows writes only inside the job's workspace, excluding
// protected paths (.git, .env*), symlinks, credentials, and user binary dirs.
func agentMayWrite(workspace, path string) error {
	path = agentPath(workspace, path)
	if workspacepath.WriteDenied(path) {
		return fmt.Errorf("Pearl doesn't let agents change %s because it may hold credentials or executables", path)
	}
	canonWS, rel, ok := workspaceRelativePath(workspace, path)
	if !ok {
		return errors.New("Pearl only lets this job change files inside its workspace: " + workspace)
	}
	if _, err := workspacepath.Resolve(canonWS, rel); err != nil {
		return err
	}
	if !workspacepath.ContainsPath(canonWS, path) {
		return errors.New("Pearl only lets this job change files inside its workspace: " + workspace)
	}
	return nil
}
