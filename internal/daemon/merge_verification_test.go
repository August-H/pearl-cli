package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/store"
	"github.com/August-H/pearl-cli/internal/verification"
	"github.com/August-H/pearl-cli/internal/worktree"
)

type scriptableRunner struct {
	mu   sync.Mutex
	seen []store.Job
	run  func(ctx context.Context, job store.Job, events agent.EventSink, state agent.CheckpointStore) (string, error)
}

func (runner *scriptableRunner) Run(
	ctx context.Context,
	job store.Job,
	events agent.EventSink,
	state agent.CheckpointStore,
) (string, error) {
	runner.mu.Lock()
	runner.seen = append(runner.seen, job)
	runner.mu.Unlock()
	return runner.run(ctx, job, events, state)
}

func (runner *scriptableRunner) callCount() int {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	return len(runner.seen)
}

func startAutonomousProductionMerge(
	t *testing.T,
	workspace string,
	settingsJSON string,
	maxSubagents int,
	script *scriptedOrchestrator,
	runner AgentRunner,
	mergeCheck func(ctx context.Context, job store.Job, execDir string, rebased bool, events agent.EventSink) (string, string, error),
) (*store.Store, store.AutonomousSession) {
	t.Helper()
	configDir := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", configDir)
	settingsPath := filepath.Join(configDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(settingsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(filepath.Join(t.TempDir(), "pearl.db"))
	if err != nil {
		t.Fatal(err)
	}
	session, err := state.CreateAutonomousSession(context.Background(), store.AutonomousConfig{
		Goal: "verify worktree merges", WorkspaceRoot: workspace,
		Orchestrator: testModels[0], AllowedModels: testModels, MaxSubagents: maxSubagents,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	jobs := NewManager(state, runner)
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
	return state, session
}

func waitAutonomousSession(t *testing.T, state *store.Store, sessionID, wantStatus string) store.AutonomousDetails {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		details, err := state.AutonomousDetails(context.Background(), sessionID)
		if err == nil && details.Session.Status == wantStatus {
			return details
		}
		time.Sleep(15 * time.Millisecond)
	}
	details, _ := state.AutonomousDetails(context.Background(), sessionID)
	t.Fatalf("autonomous session %s status = %q, want %q (jobs=%+v)", sessionID, details.Session.Status, wantStatus, details.Jobs)
	return details
}

func buildBenignMergeCheckBinary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := `package main

import (
	"fmt"
	"os"
	"strings"
)

func main() {
	args := os.Args[1:]
	if len(args) == 0 || len(args)%2 != 0 {
		fmt.Fprintf(os.Stderr, "FAIL: expected <file> <expected-substring> pairs, got %q\n", args)
		os.Exit(2)
	}
	for index := 0; index < len(args); index += 2 {
		file, want := args[index], args[index+1]
		data, err := os.ReadFile(file)
		if err != nil {
			fmt.Fprintf(os.Stderr, "FAIL: read %s: %v\n", file, err)
			os.Exit(1)
		}
		if !strings.Contains(string(data), want) {
			fmt.Fprintf(os.Stderr, "FAIL: %s content %q does not contain %q\n", file, strings.TrimSpace(string(data)), want)
			os.Exit(1)
		}
	}
	fmt.Printf("PASS: verified %d expectation(s)\n", len(args)/2)
}
`
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/benignchecker\n\ngo 1.21\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outName := "benign-check"
	if runtime.GOOS == "windows" {
		outName += ".exe"
	}
	bin := filepath.Join(dir, outName)
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build benign checker: %v\n%s", err, out)
	}
	return bin
}

func requireCommandSandbox(t *testing.T, workspace string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := agent.SandboxedTerminalProcess(workspace, nil, false, exe, nil, workspace); errors.Is(err, agent.ErrNoSandbox) {
		if os.Getenv("PEARL_REQUIRE_SANDBOX") == "1" {
			t.Fatal("command sandbox is required (PEARL_REQUIRE_SANDBOX=1) but unavailable on this system")
		}
		t.Skip("no OS command sandbox available on this system")
	}
}

func singleJobFinishScript(prompt string) *scriptedOrchestrator {
	script := &scriptedOrchestrator{replies: []func(string) string{
		reply(decisionWith(orchestratorJobRequest{Model: "claude/opus", Prompt: prompt})),
	}}
	for range 12 {
		script.replies = append(script.replies, func(report string) string {
			if strings.Contains(report, `"status": "completed"`) || strings.Contains(report, `"status": "failed"`) {
				return `{"finish":"done"}`
			}
			return `{"plan":"waiting"}`
		})
	}
	return script
}

func TestMergeCheckFailsClosedWhenUnconfiguredEvenWithoutRebase(t *testing.T) {
	repo := initDaemonGitRepo(t)
	script := singleJobFinishScript("add unverified file")

	runner := &scriptableRunner{
		run: func(_ context.Context, job store.Job, events agent.EventSink, _ agent.CheckpointStore) (string, error) {
			if err := os.WriteFile(filepath.Join(job.ExecutionRoot(), "unverified.txt"), []byte("change\n"), 0o644); err != nil {
				return "", err
			}
			_ = events(agent.AgentEvent{Type: "verification", Data: verification.Event("passed", "go test ./...")})
			return "wrote file", nil
		},
	}

	state, session := startAutonomousProductionMerge(
		t, repo, `{"provider":"chatgpt","chatgpt_model":"m"}`, 1, script, runner, nil,
	)
	details := waitAutonomousSession(t, state, session.ID, store.AutonomousCompleted)
	if len(details.Jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(details.Jobs))
	}
	job := details.Jobs[0]
	t.Cleanup(func() {
		_ = worktree.NewManager().Cleanup(context.Background(), repo, job.WorktreeRoot, job.WorktreeBranch)
	})

	if job.Status != store.JobFailed || job.MergeStatus != store.MergeFailed {
		t.Fatalf("job status=%s merge_status=%s err=%q, want failed/failed", job.Status, job.MergeStatus, job.Error)
	}
	if job.Verification != worktree.CheckStatusUnavailable {
		t.Fatalf("unavailable check left a stale verification status: %q", job.Verification)
	}
	if !strings.Contains(job.Error, "merge_check_command") || !strings.Contains(job.Error, "settings.json") {
		t.Fatalf("expected actionable config error mentioning merge_check_command and settings.json, got %q", job.Error)
	}
	if runner.callCount() != 1 {
		t.Fatalf("runner invoked %d times, want 1 (config error must not enter model retry loop)", runner.callCount())
	}
	if _, err := os.Stat(filepath.Join(repo, "unverified.txt")); !os.IsNotExist(err) {
		t.Fatal("unverified.txt was fast-forwarded into main without merge_check_command")
	}
	if _, err := os.Stat(job.WorktreeRoot); err != nil {
		t.Fatalf("expected failed worktree branch to be preserved at %s: %v", job.WorktreeRoot, err)
	}
}

