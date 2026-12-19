package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/August-H/pearl-cli/internal/workspacechanges"
)

// JobChangeRun records one execution, including retries and follow-ups. Completed
// reports are immutable so intervening jobs' edits cannot enter a later diff.
type JobChangeRun struct {
	ID         int64                   `json:"id"`
	StartedAt  time.Time               `json:"started_at"`
	FinishedAt *time.Time              `json:"finished_at,omitempty"`
	Report     workspacechanges.Report `json:"report"`
}

func (s *Store) BeginChangeRun(ctx context.Context, jobID string, baseline *workspacechanges.Snapshot, report workspacechanges.Report) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	saved, err := encodeSnapshot(baseline)
	if err != nil {
		return 0, err
	}
	encoded, err := encodeReport(report)
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// Cached SQLite statements retain their last bound BLOBs until rebound
	// or finalized. Use one-shot writes so a completed run releases its data.
	result, err := s.db.ExecContext(context.Background(), stmtSQL[stmtBeginChangeRun], jobID, saved, encoded, nowText())
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func (s *Store) CompleteChangeRun(ctx context.Context, id int64, report workspacechanges.Report) error {
	encoded, err := encodeReport(report)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	result, err := s.db.ExecContext(context.Background(), stmtSQL[stmtCompleteChangeRun], encoded, nowText(), id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count != 1 {
		return fmt.Errorf("change capture %d is missing or already finished", id)
	}
	if err == nil {
		_, _ = s.db.ExecContext(context.Background(), "PRAGMA incremental_vacuum(256)")
	}
	return err
}

const maxChangeRuns = 100

func (s *Store) ListChangeRuns(ctx context.Context, jobID string) ([]JobChangeRun, error) {
	st, err := s.prepared(ctx, stmtListChangeRuns)
	if err != nil {
		return nil, err
	}
	rows, err := st.QueryContext(context.Background(), jobID, maxChangeRuns)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	runs := make([]JobChangeRun, 0, 4)
	slab := newTimeSlab(4)
	var started string
	var finished sql.NullString
	for rows.Next() {
		runs = append(runs, JobChangeRun{})
		run := &runs[len(runs)-1]
		reportScanner := changeReport{report: &run.Report}
		if err := rows.Scan(&run.ID, &started, &finished, &reportScanner); err != nil {
			return nil, err
		}
		run.StartedAt, err = parseTimeFast(started)
		if err != nil {
			return nil, err
		}
		run.FinishedAt, err = slab.parseOptional(finished)
		if err != nil {
			return nil, err
		}
	}
	return runs, rows.Err()
}

type OpenChangeRun struct {
	ID            int64
	WorkspaceRoot string
	Baseline      *workspacechanges.Snapshot
	Report        workspacechanges.Report
}

// Decode while the driver's BLOB is valid. Scanning into []byte first would
// make database/sql copy the entire encoded workspace before decoding it.
type changeBaseline struct {
	snapshot *workspacechanges.Snapshot
}

func (baseline *changeBaseline) Scan(value any) error {
	switch data := value.(type) {
	case nil:
		baseline.snapshot = nil
		return nil
	case []byte:
		snap, err := decodeSnapshot(data)
		if err != nil {
			return err
		}
		baseline.snapshot = snap
		return nil
	case string:
		snap, err := decodeSnapshot([]byte(data))
		if err != nil {
			return err
		}
		baseline.snapshot = snap
		return nil
	default:
		return fmt.Errorf("unexpected change baseline type %T", value)
	}
}

type changeReport struct {
	report *workspacechanges.Report
}

func (r *changeReport) Scan(value any) error {
	switch data := value.(type) {
	case []byte:
		return decodeReport(data, r.report)
	case string:
		return decodeReport([]byte(data), r.report)
	default:
		return fmt.Errorf("unexpected change report type %T", value)
	}
}

// LoadChangeBaseline returns the starting files for one unfinished run, or
// nil when capturing the starting files failed.
func (s *Store) LoadChangeBaseline(ctx context.Context, id int64) (*workspacechanges.Snapshot, error) {
	st, err := s.prepared(ctx, stmtLoadChangeBaseline)
	if err != nil {
		return nil, err
	}
	var baseline changeBaseline
	err = st.QueryRowContext(context.Background(), id).Scan(&baseline)
	if err != nil {
		return nil, fmt.Errorf("load change baseline %d: %w", id, err)
	}
	return baseline.snapshot, nil
}

// NextOpenChangeRun loads just one baseline, keeping recovery memory bounded
// even if many sessions were interrupted together.
func (s *Store) NextOpenChangeRun(ctx context.Context) (OpenChangeRun, bool, error) {
	st, err := s.prepared(ctx, stmtNextOpenChangeRun)
	if err != nil {
		return OpenChangeRun{}, false, err
	}
	var run OpenChangeRun
	var baseline changeBaseline
	reportScanner := changeReport{report: &run.Report}
	err = st.QueryRowContext(context.Background()).Scan(&run.ID, &run.WorkspaceRoot, &baseline, &reportScanner)
	if err == sql.ErrNoRows {
		return run, false, nil
	}
	if err != nil {
		return run, false, err
	}
	run.Baseline = baseline.snapshot
	return run, true, nil
}
