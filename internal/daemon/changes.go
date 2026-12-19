package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
	"github.com/August-H/pearl-cli/internal/workspacechanges"
)

func (m *Manager) beginChanges(ctx context.Context, job store.Job) (store.OpenChangeRun, error) {
	// Each capture can hold 32 MiB of text plus encoding or diff buffers.
	// Share two slots across starts and finishes, releasing them while the
	// agents run. Queueing doesn't consume the filesystem timeout.
	var before workspacechanges.Snapshot
	var err error
	execRoot := job.ExecutionRoot()
	select {
	case m.snapshotSlots <- struct{}{}:
		defer func() { <-m.snapshotSlots }()
		capture, cancel := context.WithTimeout(ctx, 20*time.Second)
		before, err = workspacechanges.Capture(capture, execRoot, nil)
		cancel()
	case <-ctx.Done():
		err = ctx.Err()
	}
	run := store.OpenChangeRun{WorkspaceRoot: execRoot, Report: workspacechanges.Report{Changes: []workspacechanges.Change{}}}
	var baseline *workspacechanges.Snapshot
	if err != nil {
		run.Report.Notes = append(run.Report.Notes, "Could not capture starting files: "+err.Error())
	} else {
		baseline = &before
	}
	write, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// The binary snapshot preserves arbitrary path bytes. Only the run ID and
	// capture notes need to stay in memory during the job.
	run.ID, err = m.store.BeginChangeRun(write, job.ID, baseline, run.Report)
	return run, err
}

func (m *Manager) finishChanges(run store.OpenChangeRun) error {
	// Even a cancelled job needs a final diff. Crash recovery runs serially
	// before the manager starts and therefore doesn't need a slot.
	m.snapshotSlots <- struct{}{}
	defer func() { <-m.snapshotSlots }()
	return finishChanges(m.store, run, false)
}

func finishChanges(state *store.Store, run store.OpenChangeRun, recovered bool) error {
	if !recovered && run.Baseline == nil {
		read, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		baseline, err := state.LoadChangeBaseline(read, run.ID)
		cancel()
		if err != nil {
			return err
		}
		run.Baseline = baseline
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	report := run.Report
	if run.Baseline != nil {
		after, err := workspacechanges.Capture(ctx, run.WorkspaceRoot, run.Baseline)
		if err != nil {
			report.Notes = append(report.Notes, "Could not capture final files: "+err.Error()+"; actual changes are unavailable.")
		} else {
			report = workspacechanges.Compare(*run.Baseline, after)
		}
	}
	if recovered {
		report.Notes = append(report.Notes, "Captured after daemon recovery; changes made while Pearl was stopped may be included.")
	}
	write, writeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer writeCancel()
	return state.CompleteChangeRun(write, run.ID, report)
}

// Recover snapshots before workers start, while no other Pearl job can edit the
// workspace. Do not silently discard a report that could not be persisted.
func recoverChanges(ctx context.Context, state *store.Store) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		run, found, err := state.NextOpenChangeRun(ctx)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		if err := finishChanges(state, run, true); err != nil {
			return fmt.Errorf("recover change capture %d: %w", run.ID, err)
		}
	}
}
