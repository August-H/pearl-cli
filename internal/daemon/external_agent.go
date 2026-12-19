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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/resource"
	"github.com/August-H/pearl-cli/internal/store"
	"github.com/August-H/pearl-cli/internal/workspacepath"
)

const (
	providerReadBufferBytes = 8 << 10
	maxProviderLineBytes    = 16 << 20
)

// The returned line is valid only until the next read from reader.
func readProviderLine(reader *bufio.Reader) ([]byte, error) {
	// Most messages fit in the reader. For long ones, join the fragments
	// once at their exact size instead of repeatedly copying a growing line.
	var parts [][]byte
	size := 0
	for {
		part, err := reader.ReadSlice('\n')
		size += len(part)
		if size > maxProviderLineBytes {
			return nil, errors.New("provider message exceeds 16 MiB")
		}
		if err != bufio.ErrBufferFull {
			if len(parts) == 0 {
				return part, err
			}
			return bytes.Join(append(parts, part), nil), err
		}
		parts = append(parts, bytes.Clone(part))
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
			transcript: []codexTranscriptMessage{{Role: "user", Content: prompt}},
			idPrefix:   fmt.Sprintf("%s-%d-", job.Harness, time.Now().UnixNano()),
		},
	}, cancel, nil
}

// The CLI resumes from its own session. Pearl only needs the earlier audit
// transcript at checkpoint time, when it can append the new messages without
// decoding every past tool result into long-lived Go strings.
func (p *codexEventParser) saveTranscript(resumed bool) {
	saved, err := json.Marshal(p.transcript)
	if err != nil {
		return
	}
	p.transcript = nil
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if resumed {
		previous, err := p.state.LoadTranscript(ctx, p.job.ID)
		if err != nil {
			// Never overwrite a resumable history we couldn't read.
			return
		}
		previous = bytes.TrimSpace(previous)
		if len(previous) > 2 && previous[0] == '[' && json.Valid(previous) &&
			len(bytes.TrimSpace(previous[1:len(previous)-1])) != 0 {
			saved = slices.Concat(previous[:len(previous)-1], []byte{','}, saved[1:])
		}
	}
	_ = p.state.SaveTranscript(ctx, p.job.ID, saved)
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
// following symlinks inside workspace or accepting outside symlink aliases to
// workspace. It returns ok=false when target is outside workspace.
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
	var matched string
	for ancestor := absTarget; ; ancestor = filepath.Dir(ancestor) {
		if info, err := os.Lstat(ancestor); err == nil && !workspacepath.IsLink(info) {
			if resolved, err := workspacepath.Canonical(ancestor); err == nil && resolved == canonWS {
				matched = ancestor
			}
		}
		if filepath.Dir(ancestor) == ancestor {
			break
		}
	}
	if matched == "" {
		return "", "", false
	}
	relative, err := filepath.Rel(matched, absTarget)
	return canonWS, relative, err == nil && filepath.IsLocal(relative)
}

func resolveSkillRead(path, canonical string) (root, relative string, ok bool) {
	directory, err := agent.SkillsDirectory()
	if err != nil || !strings.EqualFold(filepath.Ext(path), ".md") || !strings.EqualFold(filepath.Ext(canonical), ".md") {
		return "", "", false
	}
	config := filepath.Dir(directory)
	info, err := os.Lstat(config)
	if err != nil || !info.IsDir() || workspacepath.IsLink(info) {
		return "", "", false
	}
	root = filepath.Join(workspacepath.CanonicalPath(config), "skills")
	for _, base := range []string{directory, root} {
		relative, err := filepath.Rel(base, path)
		if err != nil || !filepath.IsLocal(relative) || relative == "." {
			continue
		}
		resolved, err := workspacepath.Resolve(config, filepath.Join("skills", relative))
		if err == nil && !workspacepath.HasProtectedSegment(resolved) && workspacepath.Contains(root, resolved) && workspacepath.Contains(root, canonical) {
			return root, relative, true
		}
	}
	return "", "", false
}

func resolveExternalPath(workspace, path string, write, recursive bool) (root, relative, resolved string, err error) {
	if strings.TrimSpace(path) == "" {
		return "", "", "", errors.New("empty path")
	}
	path = agentPath(workspace, path)
	canonical := workspacepath.CanonicalPath(path)
	if workspacepath.HasProtectedSegment(path) || workspacepath.HasProtectedSegment(canonical) {
		return "", "", "", fmt.Errorf("Pearl doesn't let agents access protected paths: %s", path)
	}
	if !write && !recursive {
		if skills, rel, ok := resolveSkillRead(path, canonical); ok {
			return skills, rel, canonical, nil
		}
	}
	if workspacepath.DeniedCanonical(canonical, recursive) || write && workspacepath.WriteDenied(canonical) {
		return "", "", "", fmt.Errorf("Pearl doesn't let agents access %s because it may hold credentials or executables", path)
	}
	root, relative, ok := workspaceRelativePath(workspace, path)
	if !ok || write && relative == "." || !workspacepath.ContainsPath(root, path) {
		return "", "", "", errors.New("Pearl only permits access to files inside the workspace: " + workspace)
	}
	resolved, err = workspacepath.Resolve(root, relative)
	if err != nil {
		return "", "", "", err
	}
	if workspacepath.HasProtectedSegment(resolved) || !workspacepath.ContainsPath(root, resolved) ||
		workspacepath.DeniedCanonical(resolved, recursive) || write && workspacepath.WriteDenied(resolved) {
		return "", "", "", fmt.Errorf("Pearl doesn't let agents access %s", path)
	}
	return root, relative, resolved, nil
}

func agentMayRead(workspace, path string, recursive bool) error {
	_, _, _, err := resolveExternalPath(workspace, path, false, recursive)
	return err
}

func agentMayWrite(workspace, path string) error {
	_, _, _, err := resolveExternalPath(workspace, path, true, false)
	return err
}
