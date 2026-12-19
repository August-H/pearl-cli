package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAutonomousStatePollsMatchDetails(t *testing.T) {
	ctx := t.Context()
	state := openTestStore(t)
	root := t.TempDir()
	session, err := state.CreateAutonomousSession(ctx, AutonomousConfig{Goal: "audit", WorkspaceRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	completed, err := state.CreateAutonomousJob(ctx, session.ID, "investigate", "provider", "model")
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := state.ClaimNextJob(ctx); err != nil || !found {
		t.Fatalf("claim found=%v, err=%v", found, err)
	}
	report := strings.Repeat("complete report\n", 8192)
	if err := state.FinishJob(ctx, completed.ID, JobCompleted, report, ""); err != nil {
		t.Fatal(err)
	}
	waiting, err := state.CreateAutonomousJob(ctx, session.ID, "ask", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := state.ClaimNextJob(ctx); err != nil || !found {
		t.Fatalf("claim found=%v, err=%v", found, err)
	}
	if err := state.PauseForInput(ctx, waiting.ID, "call", "Which file?"); err != nil {
		t.Fatal(err)
	}
	if err := state.UpdateAutonomousSession(ctx, session.ID, AutonomousWaitingInput, "paused", ""); err != nil {
		t.Fatal(err)
	}
	other, err := state.CreateAutonomousSession(ctx, AutonomousConfig{Goal: "other", WorkspaceRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.CreateAutonomousJob(ctx, other.ID, "unrelated", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := state.UpdateAutonomousSession(ctx, other.ID, AutonomousCompleted, "done", ""); err != nil {
		t.Fatal(err)
	}
	open, err := state.OpenAutonomousSessionStates(ctx)
	if err != nil || !slices.Equal(open, []AutonomousState{{session.ID, AutonomousWaitingInput}}) {
		t.Fatalf("open sessions = %v, err=%v", open, err)
	}
	got, err := state.AutonomousJobStates(ctx, session.ID)
	want := []AutonomousState{{completed.ID, JobCompleted}, {waiting.ID, JobWaitingInput}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("jobs = %v, want %v, err=%v", got, want, err)
	}
	details, err := state.AutonomousDetails(ctx, session.ID)
	if err != nil || len(details.Jobs) != 2 || details.Jobs[0].Result != report ||
		details.Jobs[1].Question != "Which file?" || details.Jobs[1].InputToolCallID != "call" {
		t.Fatalf("lost job details, err=%v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := state.AutonomousJobStates(cancelled, session.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled poll returned %v", err)
	}
}

func TestAutonomousJobsKeepInsertionOrderOnTimestampTie(t *testing.T) {
	ctx := t.Context()
	state := openTestStore(t)
	session, err := state.CreateAutonomousSession(ctx, AutonomousConfig{Goal: "test", WorkspaceRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	// Two assignments can land on the same clock tick. Choose IDs whose
	// alphabetical order is the reverse of their insertion order.
	created := nowText()
	want := []AutonomousState{{"zebra", JobQueued}, {"ant", JobQueued}}
	for _, job := range want {
		if _, err := state.db.ExecContext(ctx, `INSERT INTO jobs(id, prompt, workspace_root, status, created_at)
VALUES (?, 'test', ?, ?, ?)`, job.ID, session.WorkspaceRoot, job.Status, created); err != nil {
			t.Fatal(err)
		}
		if _, err := state.db.ExecContext(ctx, `INSERT INTO autonomous_jobs(session_id, job_id, created_at)
VALUES (?, ?, ?)`, session.ID, job.ID, created); err != nil {
			t.Fatal(err)
		}
	}
	states, err := state.AutonomousJobStates(ctx, session.ID)
	if err != nil || !slices.Equal(states, want) {
		t.Errorf("polled jobs = %v, want %v, err=%v", states, want, err)
	}
	jobs, err := state.ListAutonomousJobs(ctx, session.ID)
	if err != nil || len(jobs) != 2 || jobs[0].ID != want[0].ID || jobs[1].ID != want[1].ID {
		t.Errorf("full jobs = %v, want %v, err=%v", jobs, want, err)
	}
}

// Each iteration polls six sessions. Each has 16 assignments (16 KiB each),
// 14 completed reports (64 KiB each), one running job and one queued job.
func BenchmarkAutonomousPolling(b *testing.B) {
	state, err := Open(filepath.Join(b.TempDir(), "pearl.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { state.Close() })
	ctx := b.Context()
	var sessions [6]string
	if err := state.SetResourceLimits(ctx, ResourceLimits{MaxConcurrency: len(sessions)}); err != nil {
		b.Fatal(err)
	}
	prompt := strings.Repeat("p", 16<<10)
	report := strings.Repeat("r", 64<<10)
	for i := range sessions {
		session, err := state.CreateAutonomousSession(ctx, AutonomousConfig{Goal: prompt, WorkspaceRoot: b.TempDir(), MaxSubagents: 2})
		if err != nil {
			b.Fatal(err)
		}
		sessions[i] = session.ID
		if err := state.SetAutonomousPlan(ctx, session.ID, prompt); err != nil {
			b.Fatal(err)
		}
		for j := range 16 {
			job, err := state.CreateAutonomousJob(ctx, session.ID, prompt, "", "")
			if err != nil {
				b.Fatal(err)
			}
			if j < 14 {
				if _, err := state.db.ExecContext(ctx, "UPDATE jobs SET status=?, result=? WHERE id=?", JobCompleted, report, job.ID); err != nil {
					b.Fatal(err)
				}
			}
		}
	}
	for range sessions {
		if _, found, err := state.ClaimNextJob(ctx); err != nil || !found {
			b.Fatalf("claim found=%v, err=%v", found, err)
		}
	}
	for _, full := range []bool{true, false} {
		name := "States"
		if full {
			name = "Full"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			var err error
			for b.Loop() {
				if full {
					_, err = state.ListOpenAutonomousSessions(ctx)
				} else {
					_, err = state.OpenAutonomousSessionStates(ctx)
				}
				if err != nil {
					b.Fatal(err)
				}
				for _, id := range sessions {
					if err := state.CheckResourceBudget(ctx, "", id); err != nil {
						b.Fatal(err)
					}
					if full {
						_, err = state.ListAutonomousJobs(ctx, id)
					} else {
						_, err = state.AutonomousJobStates(ctx, id)
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
