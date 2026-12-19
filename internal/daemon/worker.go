package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/resource"
	"github.com/August-H/pearl-cli/internal/store"
	"github.com/August-H/pearl-cli/internal/verification"
	"github.com/August-H/pearl-cli/internal/worktree"
)

const maxMergeResolutionAttempts = 3

type AgentRunner interface {
	Run(
		ctx context.Context,
		job store.Job,
		events agent.EventSink,
		state agent.CheckpointStore,
	) (string, error)
}

type PearlRunner struct{}

func (PearlRunner) Run(
	ctx context.Context,
	job store.Job,
	events agent.EventSink,
	state agent.CheckpointStore,
) (string, error) {
	options := agent.RunOptions{
		Provider:              job.AssignedProvider,
		Model:                 job.AssignedModel,
		JobID:                 job.ID,
		WorkspaceRoot:         job.ExecutionRoot(),
		ApprovalWorkspaceRoot: job.WorkspaceRoot,
		Events:                events,
		State:                 state,
	}
	if strings.HasPrefix(job.InputToolCallID, store.FollowUpIDPrefix) {
		followUp, found, err := state.LoadUserInputResponse(ctx, job.ID, job.InputToolCallID)
		if err != nil {
			return "", fmt.Errorf("load follow-up: %w", err)
		}
		if found {
			options.FollowUp = followUp
			if consumer, ok := state.(followUpConsumer); ok {
				options.FollowUpSaved = func() error {
					return consumer.ConsumeFollowUp(ctx, job.ID, job.InputToolCallID)
				}
			}
		}
	}
	return agent.Run(ctx, job.Prompt, options)
}

type followUpConsumer interface {
	ConsumeFollowUp(ctx context.Context, jobID, followUpID string) error
}

// runningJob is a job the manager has started.
type runningJob struct {
	id     string
	cancel context.CancelFunc
}

type Manager struct {
	store         *store.Store
	runner        AgentRunner
	worktrees     *worktree.Manager
	wake          chan struct{}
	snapshotSlots chan struct{}

	// MergeCheck optionally overrides pre-merge verification inside the
	// serialized merge queue. When nil, Pearl requires and runs the explicit
	// user-configured merge_check_command from Pearl's user settings before
	// every fast-forward merge.
	MergeCheck func(ctx context.Context, job store.Job, execDir string, rebased bool, events agent.EventSink) (command, output string, err error)

	mu      sync.Mutex
	running []runningJob
	wait    sync.WaitGroup
}

func NewManager(store *store.Store, runner AgentRunner) *Manager {
	return &Manager{
		store:         store,
		runner:        runner,
		worktrees:     worktree.NewManager(),
		wake:          make(chan struct{}, 1),
		snapshotSlots: make(chan struct{}, 2),
	}
}

// CleanupWorktree removes any leftover Git worktree and branch for a job.
func (m *Manager) CleanupWorktree(ctx context.Context, job store.Job) {
	if m.worktrees == nil || (job.WorktreeRoot == "" && job.WorktreeBranch == "") {
		return
	}
	_ = m.worktrees.Cleanup(ctx, job.WorkspaceRoot, job.WorktreeRoot, job.WorktreeBranch)
}

func (m *Manager) Start(ctx context.Context) {
	m.wait.Add(1)
	go func() {
		defer m.wait.Done()
		m.workerLoop(ctx)
	}()
	m.Wake()
}

func (m *Manager) Wait() { m.wait.Wait() }

func (m *Manager) Wake() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Current returns the job that has been running longest, or "" if none is.
func (m *Manager) Current() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.running) == 0 {
		return ""
	}
	return m.running[0].id
}

func (m *Manager) Cancel(jobID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, job := range m.running {
		if job.id == jobID {
			job.cancel()
		}
	}
}

func (m *Manager) setCurrent(jobID string, cancel context.CancelFunc) {
	m.mu.Lock()
	m.running = append(m.running, runningJob{jobID, cancel})
	m.mu.Unlock()
}