func TestMergeCheckNeverReplaysModelVerificationCommandAfterRebase(t *testing.T) {
	repo := initDaemonGitRepo(t)
	script := singleJobFinishScript("add rebased file")

	runner := &scriptableRunner{
		run: func(_ context.Context, job store.Job, events agent.EventSink, _ agent.CheckpointStore) (string, error) {
			if err := os.WriteFile(filepath.Join(repo, "main-only.txt"), []byte("from main\n"), 0o644); err != nil {
				return "", err
			}
			for _, args := range [][]string{{"add", "main-only.txt"}, {"commit", "-m", "main moved"}} {
				cmd := exec.Command("git", args...)
				cmd.Dir = repo
				if out, err := cmd.CombinedOutput(); err != nil {
					return "", errors.New(string(out))
				}
			}
			if err := os.WriteFile(filepath.Join(job.ExecutionRoot(), "rebased.txt"), []byte("from branch\n"), 0o644); err != nil {
				return "", err
			}
			_ = events(agent.AgentEvent{Type: "verification", Data: verification.Event("passed", "go test ./...")})
			return "done", nil
		},
	}

	state, session := startAutonomousProductionMerge(
		t, repo, `{"provider":"chatgpt","chatgpt_model":"m"}`, 1, script, runner, nil,
	)
	details := waitAutonomousSession(t, state, session.ID, store.AutonomousCompleted)
	job := details.Jobs[0]
	t.Cleanup(func() {
		_ = worktree.NewManager().Cleanup(context.Background(), repo, job.WorktreeRoot, job.WorktreeBranch)
	})

	if job.Status != store.JobFailed || job.MergeStatus != store.MergeFailed {
		t.Fatalf("job status=%s merge_status=%s err=%q, want failed/failed", job.Status, job.MergeStatus, job.Error)
	}
	if !strings.Contains(job.Error, "merge_check_command") {
		t.Fatalf("expected actionable error about merge_check_command, got %q", job.Error)
	}
	if runner.callCount() != 1 {
		t.Fatalf("runner invoked %d times, want 1 (must not retry on missing config)", runner.callCount())
	}
	if _, err := os.Stat(filepath.Join(repo, "rebased.txt")); !os.IsNotExist(err) {
		t.Fatal("rebased.txt merged into main by replaying model verification string")
	}
}

