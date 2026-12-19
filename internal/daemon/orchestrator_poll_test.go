package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/internal/resource"
	"github.com/August-H/pearl-cli/internal/store"
)

func TestOrchestratorPollsStatesAndRechecksReports(t *testing.T) {
	writeCodexTestConfig(t, `{"provider":"chatgpt","chatgpt_model":"m"}`)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var reads, polls, asks int
	runner := OrchestratorRunner{
		Poll: time.Millisecond,
		Ask: func(_ context.Context, _ store.AutonomousSession, prompt string, _ orchestratorProgress) (string, error) {
			asks++
			if asks == 1 {
				return "{}", nil
			}
			if !strings.Contains(prompt, `"result": "final report"`) || !strings.Contains(prompt, `"new_report": true`) {
				t.Fatal("started a turn with a stale or incomplete report")
			}
			return `{"finish":"done"}`, nil
		},
	}
	session := store.AutonomousSession{Orchestrator: testModels[0], AllowedModels: testModels}
	outcome, err := runner.Run(ctx, session, AutonomousTools{
		ListJobs: func(context.Context) ([]store.Job, error) {
			reads++
			// The first apparent completion races with a retry. Its full
			// snapshot is running again and must not cause a paid turn.
			if reads <= 2 {
				return []store.Job{{ID: "a", Status: store.JobRunning}}, nil
			}
			return []store.Job{{ID: "a", Status: store.JobCompleted, Result: "final report"}}, nil
		},
		ListJobStates: func(context.Context) ([]store.AutonomousState, error) {
			polls++
			status := store.JobRunning
			if polls == 5 || polls >= 8 {
				status = store.JobCompleted
			}
			return []store.AutonomousState{{ID: "a", Status: status}}, nil
		},
		Reviewing:    func(context.Context) error { return nil },
		Working:      func(context.Context) error { return nil },
		TurnStarted:  func(context.Context, string) (int, error) { return asks + 1, nil },
		TurnProgress: func(int, string, int) {},
		TurnFinished: func(int, string) {},
	})
	if err != nil || !outcome.Finished || reads != 3 || polls != 9 || asks != 2 {
		t.Fatalf("outcome=%+v err=%v details=%d polls=%d turns=%d", outcome, err, reads, polls, asks)
	}
}

func TestOrchestratorStatePollEnforcesSessionBudget(t *testing.T) {
	writeCodexTestConfig(t, `{"provider":"chatgpt","chatgpt_model":"m"}`)
	state, err := store.Open(filepath.Join(t.TempDir(), "pearl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	session, err := state.CreateAutonomousSession(ctx, store.AutonomousConfig{
		Goal: "work", WorkspaceRoot: t.TempDir(), Orchestrator: testModels[0], AllowedModels: testModels, MaxTokens: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.CreateAutonomousJob(ctx, session.ID, "queued", "", ""); err != nil {
		t.Fatal(err)
	}
	runner := OrchestratorRunner{
		Ask: func(ctx context.Context, _ store.AutonomousSession, _ string, _ orchestratorProgress) (string, error) {
			// Even a provider that ignores its usage error cannot bypass
			// the budget check when the orchestrator next polls.
			if err := resource.Report(ctx, resource.Usage{Tokens: 10}); !errors.Is(err, resource.ErrBudgetExceeded) {
				t.Errorf("usage error = %v", err)
			}
			return "{}", nil
		},
	}
	manager := NewAutonomousManager(state, NewManager(state, &childRunner{}), runner)
	manager.startSession(ctx, session)
	manager.Wait()
	details, err := state.AutonomousDetails(t.Context(), session.ID)
	if err != nil || details.Session.Status != store.AutonomousFailed || !strings.Contains(details.Session.Error, "session token limit 10") ||
		len(details.Jobs) != 1 || details.Jobs[0].Status != store.JobCancelled || details.Usage.Tokens != 10 {
		t.Fatalf("details=%+v, err=%v", details, err)
	}
}