func (m *Manager) clearCurrent(jobID string) {
	m.mu.Lock()
	m.running = slices.DeleteFunc(m.running, func(job runningJob) bool { return job.id == jobID })
	m.mu.Unlock()
}

func (m *Manager) workerLoop(ctx context.Context) {
	retry := time.NewTicker(2 * time.Second)
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		case <-retry.C:
		}

		// Claiming decides what may run side by side, so start everything it allows.
		for ctx.Err() == nil {
			job, found, err := m.store.ClaimNextJob(ctx)
			if err != nil {
				if ctx.Err() == nil {
					log.Printf("Pearl queue error: %v", err)
				}
				break
			}
			if !found {
				break
			}
			m.wait.Add(1)
			go func() {
				defer m.wait.Done()
				m.runJob(ctx, job)
				// Its slot is free now.
				m.Wake()
			}()
		}
	}
}

func (m *Manager) runJob(parent context.Context, job store.Job) {
	jobContext, cancel := context.WithCancel(parent)
	jobContext = m.store.BudgetContext(jobContext, job.ID, "")
	m.setCurrent(job.ID, cancel)
	defer func() {
		cancel()
		m.clearCurrent(job.ID)
	}()

	events := func(event agent.AgentEvent) error {
		if err := resource.Check(jobContext); err != nil {
			return err
		}
		writeContext, writeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer writeCancel()
		_, err := m.store.AppendEvent(writeContext, job.ID, event.Type, event.Data)
		return err
	}
	if settings, err := agent.LoadAgentSettings(); err == nil {
		harness := resolveJobHarness(job)
		provider, model := harnessBilling(harness, settings.WithModel(job.AssignedProvider, job.AssignedModel))
		data, _ := json.Marshal(map[string]string{"provider": provider, "model": model, "harness": harness, "policy": harnessPolicy(harness)})
		if err := events(agent.AgentEvent{Type: "run_config", Data: string(data)}); err != nil {
			m.finishJob(job.ID, store.JobFailed, "", err.Error())
			return
		}
	}
	// Assigned models identify orchestrator-created jobs. Append this at dispatch
	// so every harness receives it, while the saved assignment stays readable.
	if job.AssignedProvider != "" {
		job.Prompt += "\n\n" + autonomousSubagentInstructions
	}

	var wt worktree.Worktree
	if job.UseWorktree {
		var wtErr error
		wt, wtErr = m.worktrees.Prepare(jobContext, job.WorkspaceRoot, job.ID, job.WorktreeRoot, job.WorktreeBranch)
		if wtErr != nil {
			m.finishJob(job.ID, store.JobFailed, "", "prepare git worktree: "+wtErr.Error())
			return
		}
		writeCtx, writeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		saveErr := m.store.SetJobWorktree(writeCtx, job.ID, wt.Root, wt.ExecDir, wt.Branch)
		writeCancel()
		if saveErr != nil {
			m.finishJob(job.ID, store.JobFailed, "", "save git worktree metadata: "+saveErr.Error())
			return
		}
		job.WorktreeRoot = wt.Root
		job.WorktreePath = wt.ExecDir
		job.WorktreeBranch = wt.Branch
		if evErr := events(agent.AgentEvent{
			Type: "worktree",
			Data: fmt.Sprintf("Isolated worktree on branch %s", wt.Branch),
		}); evErr != nil {
			m.finishJob(job.ID, store.JobFailed, "", evErr.Error())
			return
		}
	}

	changes, err := m.beginChanges(jobContext, job)
	if err != nil {
		m.finishJob(job.ID, store.JobFailed, "", "save starting files: "+err.Error())
		return
	}
	var result string
	cleanupWorktree := false
	err = resource.Check(jobContext)
	if err == nil {
		result, err = m.runner.Run(jobContext, job, events, m.store)
		if err == nil {
			err = resource.Check(jobContext)
		}
		if err == nil && job.UseWorktree {
			result, cleanupWorktree, err = m.integrateWorktreeJob(jobContext, &job, wt, result, events)
		}
	}
	captureErr := m.finishChanges(changes)
	if captureErr != nil {
		err = errors.Join(err, fmt.Errorf("save workspace changes: %w", captureErr))
	}
	if cleanupWorktree && captureErr == nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = m.worktrees.Cleanup(cleanupCtx, job.WorkspaceRoot, wt.Root, wt.Branch)
		cleanupCancel()
	}
	if err == nil {
		m.finishJob(job.ID, store.JobCompleted, result, "")
		return
	}
	var inputRequired *agent.UserInputRequiredError
	if captureErr == nil && errors.As(err, &inputRequired) {
		inputContext, inputCancel := context.WithTimeout(context.Background(), 5*time.Second)
		pause := m.store.PauseForInput
		if inputRequired.HumanOnly {
			pause = m.store.PauseForHumanInput
		}
		pauseErr := pause(
			inputContext, job.ID, inputRequired.ToolCallID, inputRequired.Question,
		)
		inputCancel()
		if pauseErr == nil {
			return
		}
		err = fmt.Errorf("pause job for user input: %w", pauseErr)
	}

	status := store.JobFailed
	errorText := err.Error()
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		// Timeouts are user-visible failures, not cancellations. Make the
		// message explicit so users know to raise max_job_seconds.
		lower := strings.ToLower(errorText)
		if strings.Contains(lower, "deadline") || strings.Contains(lower, "timeout") ||
			strings.Contains(lower, "time limit") {
			errorText = fmt.Sprintf("job timed out: %s", errorText)
		} else {
			errorText = fmt.Sprintf("job exceeded time limit: %s", errorText)
		}
	case errors.Is(err, context.Canceled):
		if parent.Err() != nil {
			// Daemon is shutting down. Mark interrupted (retryable)
			// instead of cancelled so no work is silently lost. This
			// matches RecoverRunningJobs for crash recovery.
			status = store.JobInterrupted
			errorText = "Pearl stopped while this job was running"
		} else {
			status = store.JobCancelled
			if captureErr == nil && job.UseWorktree && wt.Root != "" {
				cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
				_ = m.worktrees.Cleanup(cleanupCtx, job.WorkspaceRoot, wt.Root, wt.Branch)
				cleanupCancel()
			}
		}
	}
	errorContext, errorCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if _, appendErr := m.store.AppendEvent(errorContext, job.ID, "error", errorText); appendErr != nil {
		log.Printf("Pearl could not persist error event for %s: %v", job.ID, appendErr)
	}
	errorCancel()
	m.finishJob(job.ID, status, "", errorText)
}