func TestMergeCheckFailsClosedOnSettingsErrorWithoutModelRetry(t *testing.T) {
	repo := initDaemonGitRepo(t)
	script := singleJobFinishScript("edit file with broken settings")

	runner := &scriptableRunner{
		run: func(_ context.Context, job store.Job, _ agent.EventSink, _ agent.CheckpointStore) (string, error) {
			if err := os.WriteFile(filepath.Join(job.ExecutionRoot(), "change.txt"), []byte("x\n"), 0o644); err != nil {
				return "", err
			}
			settings := filepath.Join(os.Getenv("PEARL_CONFIG_DIR"), "settings.json")
			if err := os.WriteFile(settings, []byte("{corrupt json"), 0o600); err != nil {
				return "", err
			}
			return "wrote change", nil
		},
	}

	state, session := startAutonomousProductionMerge(
		t, repo, `{"provider":"chatgpt","chatgpt_model":"m"}`, 1, script, runner, nil,
	)

	details := waitAutonomousSession(t, state, session.ID, store.AutonomousCompleted)
	job := details.Jobs[0]
	t.Cleanup(func() {
		_ = worktree.NewManager().Cleanup(context.Background(), repo, job.WorktreeRoot, job.WorktreeBranch)
	})

	if job.Status != store.JobFailed || job.MergeStatus != store.MergeFailed {
		t.Fatalf("job status=%s merge_status=%s err=%q, want failed/failed", job.Status, job.MergeStatus, job.Error)
	}
	if !strings.Contains(job.Error, "settings.json") {
		t.Fatalf("expected actionable settings error, got %q", job.Error)
	}
	if runner.callCount() != 1 {
		t.Fatalf("runner invoked %d times, want 1 (settings error must not enter model retry loop)", runner.callCount())
	}
	if _, err := os.Stat(filepath.Join(repo, "change.txt")); !os.IsNotExist(err) {
		t.Fatal("change.txt reached main checkout despite broken settings.json")
	}
}

func TestMergeCheckFailsClosedOnInvalidOrMissingExecutableWithoutModelRetry(t *testing.T) {
	cases := []struct {
		name string
		cmd  []string
	}{
		{name: "relative_path", cmd: []string{"./scripts/check.sh"}},
		{name: "missing_binary", cmd: []string{"pearl-nonexistent-merge-check-binary-xyz"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := initDaemonGitRepo(t)
			script := singleJobFinishScript("edit file")
			settingsBytes, err := json.Marshal(map[string]any{
				"provider":            "chatgpt",
				"chatgpt_model":       "m",
				"merge_check_command": tc.cmd,
			})
			if err != nil {
				t.Fatal(err)
			}
			runner := &scriptableRunner{
				run: func(_ context.Context, job store.Job, _ agent.EventSink, _ agent.CheckpointStore) (string, error) {
					if err := os.WriteFile(filepath.Join(job.ExecutionRoot(), "item.txt"), []byte("x\n"), 0o644); err != nil {
						return "", err
					}
					return "done", nil
				},
			}
			state, session := startAutonomousProductionMerge(
				t, repo, string(settingsBytes), 1, script, runner, nil,
			)
			details := waitAutonomousSession(t, state, session.ID, store.AutonomousCompleted)
			job := details.Jobs[0]
			t.Cleanup(func() {
				_ = worktree.NewManager().Cleanup(context.Background(), repo, job.WorktreeRoot, job.WorktreeBranch)
			})

			if job.Status != store.JobFailed || job.MergeStatus != store.MergeFailed {
				t.Fatalf("job status=%s merge_status=%s err=%q, want failed/failed", job.Status, job.MergeStatus, job.Error)
			}
			if !strings.Contains(job.Error, "merge_check_command") {
				t.Fatalf("expected actionable error referencing merge_check_command, got %q", job.Error)
			}
			if runner.callCount() != 1 {
				t.Fatalf("runner invoked %d times, want 1 (invalid command config must not enter model retry loop)", runner.callCount())
			}
			if _, err := os.Stat(filepath.Join(repo, "item.txt")); !os.IsNotExist(err) {
				t.Fatal("item.txt merged despite invalid merge_check_command")
			}
		})
	}
}

