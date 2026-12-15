package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/store"
	"github.com/August-H/pearl-cli/internal/worktree"
)

func initDaemonGitRepo(t *testing.T) string {
	t.Helper()
	t.Setenv(worktree.WorktreesDirEnv, filepath.Join(t.TempDir(), "worktrees"))
	repo := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Pearl Test")
	runGit("config", "user.email", "pearl@test.local")
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("base line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "-A")
	runGit("commit", "-m", "initial")
	return repo
}

func startAutonomousInDir(
	t *testing.T,
	workspace string,
	maxSubagents int,
	script *scriptedOrchestrator,
	child *childRunner,
	mergeCheck func(ctx context.Context, job store.Job, execDir string, rebased bool, events agent.EventSink) (string, string, error),
) autonomousFixture {
	t.Helper()
	writeCodexTestConfig(t, `{"provider":"chatgpt","chatgpt_model":"m","max_concurrency":4}`)
	state, err := store.Open(filepath.Join(t.TempDir(), "pearl.db"))
	if err != nil {
		t.Fatal(err)
	}
	session, err := state.CreateAutonomousSession(context.Background(), store.AutonomousConfig{
		Goal: "parallel worktree tasks", WorkspaceRoot: workspace,
		Orchestrator: testModels[0], AllowedModels: testModels, MaxSubagents: maxSubagents,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	jobs := NewManager(state, child)
	jobs.MergeCheck = mergeCheck
	jobs.Start(ctx)
	autonomous := NewAutonomousManager(state, jobs, OrchestratorRunner{
		Ask: script.ask, Poll: 5 * time.Millisecond, RetryDelay: time.Millisecond,
	})
	autonomous.Start(ctx)
	t.Cleanup(func() {
		cancel()
		jobs.Wait()
		autonomous.Wait()
		state.Close()
	})
	return autonomousFixture{state, session, child, autonomous}
}

func TestAutonomousGitRepoRunsSubagentsInParallelWorktreesAndMerges(t *testing.T) {
	repo := initDaemonGitRepo(t)
	script := &scriptedOrchestrator{replies: []func(string) string{
		reply(decisionWith(
			orchestratorJobRequest{Model: "claude/opus", Prompt: "add alpha"},
			orchestratorJobRequest{Model: "chatgpt/gpt-6", Prompt: "add beta"},
		)),
	}}
	for range 8 {
		script.replies = append(script.replies, func(prompt string) string {
			if strings.Count(prompt, `"status": "completed"`) == 2 {
				return `{"finish":"both merged"}`
			}
			return `{"plan":"waiting for both"}`
		})
	}

	// Barrier ensures both subagents genuinely execute concurrently inside separate worktrees.
	var mu sync.Mutex
	started := 0
	bothStarted := make(chan struct{})
	child := &childRunner{
		answer: func(job store.Job) (string, error) {
			if job.WorktreePath == "" || job.WorktreeBranch == "" {
				return "", errors.New("expected isolated worktree for git repo subagent")
			}
			mu.Lock()
			started++
			if started == 2 {
				close(bothStarted)
			}
			mu.Unlock()
			select {
			case <-bothStarted:
			case <-time.After(3 * time.Second):
				return "", errors.New("subagents did not run concurrently")
			}
			execDir := job.ExecutionRoot()
			if strings.Contains(job.Prompt, "add alpha") {
				if err := os.WriteFile(filepath.Join(execDir, "alpha.txt"), []byte("alpha\n"), 0o644); err != nil {
					return "", err
				}
				return "added alpha", nil
			}
			if err := os.WriteFile(filepath.Join(execDir, "beta.txt"), []byte("beta\n"), 0o644); err != nil {
				return "", err
			}
			return "added beta", nil
		},
	}

	var checkMu sync.Mutex
	checkedJobs := map[string]bool{}
	mergeCheck := func(_ context.Context, job store.Job, _ string, _ bool, _ agent.EventSink) (string, string, error) {
		checkMu.Lock()
		checkedJobs[job.ID] = true
		checkMu.Unlock()
		return "test-check", "ok", nil
	}

	fixture := startAutonomousInDir(t, repo, 2, script, child, mergeCheck)
	details := fixture.waitForStatus(t, store.AutonomousCompleted)
	if details.Session.Summary != "both merged" {
		t.Fatalf("summary = %q", details.Session.Summary)
	}
	if !details.Session.WorktreesEnabled {
		t.Fatal("expected session.WorktreesEnabled = true")
	}
	if child.peak < 2 {
		t.Fatalf("peak concurrent subagents = %d, want 2", child.peak)
	}
	for _, job := range details.Jobs {
		if !checkedJobs[job.ID] {
			t.Errorf("expected merge verification check to run for job %s", job.ID)
		}
		if job.Status != store.JobCompleted || job.MergeStatus != store.MergeMerged || job.MergeCommit == "" {
			t.Errorf("job %s state = status:%s merge:%s commit:%s err:%s",
				job.ID, job.Status, job.MergeStatus, job.MergeCommit, job.Error)
		}
		if _, err := os.Stat(job.WorktreeRoot); !os.IsNotExist(err) {
			t.Errorf("merged worktree %s was not cleaned up", job.WorktreeRoot)
		}
		runs, err := fixture.state.ListChangeRuns(context.Background(), job.ID)
		if err != nil || len(runs) != 1 || len(runs[0].Report.Changes) == 0 {
			t.Errorf("expected captured changes for job %s, got %+v (err=%v)", job.ID, runs, err)
		}
	}
	for _, name := range []string{"alpha.txt", "beta.txt"} {
		if _, err := os.Stat(filepath.Join(repo, name)); err != nil {
			t.Errorf("main repo missing merged file %s: %v", name, err)
		}
	}
}

func TestDaemonWorktreeConflictAutoResolutionAndRequeue(t *testing.T) {
	repo := initDaemonGitRepo(t)
	script := &scriptedOrchestrator{replies: []func(string) string{
		reply(decisionWith(
			orchestratorJobRequest{Model: "claude/opus", Prompt: "edit shared A"},
			orchestratorJobRequest{Model: "chatgpt/gpt-6", Prompt: "edit shared B"},
		)),
	}}
	for range 8 {
		script.replies = append(script.replies, func(prompt string) string {
			if strings.Count(prompt, `"status": "completed"`) == 2 {
				return `{"finish":"resolved and merged"}`
			}
			return `{"plan":"waiting"}`
		})
	}

	var mu sync.Mutex
	started := 0
	bothStarted := make(chan struct{})
	resolvedConflict := false

	child := &childRunner{
		answer: func(job store.Job) (string, error) {
			execDir := job.ExecutionRoot()
			// Conflict-resolution follow-up turn.
			if strings.HasPrefix(job.InputToolCallID, store.FollowUpIDPrefix) {
				if !strings.Contains(job.InputResponse, "<<<<<<<") || !strings.Contains(job.InputResponse, "shared.txt") {
					return "", errors.New("conflict prompt missing markers or filename: " + job.InputResponse)
				}
				mu.Lock()
				resolvedConflict = true
				mu.Unlock()
				if err := os.WriteFile(filepath.Join(execDir, "shared.txt"), []byte("line A\nline B\n"), 0o644); err != nil {
					return "", err
				}
				return "resolved shared.txt conflict", nil
			}
			// Wait until both jobs start from the same base commit so a real conflict occurs.
			mu.Lock()
			started++
			if started == 2 {
				close(bothStarted)
			}
			mu.Unlock()
			<-bothStarted

			if strings.Contains(job.Prompt, "edit shared A") {
				if err := os.WriteFile(filepath.Join(execDir, "shared.txt"), []byte("line A\n"), 0o644); err != nil {
					return "", err
				}
				return "wrote line A", nil
			}
			// Slight delay so A merges first and B hits the conflict.
			time.Sleep(60 * time.Millisecond)
			if err := os.WriteFile(filepath.Join(execDir, "shared.txt"), []byte("line B\n"), 0o644); err != nil {
				return "", err
			}
			return "wrote line B", nil
		},
	}

	var checkCalls int
	var checkMu sync.Mutex
	mergeCheck := func(_ context.Context, _ store.Job, _ string, _ bool, _ agent.EventSink) (string, string, error) {
		checkMu.Lock()
		checkCalls++
		checkMu.Unlock()
		return "test-check", "ok", nil
	}

	fixture := startAutonomousInDir(t, repo, 2, script, child, mergeCheck)
	details := fixture.waitForStatus(t, store.AutonomousCompleted)
	if details.Session.Summary != "resolved and merged" {
		t.Fatalf("summary = %q", details.Session.Summary)
	}
	if !resolvedConflict {
		t.Fatal("expected automatic conflict resolution follow-up to run")
	}
	if checkCalls < 2 {
		t.Fatalf("expected merge verification to run for both merged branches, got %d", checkCalls)
	}
	got, err := os.ReadFile(filepath.Join(repo, "shared.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.ReplaceAll(string(got), "\r\n", "\n") != "line A\nline B\n" {
		t.Fatalf("main shared.txt = %q, want both edits", string(got))
	}
}

func TestDaemonWorktreePostRebaseCheckFailureAutoFixAndRequeue(t *testing.T) {
	repo := initDaemonGitRepo(t)
	script := &scriptedOrchestrator{replies: []func(string) string{
		reply(decisionWith(
			orchestratorJobRequest{Model: "claude/opus", Prompt: "add feature"},
		)),
	}}
	for range 6 {
		script.replies = append(script.replies, func(prompt string) string {
			if strings.Count(prompt, `"status": "completed"`) == 1 {
				return `{"finish":"fixed and merged"}`
			}
			return `{"plan":"waiting"}`
		})
	}

	checkCalls := 0
	mergeCheck := func(_ context.Context, _ store.Job, execDir string, _ bool, _ agent.EventSink) (string, string, error) {
		checkCalls++
		data, _ := os.ReadFile(filepath.Join(execDir, "feature.txt"))
		if strings.TrimSpace(string(data)) != "fixed" {
			return "go test ./...", "FAIL TestFeature: expected fixed", errors.New("exit status 1")
		}
		return "go test ./...", "PASS", nil
	}

	sawCheckFailurePrompt := false
	child := &childRunner{
		answer: func(job store.Job) (string, error) {
			execDir := job.ExecutionRoot()
			if strings.HasPrefix(job.InputToolCallID, store.FollowUpIDPrefix) {
				if !strings.Contains(job.InputResponse, "FAIL TestFeature") {
					return "", errors.New("expected check output in follow-up prompt")
				}
				sawCheckFailurePrompt = true
				if err := os.WriteFile(filepath.Join(execDir, "feature.txt"), []byte("fixed\n"), 0o644); err != nil {
					return "", err
				}
				return "fixed test failure", nil
			}
			if err := os.WriteFile(filepath.Join(execDir, "feature.txt"), []byte("broken\n"), 0o644); err != nil {
				return "", err
			}
			return "initial implementation", nil
		},
	}

	fixture := startAutonomousInDir(t, repo, 1, script, child, mergeCheck)
	details := fixture.waitForStatus(t, store.AutonomousCompleted)
	if details.Session.Summary != "fixed and merged" {
		t.Fatalf("summary = %q", details.Session.Summary)
	}
	if !sawCheckFailurePrompt || checkCalls != 2 {
		t.Fatalf("sawCheckFailurePrompt=%v checkCalls=%d, want true, 2", sawCheckFailurePrompt, checkCalls)
	}
	got, err := os.ReadFile(filepath.Join(repo, "feature.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.ReplaceAll(string(got), "\r\n", "\n") != "fixed\n" {
		t.Fatalf("main feature.txt = %q, want fixed", string(got))
	}
}

func TestOrchestratorPromptDescribesWorktreesAndMergeStatus(t *testing.T) {
	session := store.AutonomousSession{
		Goal: "g", WorkspaceRoot: "/repo", AllowedModels: testModels, MaxSubagents: 3, WorktreesEnabled: true,
	}
	jobs := []store.Job{
		{
			ID: "a", Status: store.JobFailed, Prompt: "edit api",
			WorktreeBranch: "pearl/a", MergeStatus: store.MergeConflict, MergeError: "Git merge conflict in api.go",
		},
	}
	prompt, err := orchestratorPrompt(session, "", jobs, map[string]string{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"isolated Git worktree", "serialized rebase-and-test merge queue",
		`"branch": "pearl/a"`, `"merge_status": "conflict"`, `"merge_error": "Git merge conflict in api.go"`,
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestDaemonWorktreePreservesBranchWhenConflictRetriesExhausted(t *testing.T) {
	repo := initDaemonGitRepo(t)
	script := &scriptedOrchestrator{replies: []func(string) string{
		reply(decisionWith(
			orchestratorJobRequest{Model: "claude/opus", Prompt: "edit shared A"},
			orchestratorJobRequest{Model: "chatgpt/gpt-6", Prompt: "edit shared B"},
		)),
	}}
	for range 8 {
		script.replies = append(script.replies, func(prompt string) string {
			if strings.Contains(prompt, `"status": "failed"`) && strings.Contains(prompt, `"status": "completed"`) {
				return `{"finish":"done with conflict reported"}`
			}
			return `{"plan":"waiting"}`
		})
	}

	var mu sync.Mutex
	started := 0
	bothStarted := make(chan struct{})
	child := &childRunner{
		answer: func(job store.Job) (string, error) {
			execDir := job.ExecutionRoot()
			if strings.HasPrefix(job.InputToolCallID, store.FollowUpIDPrefix) {
				// Leave the conflict markers untouched to exhaust retries.
				return "could not resolve", nil
			}
			mu.Lock()
			started++
			if started == 2 {
				close(bothStarted)
			}
			mu.Unlock()
			<-bothStarted
			if strings.Contains(job.Prompt, "edit shared A") {
				if err := os.WriteFile(filepath.Join(execDir, "shared.txt"), []byte("line A\n"), 0o644); err != nil {
					return "", err
				}
				return "wrote A", nil
			}
			time.Sleep(60 * time.Millisecond)
			if err := os.WriteFile(filepath.Join(execDir, "shared.txt"), []byte("line B\n"), 0o644); err != nil {
				return "", err
			}
			return "wrote B", nil
		},
	}

	mergeCheck := func(_ context.Context, _ store.Job, _ string, _ bool, _ agent.EventSink) (string, string, error) {
		return "test-check", "ok", nil
	}

	fixture := startAutonomousInDir(t, repo, 2, script, child, mergeCheck)
	details := fixture.waitForStatus(t, store.AutonomousCompleted)
	var failedJob store.Job
	for _, job := range details.Jobs {
		if job.Status == store.JobFailed {
			failedJob = job
		}
	}
	if failedJob.ID == "" {
		t.Fatalf("expected one failed job, got %+v", details.Jobs)
	}
	if failedJob.WorktreeBranch == "" {
		t.Fatalf("expected preserved branch on failed job: %+v", failedJob)
	}
	if _, err := os.Stat(failedJob.WorktreeRoot); err != nil {
		t.Fatalf("expected preserved worktree at %s: %v", failedJob.WorktreeRoot, err)
	}
	// Clean up preserved worktree after verifying.
	_ = worktree.NewManager().Cleanup(context.Background(), repo, failedJob.WorktreeRoot, failedJob.WorktreeBranch)
}