func (m *Manager) finishJob(jobID, status, result, errorText string) {
	verificationContext, verificationCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if job, err := m.store.GetJob(verificationContext, jobID); err == nil && job.Verification == "running" {
		_, _ = m.store.AppendEvent(verificationContext, jobID, "verification", verification.Event("failed", job.VerificationCommand))
	}
	verificationCancel()
	var lastError error
	for attempt := 0; attempt < 3; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		lastError = m.store.FinishJob(ctx, jobID, status, result, errorText)
		cancel()
		if lastError == nil {
			return
		}
		// Another transition (cancel/archive/retry) already won the race.
		// The current terminal state is authoritative; do not overwrite it.
		if strings.Contains(lastError.Error(), "already finished") ||
			strings.Contains(lastError.Error(), "is no longer running") ||
			strings.Contains(lastError.Error(), "cannot be finished from status") {
			return
		}
		time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
	}
	log.Printf("Pearl could not finish job %s: %v", jobID, lastError)
}

func (m *Manager) integrateWorktreeJob(
	ctx context.Context,
	job *store.Job,
	wt worktree.Worktree,
	initialResult string,
	events agent.EventSink,
) (result string, cleanup bool, err error) {
	result = initialResult
	checkMarkers := false

	saveMergeState := func(status, commit, errText string) {
		writeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = m.store.SetJobMergeState(writeCtx, job.ID, status, commit, errText)
		job.MergeStatus = status
		job.MergeCommit = commit
		job.MergeError = errText
	}

	for attempt := 0; attempt <= maxMergeResolutionAttempts; attempt++ {
		if err := resource.Check(ctx); err != nil {
			return "", false, err
		}
		if _, commitErr := m.worktrees.CommitChanges(ctx, wt, worktreeCommitMessage(*job), checkMarkers); commitErr != nil {
			if markersErr, ok := worktree.IsUnresolvedMarkers(commitErr); ok && attempt < maxMergeResolutionAttempts {
				msg := fmt.Sprintf("Unresolved conflict markers remain in %s; asking agent to finish resolving (attempt %d/%d)",
					strings.Join(markersErr.Files, ", "), attempt+1, maxMergeResolutionAttempts)
				_ = events(agent.AgentEvent{Type: "merge", Data: msg})
				saveMergeState(store.MergeResolving, "", markersErr.Error())
				prompt := fmt.Sprintf(
					"Unresolved Git conflict markers (<<<<<<<, =======, >>>>>>>) still remain in: %s.\n"+
						"Please remove all remaining conflict markers, ensure the code compiles and tests pass, and summarize the fix.",
					strings.Join(markersErr.Files, ", "),
				)
				nextResult, runErr := m.runMergeResolution(ctx, job, prompt, events)
				if runErr != nil {
					return "", false, runErr
				}
				if strings.TrimSpace(nextResult) != "" {
					result = nextResult
				}
				checkMarkers = true
				continue
			}
			saveMergeState(store.MergeFailed, "", commitErr.Error())
			_ = events(agent.AgentEvent{Type: "merge", Data: "Commit failed: " + commitErr.Error()})
			return "", false, commitErr
		}

		mergeResult, mergeErr := m.worktrees.Integrate(ctx, wt, worktree.IntegrateOptions{
			OnQueued: func() {
				saveMergeState(store.MergeQueued, "", "")
				_ = events(agent.AgentEvent{
					Type: "merge",
					Data: fmt.Sprintf("Queued branch %s for serialized merge", wt.Branch),
				})
			},
			OnMerging: func(baseLabel string) {
				saveMergeState(store.MergeMerging, "", "")
				_ = events(agent.AgentEvent{
					Type: "merge",
					Data: fmt.Sprintf("Rebasing %s onto %s", wt.Branch, baseLabel),
				})
			},
			Verify: func(verifyCtx context.Context, execDir string, rebased bool) (string, string, error) {
				return m.runMergeCheck(verifyCtx, *job, execDir, rebased, events)
			},
			WaitForMainWorkspace: m.waitForMainWorkspace,
		})
		if mergeErr != nil {
			if ctx.Err() != nil {
				return "", false, mergeErr
			}
			saveMergeState(store.MergeFailed, "", mergeErr.Error())
			_ = events(agent.AgentEvent{Type: "merge", Data: "Merge failed: " + mergeErr.Error()})
			return "", false, mergeErr
		}

		if mergeResult.Status == worktree.MergeStatusFailed && mergeResult.CheckStatus != "" {
			_ = events(agent.AgentEvent{Type: "verification", Data: verification.Event(mergeResult.CheckStatus, mergeResult.CheckCommand)})
		}
		baseLabel := mergeResult.TargetBranch
		if baseLabel == "" {
			baseLabel = mergeResult.TargetCommit
			if len(baseLabel) > 8 {
				baseLabel = baseLabel[:8]
			}
		}

		switch mergeResult.Status {
		case worktree.MergeStatusMerged:
			saveMergeState(store.MergeMerged, mergeResult.MergedCommit, "")
			shortCommit := mergeResult.MergedCommit
			if len(shortCommit) > 8 {
				shortCommit = shortCommit[:8]
			}
			_ = events(agent.AgentEvent{
				Type: "merge",
				Data: fmt.Sprintf("Fast-forward merged %s into %s (%s)", wt.Branch, baseLabel, shortCommit),
			})
			return result, true, nil

		case worktree.MergeStatusNoChanges:
			saveMergeState(store.MergeNoChanges, "", "")
			_ = events(agent.AgentEvent{
				Type: "merge",
				Data: fmt.Sprintf("No file changes to merge from %s", wt.Branch),
			})
			return result, true, nil

		case worktree.MergeStatusConflict:
			if attempt < maxMergeResolutionAttempts {
				_ = events(agent.AgentEvent{
					Type: "merge",
					Data: fmt.Sprintf("%s; asking agent to resolve on %s (attempt %d/%d)",
						mergeResult.Error, wt.Branch, attempt+1, maxMergeResolutionAttempts),
				})
				saveMergeState(store.MergeResolving, "", mergeResult.Error)
				prompt := worktree.FormatConflictResolutionPrompt(wt, baseLabel, mergeResult.Conflict)
				nextResult, runErr := m.runMergeResolution(ctx, job, prompt, events)
				if runErr != nil {
					return "", false, runErr
				}
				if strings.TrimSpace(nextResult) != "" {
					result = nextResult
				}
				checkMarkers = true
				continue
			}
			saveMergeState(store.MergeConflict, "", mergeResult.Error)
			_ = events(agent.AgentEvent{
				Type: "merge",
				Data: fmt.Sprintf("Merge conflict unresolved after %d attempts; branch %s preserved", maxMergeResolutionAttempts, wt.Branch),
			})
			return "", false, fmt.Errorf("merge conflict after %d resolution attempts (branch %s preserved): %s",
				maxMergeResolutionAttempts, wt.Branch, mergeResult.Error)

		case worktree.MergeStatusCheckFailed:
			if attempt < maxMergeResolutionAttempts {
				_ = events(agent.AgentEvent{
					Type: "merge",
					Data: fmt.Sprintf("Pre-merge verification failed (%s); asking agent to fix on %s (attempt %d/%d)",
						mergeResult.CheckCommand, wt.Branch, attempt+1, maxMergeResolutionAttempts),
				})
				saveMergeState(store.MergeResolving, "", mergeResult.Error)
				prompt := worktree.FormatCheckFailurePrompt(wt, baseLabel, mergeResult.CheckCommand, mergeResult.CheckOutput, mergeResult.Error)
				nextResult, runErr := m.runMergeResolution(ctx, job, prompt, events)
				if runErr != nil {
					return "", false, runErr
				}
				if strings.TrimSpace(nextResult) != "" {
					result = nextResult
				}
				checkMarkers = false
				continue
			}
			saveMergeState(store.MergeFailed, "", mergeResult.Error)
			_ = events(agent.AgentEvent{
				Type: "merge",
				Data: fmt.Sprintf("Pre-merge check failed after %d attempts; branch %s preserved", maxMergeResolutionAttempts, wt.Branch),
			})
			return "", false, fmt.Errorf("pre-merge check %q failed after %d attempts (branch %s preserved): %s",
				mergeResult.CheckCommand, maxMergeResolutionAttempts, wt.Branch, mergeResult.Error)

		default:
			saveMergeState(store.MergeFailed, "", mergeResult.Error)
			_ = events(agent.AgentEvent{
				Type: "merge",
				Data: fmt.Sprintf("%s (branch %s preserved)", mergeResult.Error, wt.Branch),
			})
			return "", false, errors.New(mergeResult.Error)
		}
	}
	return "", false, errors.New("merge resolution retries exhausted")
}