func TestMergeCheckFailsClosedWhenSandboxUnavailableWithoutModelRetry(t *testing.T) {
	classified := classifyMergeCheckError(context.Background(), "go test ./...", agent.ErrNoSandbox)
	if !errors.Is(classified, worktree.ErrVerificationUnavailable) || !errors.Is(classified, agent.ErrNoSandbox) {
		t.Fatalf("classifyMergeCheckError(ErrNoSandbox) = %v, want ErrVerificationUnavailable + ErrNoSandbox", classified)
	}

	repo := initDaemonGitRepo(t)
	script := singleJobFinishScript("edit file without sandbox")
	runner := &scriptableRunner{
		run: func(_ context.Context, job store.Job, _ agent.EventSink, _ agent.CheckpointStore) (string, error) {
			if err := os.WriteFile(filepath.Join(job.ExecutionRoot(), "nosandbox.txt"), []byte("x\n"), 0o644); err != nil {
				return "", err
			}
			return "done", nil
		},
	}
	mergeCheck := func(_ context.Context, _ store.Job, _ string, _ bool, _ agent.EventSink) (string, string, error) {
		return "go test ./...", "", agent.ErrNoSandbox
	}
	state, session := startAutonomousProductionMerge(
		t, repo, `{"provider":"chatgpt","chatgpt_model":"m"}`, 1, script, runner, mergeCheck,
	)
	details := waitAutonomousSession(t, state, session.ID, store.AutonomousCompleted)
	job := details.Jobs[0]
	t.Cleanup(func() {
		_ = worktree.NewManager().Cleanup(context.Background(), repo, job.WorktreeRoot, job.WorktreeBranch)
	})

	if job.Status != store.JobFailed || job.MergeStatus != store.MergeFailed {
		t.Fatalf("job status=%s merge_status=%s err=%q, want failed/failed", job.Status, job.MergeStatus, job.Error)
	}
	if !strings.Contains(strings.ToLower(job.Error), "sandbox") {
		t.Fatalf("expected actionable sandbox error, got %q", job.Error)
	}
	if runner.callCount() != 1 {
		t.Fatalf("runner invoked %d times, want 1 (unavailable sandbox must not enter model retry loop)", runner.callCount())
	}
	if _, err := os.Stat(filepath.Join(repo, "nosandbox.txt")); !os.IsNotExist(err) {
		t.Fatal("nosandbox.txt merged into main despite unavailable sandbox")
	}
}