func (m *Manager) runMergeResolution(
	ctx context.Context,
	job *store.Job,
	prompt string,
	events agent.EventSink,
) (string, error) {
	followUpID := fmt.Sprintf("%smerge-%d", store.FollowUpIDPrefix, time.Now().UnixNano())
	writeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := m.store.SetJobFollowUp(writeCtx, job.ID, followUpID, prompt)
	cancel()
	if err != nil {
		return "", fmt.Errorf("save merge resolution prompt: %w", err)
	}
	job.InputToolCallID = followUpID
	job.InputResponse = prompt
	if err := resource.Check(ctx); err != nil {
		return "", err
	}
	result, err := m.runner.Run(ctx, *job, events, m.store)
	if err == nil {
		err = resource.Check(ctx)
	}
	return result, err
}

func (m *Manager) runMergeCheck(
	ctx context.Context,
	job store.Job,
	execDir string,
	rebased bool,
	events agent.EventSink,
) (command, output string, err error) {
	if m.MergeCheck != nil {
		cmd, out, checkErr := m.MergeCheck(ctx, job, execDir, rebased, events)
		if checkErr != nil {
			if ctx.Err() != nil {
				return cmd, out, ctx.Err()
			}
			if errors.Is(checkErr, agent.ErrNoSandbox) && !errors.Is(checkErr, worktree.ErrVerificationUnavailable) {
				return cmd, out, fmt.Errorf(
					"%w: merge verification requires an OS command sandbox, which is unavailable on this host (%w)",
					worktree.ErrVerificationUnavailable, checkErr,
				)
			}
			return cmd, out, checkErr
		}
		if strings.TrimSpace(cmd) == "" {
			return "", out, fmt.Errorf("%w: merge check override returned no verification command", worktree.ErrVerificationUnavailable)
		}
		return cmd, out, nil
	}

	configured, cfgErr := agent.ConfiguredMergeCheckCommand()
	if cfgErr != nil {
		return "", "", fmt.Errorf(
			"%w: could not load merge_check_command from Pearl user settings: %w (fix Pearl's user settings.json and retry)",
			worktree.ErrVerificationUnavailable, cfgErr,
		)
	}
	if len(configured) == 0 || strings.TrimSpace(configured[0]) == "" {
		return "", "", fmt.Errorf(
			"%w: merge_check_command is not configured in Pearl user settings; set merge_check_command (for example [\"go\", \"test\", \"./...\"]) in Pearl's user settings.json to verify worktree branches before fast-forward merging",
			worktree.ErrVerificationUnavailable,
		)
	}

	display := verification.FormatCommand(configured[0], configured[1:])
	output, err = agent.RunMergeCheck(ctx, execDir, configured[0], configured[1:], events)
	if err != nil {
		return display, output, classifyMergeCheckError(ctx, display, err)
	}
	return display, output, nil
}

func classifyMergeCheckError(ctx context.Context, display string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, worktree.ErrVerificationUnavailable) {
		return err
	}
	if errors.Is(err, agent.ErrNoSandbox) {
		return fmt.Errorf(
			"%w: merge verification requires an OS command sandbox, which is unavailable on this host (%w)",
			worktree.ErrVerificationUnavailable, err,
		)
	}
	if errors.Is(err, agent.ErrMergeCheckFailed) {
		return err
	}
	return fmt.Errorf(
		"%w: configured merge_check_command %q could not run: %w (check merge_check_command in Pearl's user settings.json)",
		worktree.ErrVerificationUnavailable, display, err,
	)
}

func (m *Manager) waitForMainWorkspace(ctx context.Context, repoRoot string) error {
	for {
		busy, err := m.store.HasNonWorktreeRunningJob(ctx, repoRoot)
		if err != nil || !busy {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func worktreeCommitMessage(job store.Job) string {
	line := strings.TrimSpace(strings.SplitN(job.Prompt, "\n", 2)[0])
	if len(line) > 72 {
		line = strings.TrimSpace(line[:72])
	}
	if line == "" {
		return "pearl: " + job.ID
	}
	return fmt.Sprintf("pearl(%s): %s", job.ID, line)
}