func TestMergeCheckProductionBenignFixturePassesWithoutRebase(t *testing.T) {
	repo := initDaemonGitRepo(t)
	requireCommandSandbox(t, repo)
	checker := buildBenignMergeCheckBinary(t)

	literalToken := "$LITERAL_TOKEN ^ok; echo safe"
	script := singleJobFinishScript("write verified fixture")
	settingsBytes, err := json.Marshal(map[string]any{
		"provider":            "chatgpt",
		"chatgpt_model":       "m",
		"merge_check_command": []string{checker, "feature.txt", literalToken},
	})
	if err != nil {
		t.Fatal(err)
	}

	runner := &scriptableRunner{
		run: func(_ context.Context, job store.Job, _ agent.EventSink, _ agent.CheckpointStore) (string, error) {
			if err := os.WriteFile(filepath.Join(job.ExecutionRoot(), "feature.txt"), []byte(literalToken+"\n"), 0o644); err != nil {
				return "", err
			}
			return "wrote verified feature", nil
		},
	}

	state, session := startAutonomousProductionMerge(
		t, repo, string(settingsBytes), 1, script, runner, nil,
	)
	details := waitAutonomousSession(t, state, session.ID, store.AutonomousCompleted)
	job := details.Jobs[0]

	if job.Status != store.JobCompleted || job.MergeStatus != store.MergeMerged || job.MergeCommit == "" {
		t.Fatalf("job status=%s merge_status=%s commit=%s err=%q", job.Status, job.MergeStatus, job.MergeCommit, job.Error)
	}
	if runner.callCount() != 1 {
		t.Fatalf("runner invoked %d times, want 1", runner.callCount())
	}
	got, err := os.ReadFile(filepath.Join(repo, "feature.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != literalToken {
		t.Fatalf("main feature.txt = %q, want %q", string(got), literalToken)
	}
	if _, err := os.Stat(job.WorktreeRoot); !os.IsNotExist(err) {
		t.Fatalf("expected merged worktree to be cleaned up, still exists at %s", job.WorktreeRoot)
	}

	events, err := state.EventsOfType(context.Background(), job.ID, "verification")
	if err != nil {
		t.Fatal(err)
	}
	sawRunning, sawPassed := false, false
	for _, ev := range events {
		if strings.Contains(ev.Data, `"status":"running"`) && strings.Contains(ev.Data, "benign-check") {
			sawRunning = true
		}
		if strings.Contains(ev.Data, `"status":"passed"`) && strings.Contains(ev.Data, "benign-check") {
			sawPassed = true
		}
	}
	if !sawRunning || !sawPassed {
		t.Fatalf("expected production agent.RunMergeCheck verification events (running=%v passed=%v), got %+v", sawRunning, sawPassed, events)
	}
}

func TestMergeCheckProductionBenignFixtureFailureAutoFixAndMerge(t *testing.T) {
	repo := initDaemonGitRepo(t)
	requireCommandSandbox(t, repo)
	checker := buildBenignMergeCheckBinary(t)

	script := singleJobFinishScript("update feature")
	settingsBytes, err := json.Marshal(map[string]any{
		"provider":            "chatgpt",
		"chatgpt_model":       "m",
		"merge_check_command": []string{checker, "feature.txt", "expected-value"},
	})
	if err != nil {
		t.Fatal(err)
	}

	sawRealCheckFailure := false
	runner := &scriptableRunner{
		run: func(_ context.Context, job store.Job, _ agent.EventSink, _ agent.CheckpointStore) (string, error) {
			if strings.HasPrefix(job.InputToolCallID, store.FollowUpIDPrefix) {
				if !strings.Contains(job.InputResponse, "FAIL: feature.txt") || !strings.Contains(job.InputResponse, "expected-value") {
					return "", errors.New("expected real checker failure output in follow-up prompt: " + job.InputResponse)
				}
				sawRealCheckFailure = true
				if err := os.WriteFile(filepath.Join(job.ExecutionRoot(), "feature.txt"), []byte("expected-value\n"), 0o644); err != nil {
					return "", err
				}
				return "fixed feature", nil
			}
			if err := os.WriteFile(filepath.Join(job.ExecutionRoot(), "feature.txt"), []byte("broken-value\n"), 0o644); err != nil {
				return "", err
			}
			return "broken feature", nil
		},
	}

	state, session := startAutonomousProductionMerge(
		t, repo, string(settingsBytes), 1, script, runner, nil,
	)
	details := waitAutonomousSession(t, state, session.ID, store.AutonomousCompleted)
	job := details.Jobs[0]

	if job.Status != store.JobCompleted || job.MergeStatus != store.MergeMerged || job.MergeCommit == "" {
		t.Fatalf("job status=%s merge_status=%s commit=%s err=%q", job.Status, job.MergeStatus, job.MergeCommit, job.Error)
	}
	if !sawRealCheckFailure || runner.callCount() != 2 {
		t.Fatalf("sawRealCheckFailure=%v callCount=%d, want true, 2", sawRealCheckFailure, runner.callCount())
	}
	got, err := os.ReadFile(filepath.Join(repo, "feature.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != "expected-value" {
		t.Fatalf("main feature.txt = %q, want expected-value", string(got))
	}
}

func TestMergeCheckProductionBenignFixtureAfterRebase(t *testing.T) {
	repo := initDaemonGitRepo(t)
	requireCommandSandbox(t, repo)
	checker := buildBenignMergeCheckBinary(t)

	script := singleJobFinishScript("add branch file after main advances")
	settingsBytes, err := json.Marshal(map[string]any{
		"provider":            "chatgpt",
		"chatgpt_model":       "m",
		"merge_check_command": []string{checker, "extra.txt", "from-main", "branch.txt", "from-branch"},
	})
	if err != nil {
		t.Fatal(err)
	}

	var advanceOnce sync.Once
	runner := &scriptableRunner{
		run: func(_ context.Context, job store.Job, _ agent.EventSink, _ agent.CheckpointStore) (string, error) {
			var advanceErr error
			advanceOnce.Do(func() {
				if err := os.WriteFile(filepath.Join(repo, "extra.txt"), []byte("from-main\n"), 0o644); err != nil {
					advanceErr = err
					return
				}
				for _, args := range [][]string{{"add", "extra.txt"}, {"commit", "-m", "add extra"}} {
					cmd := exec.Command("git", args...)
					cmd.Dir = repo
					if out, err := cmd.CombinedOutput(); err != nil {
						advanceErr = errors.New(string(out))
						return
					}
				}
			})
			if advanceErr != nil {
				return "", advanceErr
			}
			if err := os.WriteFile(filepath.Join(job.ExecutionRoot(), "branch.txt"), []byte("from-branch\n"), 0o644); err != nil {
				return "", err
			}
			return "added branch.txt", nil
		},
	}

	state, session := startAutonomousProductionMerge(
		t, repo, string(settingsBytes), 1, script, runner, nil,
	)
	details := waitAutonomousSession(t, state, session.ID, store.AutonomousCompleted)
	job := details.Jobs[0]

	if job.Status != store.JobCompleted || job.MergeStatus != store.MergeMerged || job.MergeCommit == "" {
		t.Fatalf("job status=%s merge_status=%s commit=%s err=%q", job.Status, job.MergeStatus, job.MergeCommit, job.Error)
	}
	for _, name := range []string{"extra.txt", "branch.txt"} {
		if _, err := os.Stat(filepath.Join(repo, name)); err != nil {
			t.Fatalf("main missing %s after rebased merge: %v", name, err)
		}
	}
}

func TestDaemonMarkerScanErrorFailsClosedWithoutRetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlink to exercise safe-read marker scan failure")
	}
	repo := initDaemonGitRepo(t)
	script := &scriptedOrchestrator{replies: []func(string) string{
		reply(decisionWith(
			orchestratorJobRequest{Model: "claude/opus", Prompt: "edit shared A"},
			orchestratorJobRequest{Model: "chatgpt/gpt-6", Prompt: "edit shared B"},
		)),
	}}
	for range 10 {
		script.replies = append(script.replies, func(prompt string) string {
			if strings.Contains(prompt, `"status": "failed"`) && strings.Contains(prompt, `"status": "completed"`) {
				return `{"finish":"done"}`
			}
			return `{"plan":"waiting"}`
		})
	}

	var mu sync.Mutex
	started := 0
	bothStarted := make(chan struct{})
	followUps := 0

	runner := &scriptableRunner{
		run: func(_ context.Context, job store.Job, _ agent.EventSink, _ agent.CheckpointStore) (string, error) {
			execDir := job.ExecutionRoot()
			if strings.HasPrefix(job.InputToolCallID, store.FollowUpIDPrefix) {
				mu.Lock()
				followUps++
				mu.Unlock()
				if err := os.WriteFile(filepath.Join(execDir, "shared.txt"), []byte("line A\nline B\n"), 0o644); err != nil {
					return "", err
				}
				outside := filepath.Join(t.TempDir(), "secret.txt")
				if err := os.WriteFile(outside, []byte("secret\n"), 0o600); err != nil {
					return "", err
				}
				if err := os.Symlink(outside, filepath.Join(execDir, "sneaky-link.txt")); err != nil {
					return "", err
				}
				return "resolved with symlink", nil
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
	state, session := startAutonomousProductionMerge(
		t, repo, `{"provider":"chatgpt","chatgpt_model":"m","max_concurrency":4}`, 2, script, runner, mergeCheck,
	)
	details := waitAutonomousSession(t, state, session.ID, store.AutonomousCompleted)

	var failedJob store.Job
	for _, job := range details.Jobs {
		if job.Status == store.JobFailed {
			failedJob = job
		}
	}
	if failedJob.ID == "" {
		t.Fatalf("expected failed job on incomplete marker scan, got %+v", details.Jobs)
	}
	t.Cleanup(func() {
		_ = worktree.NewManager().Cleanup(context.Background(), repo, failedJob.WorktreeRoot, failedJob.WorktreeBranch)
	})
	if failedJob.MergeStatus != store.MergeFailed {
		t.Fatalf("failedJob.MergeStatus = %q, want %q", failedJob.MergeStatus, store.MergeFailed)
	}
	if !strings.Contains(failedJob.Error, "conflict marker scan incomplete") || !strings.Contains(failedJob.Error, "sneaky-link.txt") {
		t.Fatalf("unexpected error: %q", failedJob.Error)
	}
	if followUps != 1 {
		t.Fatalf("followUps = %d, want 1 (incomplete marker scan must fail closed immediately without further retries)", followUps)
	}
	if _, err := os.Stat(filepath.Join(repo, "sneaky-link.txt")); !os.IsNotExist(err) {
		t.Fatal("sneaky-link.txt reached main checkout despite incomplete marker scan")
	}
}
