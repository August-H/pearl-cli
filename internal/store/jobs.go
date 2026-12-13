package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/August-H/pearl-cli/internal/resource"
	"github.com/August-H/pearl-cli/internal/verification"
	"github.com/August-H/pearl-cli/internal/workspacepath"
	"strings"
	"time"
)

func (s *Store) CreateJob(ctx context.Context, prompt, workspaceRoot string) (Job, error) {
	return s.CreateNamedJob(ctx, "", prompt, workspaceRoot)
}

func (s *Store) CreateNamedJob(
	ctx context.Context,
	name, prompt, workspaceRoot string,
) (Job, error) {
	return s.createNamedJob(ctx, name, prompt, workspaceRoot, JobQueued)
}

func (s *Store) CreatePendingNamedJob(
	ctx context.Context,
	name, prompt, workspaceRoot string,
) (Job, error) {
	return s.createNamedJob(ctx, name, prompt, workspaceRoot, JobPending)
}

// CreatePendingJob creates a pending job that runs with the given harness, or
// with the default harness when harness is empty.
func (s *Store) CreatePendingJob(
	ctx context.Context,
	name, prompt, workspaceRoot, harness string,
) (Job, error) {
	return s.createJob(ctx, name, prompt, workspaceRoot, harness, "", JobPending)
}

// CreatePendingFolderJob creates a pending job in folder, which supplies the
// job's directory.
func (s *Store) CreatePendingFolderJob(
	ctx context.Context,
	name, prompt, harness, folder string,
) (Job, error) {
	if strings.TrimSpace(folder) == "" {
		return Job{}, errors.New("folder cannot be empty")
	}
	return s.createJob(ctx, name, prompt, "", harness, folder, JobPending)
}

// SetJobHarness records the harness that runs a job.
func (s *Store) SetJobHarness(ctx context.Context, id, harness string) error {
	harness, err := NormalizeHarness(harness)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "UPDATE jobs SET harness = ? WHERE id = ?", harness, id)
	return err
}

func (s *Store) createNamedJob(
	ctx context.Context,
	name, prompt, workspaceRoot, status string,
) (Job, error) {
	return s.createJob(ctx, name, prompt, workspaceRoot, "", "", status)
}

func (s *Store) createJob(
	ctx context.Context,
	name, prompt, workspaceRoot, harness, folder, status string,
) (Job, error) {
	name = strings.TrimSpace(name)
	if err := ValidateJobName(name); err != nil {
		return Job{}, err
	}
	harness, err := NormalizeHarness(harness)
	if err != nil {
		return Job{}, err
	}
	job := Job{
		Prompt:        prompt,
		WorkspaceRoot: workspaceRoot,
		Harness:       harness,
		Folder:        strings.TrimSpace(folder),
		Status:        status,
		CreatedAt:     time.Now().UTC(),
	}
	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer transaction.Rollback()
	if job.Folder != "" {
		err := transaction.QueryRowContext(
			ctx, "SELECT workspace_root FROM folders WHERE name = ?", job.Folder,
		).Scan(&job.WorkspaceRoot)
		if errors.Is(err, sql.ErrNoRows) {
			return Job{}, fmt.Errorf("folder %q not found", job.Folder)
		}
		if err != nil {
			return Job{}, fmt.Errorf("load folder: %w", err)
		}
	}
	if name == "" {
		job.ID, err = availableJobID(ctx, transaction)
		if err != nil {
			return Job{}, err
		}
	} else {
		job.ID = name
		var existing string
		err = transaction.QueryRowContext(
			ctx, "SELECT id FROM jobs WHERE id = ?", job.ID,
		).Scan(&existing)
		if err == nil {
			return Job{}, fmt.Errorf("job ID %q already exists", job.ID)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Job{}, fmt.Errorf("check job ID: %w", err)
		}
	}
	if _, err := transaction.ExecContext(ctx, `
INSERT INTO jobs(id, prompt, workspace_root, status, created_at, harness, folder)
VALUES (?, ?, ?, ?, ?, ?, ?)`, job.ID, job.Prompt, job.WorkspaceRoot, job.Status,
		job.CreatedAt.Format(time.RFC3339Nano), job.Harness, job.Folder); err != nil {
		return Job{}, err
	}
	if _, err := appendEventTx(ctx, transaction, job.ID, "status", job.Status); err != nil {
		return Job{}, err
	}
	return job, transaction.Commit()
}

func (s *Store) RunJob(ctx context.Context, id string) (Job, int64, error) {
	job, err := s.GetJob(ctx, id)
	if err != nil {
		return Job{}, 0, err
	}
	if err := rejectArchivedJob(job); err != nil {
		return Job{}, 0, err
	}
	switch job.Status {
	case JobPending:
		return s.QueueJob(ctx, id)
	case JobCompleted, JobFailed, JobInterrupted, JobCancelled:
		return s.RetryJob(ctx, id)
	default:
		return Job{}, 0, fmt.Errorf("job %q cannot be run from status %q", id, job.Status)
	}
}

func (s *Store) ArchiveJob(ctx context.Context, id string) error {
	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer transaction.Rollback()
	var status string
	var archived sql.NullString
	err = transaction.QueryRowContext(
		ctx, "SELECT status, archived_at FROM jobs WHERE id = ?", id,
	).Scan(&status, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("job %q not found", id)
	}
	if err != nil {
		return err
	}
	if archived.Valid {
		return fmt.Errorf("job %q is already archived", id)
	}
	if status == JobQueued || status == JobRunning {
		return fmt.Errorf("job %q cannot be archived while status is %q", id, status)
	}
	archivedAt := nowText()
	result, err := transaction.ExecContext(ctx,
		"UPDATE jobs SET archived_at = ? WHERE id = ? AND archived_at IS NULL",
		archivedAt, id,
	)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return fmt.Errorf("job %q was not archived", id)
	}
	if _, err := appendEventTx(ctx, transaction, id, "archived", archivedAt); err != nil {
		return err
	}
	return transaction.Commit()
}

func (s *Store) QueueJob(ctx context.Context, id string) (Job, int64, error) {
	job, err := s.GetJob(ctx, id)
	if err != nil {
		return Job{}, 0, err
	}
	if err := rejectArchivedJob(job); err != nil {
		return Job{}, 0, err
	}
	if job.Status != JobPending {
		return Job{}, 0, fmt.Errorf("job %q cannot be run from status %q", id, job.Status)
	}
	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, 0, err
	}
	defer transaction.Rollback()
	result, err := transaction.ExecContext(ctx, `
UPDATE jobs SET status = ?, error = '', result = '', cancel_requested = 0,
started_at = NULL, finished_at = NULL WHERE id = ? AND status = ? AND archived_at IS NULL`,
		JobQueued, id, JobPending)
	if err != nil {
		return Job{}, 0, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return Job{}, 0, err
	}
	if affected != 1 {
		return Job{}, 0, fmt.Errorf("job %q is no longer pending", id)
	}
	eventSequence, err := appendEventTx(ctx, transaction, id, "status", JobQueued)
	if err != nil {
		return Job{}, 0, err
	}
	if err := transaction.Commit(); err != nil {
		return Job{}, 0, err
	}
	job.Status = JobQueued
	job.Error = ""
	job.Result = ""
	job.CancelRequested = false
	job.StartedAt = nil
	job.FinishedAt = nil
	return job, eventSequence, nil
}

func (s *Store) GetJob(ctx context.Context, id string) (Job, error) {
	job, err := scanJob(s.db.QueryRowContext(ctx,
		"SELECT "+jobColumns+" FROM jobs WHERE id = ?", id))
	if isNotFound(err) {
		return Job{}, fmt.Errorf("job %q not found", id)
	}
	return job, err
}

func (s *Store) JobStatus(ctx context.Context, id string) (string, error) {
	var status string
	err := s.db.QueryRowContext(ctx, "SELECT status FROM jobs WHERE id = ?", id).Scan(&status)
	if isNotFound(err) {
		return "", fmt.Errorf("job %q not found", id)
	}
	return status, err
}

func (s *Store) ListJobs(ctx context.Context, limit int) ([]Job, error) {
	return s.ListJobsPage(ctx, limit, 0)
}

func (s *Store) ListJobsPage(ctx context.Context, limit, offset int) ([]Job, error) {
	return s.listJobsPage(ctx, limit, offset, jobColumns)
}

func (s *Store) ListJobSummaries(ctx context.Context, limit, offset int) ([]Job, error) {
	return s.listJobsPage(ctx, limit, offset, jobSummaryColumns)
}

func (s *Store) listJobsPage(ctx context.Context, limit, offset int, columns string) ([]Job, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+columns+" FROM jobs WHERE archived_at IS NULL ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?",
		limit, offset)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

const (
	maxActiveJobs     = 500
	maxEventsOfType   = 2000
	maxToolExecutions = 2000
)

func (s *Store) ListArchivedJobs(ctx context.Context, limit int) ([]Job, error) {
	return s.listArchivedJobs(ctx, limit, jobColumns)
}

func (s *Store) ListArchivedJobSummaries(ctx context.Context, limit int) ([]Job, error) {
	return s.listArchivedJobs(ctx, limit, jobSummaryColumns)
}

func (s *Store) listArchivedJobs(ctx context.Context, limit int, columns string) ([]Job, error) {
	if limit <= 0 {
		limit = 50
	} else if limit > 500 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+columns+" FROM jobs WHERE archived_at IS NOT NULL ORDER BY archived_at DESC LIMIT ?",
		limit)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

func scanJobs(rows *sql.Rows) ([]Job, error) {
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func (s *Store) ListActiveJobs(ctx context.Context) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT `+jobColumns+` FROM jobs
WHERE archived_at IS NULL AND status IN (?, ?, ?)
ORDER BY CASE status
    WHEN ? THEN 0
    WHEN ? THEN 1
    ELSE 2
END, created_at
LIMIT ?`,
		JobRunning, JobQueued, JobWaitingInput,
		JobRunning, JobWaitingInput,
		maxActiveJobs,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func (s *Store) CountJobs(ctx context.Context, status string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM jobs WHERE archived_at IS NULL AND status = ?", status,
	).Scan(&count)
	return count, err
}

// jobHasARunSlot says whether a queued job may start. Ordinary jobs run one at a
// time. A session's subagents run side by side, up to its Max Subagents, and don't
// wait for ordinary jobs. It takes the running status twice.
const jobHasARunSlot = `(
    (id NOT IN (SELECT job_id FROM autonomous_jobs) AND NOT EXISTS (
        SELECT 1 FROM jobs AS running
        WHERE running.status = ? AND running.id NOT IN (SELECT job_id FROM autonomous_jobs)
    ))
    OR EXISTS (
        SELECT 1 FROM autonomous_jobs AS mine
        JOIN autonomous_sessions AS session ON session.id = mine.session_id
        WHERE mine.job_id = jobs.id
        AND (session.max_tokens = 0 OR session.max_tokens > (SELECT COALESCE(SUM(tokens),0) FROM resource_usage WHERE session_id=mine.session_id))
        AND (session.max_cost_usd = 0 OR session.max_cost_usd > (SELECT COALESCE(SUM(cost_usd),0) FROM resource_usage WHERE session_id=mine.session_id))
        AND (
            SELECT COUNT(*) FROM autonomous_jobs AS sibling
            JOIN jobs AS running ON running.id = sibling.job_id
            WHERE sibling.session_id = mine.session_id AND running.status = ?
        ) < session.max_subagents
    )
)`

// ClaimNextJob starts the oldest queued job that has a slot free.
func (s *Store) ClaimNextJob(ctx context.Context) (Job, bool, error) {
	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, false, err
	}
	defer transaction.Rollback()
	if err := checkResourceBudget(ctx, transaction, ""); err != nil {
		if errors.Is(err, resource.ErrBudgetExceeded) {
			return Job{}, false, nil
		}
		return Job{}, false, err
	}
	var running, limit int
	if err := transaction.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM jobs WHERE status=?), max_concurrency FROM resource_limits WHERE id=1`, JobRunning).Scan(&running, &limit); err != nil {
		return Job{}, false, err
	}
	if running >= limit {
		return Job{}, false, nil
	}

	// Check every eligible candidate: a blocked workspace must not hold up jobs
	// in other checkouts. Jobs with isolated Git worktrees run in their own
	// directories and do not contend for the shared workspace lock.
	occupiedRows, err := transaction.QueryContext(ctx, "SELECT workspace_root FROM jobs WHERE status = ? AND use_worktree = 0", JobRunning)
	if err != nil {
		return Job{}, false, err
	}
	defer occupiedRows.Close()
	var occupied []string
	for occupiedRows.Next() {
		var root string
		if err := occupiedRows.Scan(&root); err != nil {
			return Job{}, false, err
		}
		occupied = append(occupied, workspacepath.CanonicalPath(root))
	}
	if err := occupiedRows.Err(); err != nil {
		return Job{}, false, err
	}
	occupiedRows.Close()
	candidateRows, err := transaction.QueryContext(ctx,
		"SELECT "+jobColumns+" FROM jobs WHERE archived_at IS NULL AND status = ? AND "+jobHasARunSlot+" ORDER BY created_at, id",
		JobQueued, JobRunning, JobRunning)
	if err != nil {
		return Job{}, false, err
	}
	defer candidateRows.Close()
	var job Job
	found := false
	for candidateRows.Next() {
		candidate, err := scanJob(candidateRows)
		if err != nil {
			return Job{}, false, err
		}
		blocked := false
		if !candidate.UseWorktree {
			for _, root := range occupied {
				if workspacepath.ContainsPath(root, candidate.WorkspaceRoot) || workspacepath.ContainsPath(candidate.WorkspaceRoot, root) {
					blocked = true
					break
				}
			}
		}
		if !blocked {
			job, found = candidate, true
			break
		}
	}
	if err := candidateRows.Err(); err != nil {
		return Job{}, false, err
	}
	candidateRows.Close()
	if !found {
		return Job{}, false, nil
	}

	started := time.Now().UTC()
	result, err := transaction.ExecContext(ctx, `
UPDATE jobs SET status = ?, started_at = ?, finished_at = NULL, error = '', human_only = 0, verification = '', verification_command = '', provider = '', model = '', merge_status = '', merge_commit = '', merge_error = ''
WHERE id = ? AND status = ?`, JobRunning, started.Format(time.RFC3339Nano), job.ID, JobQueued)
	if err != nil {
		return Job{}, false, err
	}
	affected, err := result.RowsAffected()
	if err != nil || affected != 1 {
		return Job{}, false, err
	}
	if _, err := appendEventTx(ctx, transaction, job.ID, "status", JobRunning); err != nil {
		return Job{}, false, err
	}
	if err := transaction.Commit(); err != nil {
		return Job{}, false, err
	}
	job.Status = JobRunning
	job.StartedAt = &started
	job.HumanOnly = false
	job.Verification, job.VerificationCommand, job.Provider, job.Model = "", "", "", ""
	job.MergeStatus, job.MergeCommit, job.MergeError = "", "", ""
	return job, true, nil
}

// SetJobWorktree records the isolated Git worktree assigned to a job.
func (s *Store) SetJobWorktree(ctx context.Context, id, wtRoot, wtPath, wtBranch string) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET worktree_root = ?, worktree_path = ?, worktree_branch = ? WHERE id = ?`,
		wtRoot, wtPath, wtBranch, id)
	return err
}

// SetJobMergeState records the merge queue state for a worktree job.
func (s *Store) SetJobMergeState(ctx context.Context, id, status, commit, errText string) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET merge_status = ?, merge_commit = ?, merge_error = ? WHERE id = ?`,
		status, commit, errText, id)
	return err
}

// SetJobFollowUp stores a follow-up message on a running job (such as a merge
// conflict or post-rebase test failure prompt) so any harness resumes its
// session with that message.
func (s *Store) SetJobFollowUp(ctx context.Context, id, followUpID, message string) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET input_tool_call_id = ?, input_response = ? WHERE id = ?`,
		followUpID, message, id)
	return err
}

// HasNonWorktreeRunningJob reports whether any running non-worktree job holds
// an overlapping workspace directory with repoRoot.
func (s *Store) HasNonWorktreeRunningJob(ctx context.Context, repoRoot string) (bool, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT workspace_root FROM jobs WHERE status = ? AND use_worktree = 0", JobRunning)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var root string
		if err := rows.Scan(&root); err != nil {
			return false, err
		}
		if workspacepath.ContainsPath(root, repoRoot) || workspacepath.ContainsPath(repoRoot, root) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *Store) FinishJob(ctx context.Context, id, status, resultText, errorText string) error {
	if status != JobCompleted && status != JobFailed &&
		status != JobCancelled && status != JobInterrupted {
		return fmt.Errorf("invalid terminal job status %q", status)
	}
	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer transaction.Rollback()
	var currentStatus string
	var cancelRequested int
	var archived sql.NullString
	err = transaction.QueryRowContext(ctx,
		"SELECT status, cancel_requested, archived_at FROM jobs WHERE id = ?", id,
	).Scan(&currentStatus, &cancelRequested, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("job %q not found", id)
	}
	if err != nil {
		return err
	}
	if archived.Valid {
		return fmt.Errorf("job %q is archived", id)
	}
	if currentStatus != JobRunning {
		if currentStatus == JobCompleted || currentStatus == JobFailed ||
			currentStatus == JobCancelled || currentStatus == JobInterrupted {
			return fmt.Errorf("job %q already finished with status %q", id, currentStatus)
		}
		return fmt.Errorf("job %q cannot be finished from status %q", id, currentStatus)
	}
	// A concurrent cancel must win over a normal completion. If the user
	// asked for cancellation while the worker was finishing, coerce to
	// cancelled instead of last-write-wins overwriting the request.
	if cancelRequested != 0 && status != JobCancelled {
		status = JobCancelled
		resultText = ""
		if strings.TrimSpace(errorText) == "" {
			errorText = "job was cancelled"
		}
	}
	finished := nowText()
	result, err := transaction.ExecContext(ctx, `
UPDATE jobs SET status = ?, result = ?, error = ?, finished_at = ? WHERE id = ? AND status = ?`,
		status, resultText, errorText, finished, id, JobRunning)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return fmt.Errorf("job %q is no longer running", id)
	}
	if _, err := appendEventTx(ctx, transaction, id, "status", status); err != nil {
		return err
	}
	return transaction.Commit()
}

func (s *Store) RequestCancel(ctx context.Context, id string) (Job, error) {
	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer transaction.Rollback()
	job, err := scanJob(transaction.QueryRowContext(ctx,
		"SELECT "+jobColumns+" FROM jobs WHERE id = ?", id))
	if isNotFound(err) {
		return Job{}, fmt.Errorf("job %q not found", id)
	}
	if err != nil {
		return Job{}, err
	}
	if err := rejectArchivedJob(job); err != nil {
		return Job{}, err
	}
	if job.Terminal() && job.Status != JobPending {
		return job, nil
	}

	if job.Status == JobPending {
		finished := time.Now().UTC()
		result, err := transaction.ExecContext(ctx, `
UPDATE jobs SET status = ?, finished_at = ? WHERE id = ? AND status = ?`,
			JobCancelled, finished.Format(time.RFC3339Nano), id, JobPending)
		if err != nil {
			return Job{}, err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return Job{}, err
		}
		if affected != 1 {
			return Job{}, fmt.Errorf("job %q was not cancelled", id)
		}
		job.Status = JobCancelled
		job.FinishedAt = &finished
		if _, err := appendEventTx(ctx, transaction, id, "status", JobCancelled); err != nil {
			return Job{}, err
		}
		return job, transaction.Commit()
	}

	if job.Status == JobQueued || job.Status == JobWaitingInput {
		finished := time.Now().UTC()
		_, err = transaction.ExecContext(ctx, `
UPDATE jobs SET status = ?, cancel_requested = 1, finished_at = ?,
input_question = '', human_only = 0, input_tool_call_id = '', input_response = '' WHERE id = ?`,
			JobCancelled, finished.Format(time.RFC3339Nano), id)
		job.Status = JobCancelled
		job.FinishedAt = &finished
		job.Question = ""
		job.HumanOnly = false
		job.InputToolCallID = ""
		job.InputResponse = ""
		if err == nil {
			_, err = appendEventTx(ctx, transaction, id, "status", JobCancelled)
		}
	} else {
		_, err = transaction.ExecContext(ctx,
			"UPDATE jobs SET cancel_requested = 1 WHERE id = ?", id)
		job.CancelRequested = true
		if err == nil {
			_, err = appendEventTx(ctx, transaction, id, "status", "cancelling")
		}
	}
	if err != nil {
		return Job{}, err
	}
	return job, transaction.Commit()
}

func (s *Store) RetryJob(ctx context.Context, id string) (Job, int64, error) {
	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, 0, err
	}
	defer transaction.Rollback()

	job, err := scanJob(transaction.QueryRowContext(ctx,
		"SELECT "+jobColumns+" FROM jobs WHERE id = ?", id))
	if isNotFound(err) {
		return Job{}, 0, fmt.Errorf("job %q not found", id)
	}
	if err != nil {
		return Job{}, 0, err
	}
	if err := rejectArchivedJob(job); err != nil {
		return Job{}, 0, err
	}
	if job.Status != JobCompleted && job.Status != JobFailed && job.Status != JobInterrupted &&
		job.Status != JobCancelled {
		return Job{}, 0, fmt.Errorf("job %q cannot be retried from status %q", id, job.Status)
	}

	result, err := transaction.ExecContext(ctx, `
UPDATE jobs SET status = ?, error = '', result = '', cancel_requested = 0, human_only = 0,
started_at = NULL, finished_at = NULL,
input_response = CASE WHEN input_tool_call_id LIKE ? THEN '' ELSE input_response END,
input_tool_call_id = CASE WHEN input_tool_call_id LIKE ? THEN '' ELSE input_tool_call_id END
WHERE id = ? AND archived_at IS NULL AND status IN (?, ?, ?, ?)`,
		JobQueued, FollowUpIDPrefix+"%", FollowUpIDPrefix+"%", id,
		JobCompleted, JobFailed, JobInterrupted, JobCancelled)
	if err != nil {
		return Job{}, 0, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return Job{}, 0, err
	}
	if affected != 1 {
		return Job{}, 0, fmt.Errorf("job %q can no longer be retried", id)
	}
	retrySequence, err := appendEventTx(ctx, transaction, id, "status", JobQueued)
	if err != nil {
		return Job{}, 0, err
	}
	if err := transaction.Commit(); err != nil {
		return Job{}, 0, err
	}
	job.Status = JobQueued
	job.Error = ""
	job.Result = ""
	job.CancelRequested = false
	job.HumanOnly = false
	job.StartedAt = nil
	job.FinishedAt = nil
	if strings.HasPrefix(job.InputToolCallID, FollowUpIDPrefix) {
		job.InputToolCallID = ""
		job.InputResponse = ""
	}
	return job, retrySequence, nil
}

func (s *Store) PauseForInput(ctx context.Context, id, toolCallID, question string) error {
	return s.pauseForInput(ctx, id, toolCallID, question, false)
}

// PauseForHumanInput pauses a running job for a security approval or other
// prompt that must be answered by a human rather than an autonomous orchestrator.
func (s *Store) PauseForHumanInput(ctx context.Context, id, toolCallID, question string) error {
	return s.pauseForInput(ctx, id, toolCallID, question, true)
}

func (s *Store) pauseForInput(ctx context.Context, id, toolCallID, question string, humanOnly bool) error {
	toolCallID = strings.TrimSpace(toolCallID)
	question = strings.TrimSpace(question)
	if toolCallID == "" {
		return errors.New("user input request is missing a tool call ID")
	}
	if question == "" {
		return errors.New("user input question cannot be empty")
	}
	if len(question) > 16<<10 {
		return errors.New("user input question is too long")
	}

	humanOnlyFlag := 0
	if humanOnly {
		humanOnlyFlag = 1
	}

	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer transaction.Rollback()
	result, err := transaction.ExecContext(ctx, `
UPDATE jobs SET status = ?, input_question = ?, human_only = ?, input_tool_call_id = ?,
input_response = '', error = '', result = '', cancel_requested = 0,
finished_at = NULL WHERE id = ? AND status = ?`,
		JobWaitingInput, question, humanOnlyFlag, toolCallID, id, JobRunning)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return fmt.Errorf("job %q is not running and cannot request input", id)
	}
	if _, err := appendEventTx(ctx, transaction, id, "input_required", question); err != nil {
		return err
	}
	if _, err := appendEventTx(ctx, transaction, id, "status", JobWaitingInput); err != nil {
		return err
	}
	return transaction.Commit()
}

func (s *Store) RespondToJob(ctx context.Context, id, response string) (Job, int64, error) {
	return s.respondToJob(ctx, id, response, "", "")
}

// RespondToAutonomousJob answers only the question the orchestrator saw in its
// own session. A user answer or a new question makes an older decision stale.
func (s *Store) RespondToAutonomousJob(ctx context.Context, sessionID, id, inputToolCallID, response string) (Job, int64, error) {
	if sessionID == "" || inputToolCallID == "" {
		return Job{}, 0, errors.New("an orchestrator response requires a session and input request ID")
	}
	return s.respondToJob(ctx, id, response, sessionID, inputToolCallID)
}

func (s *Store) respondToJob(ctx context.Context, id, response, sessionID, inputToolCallID string) (Job, int64, error) {
	response = strings.TrimSpace(response)
	if response == "" {
		return Job{}, 0, errors.New("response cannot be empty")
	}
	if len(response) > 1<<20 {
		return Job{}, 0, errors.New("response is too long")
	}

	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, 0, err
	}
	defer transaction.Rollback()
	job, err := scanJob(transaction.QueryRowContext(ctx,
		"SELECT "+jobColumns+" FROM jobs WHERE id = ?", id))
	if isNotFound(err) {
		return Job{}, 0, fmt.Errorf("job %q not found", id)
	}
	if err != nil {
		return Job{}, 0, err
	}
	if err := rejectArchivedJob(job); err != nil {
		return Job{}, 0, err
	}
	if sessionID != "" {
		var sessionStatus string
		if err := transaction.QueryRowContext(ctx, `
SELECT session.status FROM autonomous_sessions AS session
JOIN autonomous_jobs AS linked ON linked.session_id = session.id
WHERE session.id = ? AND linked.job_id = ?`, sessionID, id).Scan(&sessionStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Job{}, 0, fmt.Errorf("job %q does not belong to this autonomous session", id)
			}
			return Job{}, 0, err
		}
		if autonomousStatusTerminal(sessionStatus) {
			return Job{}, 0, fmt.Errorf("autonomous session %q is already %s", sessionID, sessionStatus)
		}
		if job.HumanOnly {
			return Job{}, 0, fmt.Errorf("job %q requires human approval and cannot be answered by the orchestrator", id)
		}
		if job.Status != JobWaitingInput || job.InputToolCallID != inputToolCallID {
			return Job{}, 0, fmt.Errorf("job %q is no longer waiting for that question", id)
		}
	}
	switch job.Status {
	case JobCompleted, JobFailed, JobInterrupted, JobCancelled:
		return followUpJob(ctx, transaction, job, response)
	case JobWaitingInput:
	case JobPending:
		return Job{}, 0, fmt.Errorf("job %q has not run yet; start it with pearl run", id)
	default:
		return Job{}, 0, fmt.Errorf(
			"job %q is %s; respond once it pauses for an answer or finishes", id, job.Status,
		)
	}
	if job.InputToolCallID == "" {
		return Job{}, 0, fmt.Errorf("job %q has no pending input request", id)
	}

	result, err := transaction.ExecContext(ctx, `
UPDATE jobs SET status = ?, input_question = '', human_only = 0, input_response = ?,
cancel_requested = 0, started_at = NULL, finished_at = NULL
WHERE id = ? AND status = ? AND archived_at IS NULL`, JobQueued, response, id, JobWaitingInput)
	if err != nil {
		return Job{}, 0, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return Job{}, 0, err
	}
	if affected != 1 {
		return Job{}, 0, fmt.Errorf("job %q is no longer waiting for input", id)
	}
	if _, err := appendEventTx(ctx, transaction, id, "user_input", response); err != nil {
		return Job{}, 0, err
	}
	if sessionID != "" {
		if _, err := appendEventTx(ctx, transaction, id, "orchestrator_response", response); err != nil {
			return Job{}, 0, err
		}
	}
	sequence, err := appendEventTx(ctx, transaction, id, "status", JobQueued)
	if err != nil {
		return Job{}, 0, err
	}
	if err := transaction.Commit(); err != nil {
		return Job{}, 0, err
	}
	job.Status = JobQueued
	job.Question = ""
	job.HumanOnly = false
	job.InputResponse = response
	job.CancelRequested = false
	job.StartedAt = nil
	job.FinishedAt = nil
	return job, sequence, nil
}

// FollowUpIDPrefix marks an input ID that holds a follow-up message for a
// finished job rather than the answer to a question.
const FollowUpIDPrefix = "followup-"

// followUpJob queues a finished job to continue its conversation with message.
func followUpJob(ctx context.Context, transaction *sql.Tx, job Job, message string) (Job, int64, error) {
	followUpID := fmt.Sprintf("%s%d", FollowUpIDPrefix, time.Now().UnixNano())
	result, err := transaction.ExecContext(ctx, `
UPDATE jobs SET status = ?, input_question = '', input_tool_call_id = ?,
input_response = ?, result = '', error = '', cancel_requested = 0,
started_at = NULL, finished_at = NULL
WHERE id = ? AND status = ? AND archived_at IS NULL`,
		JobQueued, followUpID, message, job.ID, job.Status)
	if err != nil {
		return Job{}, 0, err
	}
	if affected, err := result.RowsAffected(); err != nil || affected != 1 {
		if err == nil {
			err = fmt.Errorf("job %q changed before the follow-up was saved", job.ID)
		}
		return Job{}, 0, err
	}
	if _, err := appendEventTx(ctx, transaction, job.ID, "user_input", message); err != nil {
		return Job{}, 0, err
	}
	sequence, err := appendEventTx(ctx, transaction, job.ID, "status", JobQueued)
	if err != nil {
		return Job{}, 0, err
	}
	if err := transaction.Commit(); err != nil {
		return Job{}, 0, err
	}
	job.Status = JobQueued
	job.Question, job.Result, job.Error = "", "", ""
	job.InputToolCallID, job.InputResponse = followUpID, message
	job.CancelRequested = false
	job.StartedAt, job.FinishedAt = nil, nil
	return job, sequence, nil
}

// ConsumeFollowUp clears a follow-up once the agent has recorded it, so a later
// retry does not send it again.
func (s *Store) ConsumeFollowUp(ctx context.Context, jobID, followUpID string) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET input_tool_call_id = '', input_response = ''
WHERE id = ? AND input_tool_call_id = ?`, jobID, followUpID)
	return err
}

func (s *Store) LoadUserInputResponse(
	ctx context.Context,
	jobID, toolCallID string,
) (string, bool, error) {
	var storedToolCallID, response string
	err := s.db.QueryRowContext(ctx, `
SELECT input_tool_call_id, input_response FROM jobs WHERE id = ?`, jobID).Scan(
		&storedToolCallID, &response,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, fmt.Errorf("job %q not found", jobID)
	}
	if err != nil {
		return "", false, err
	}
	if storedToolCallID != toolCallID || response == "" {
		return "", false, nil
	}
	return response, true, nil
}

func (s *Store) RecoverRunningJobs(ctx context.Context) (int64, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT id FROM jobs WHERE archived_at IS NULL AND status = ?", JobRunning,
	)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}

	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer transaction.Rollback()
	finished := nowText()
	for _, id := range ids {
		if _, err := transaction.ExecContext(ctx, `
UPDATE jobs SET status = ?, error = ?, finished_at = ? WHERE id = ? AND status = ?`,
			JobInterrupted, "Pearl stopped while this job was running", finished, id, JobRunning); err != nil {
			return 0, err
		}
		if _, err := appendEventTx(ctx, transaction, id, "status", JobInterrupted); err != nil {
			return 0, err
		}
	}
	return int64(len(ids)), transaction.Commit()
}

func rejectArchivedJob(job Job) error {
	if job.ArchivedAt != nil {
		return fmt.Errorf("job %q is archived", job.ID)
	}
	return nil
}

func appendEventTx(ctx context.Context, transaction *sql.Tx, jobID, eventType, data string) (int64, error) {
	result, err := transaction.ExecContext(ctx, `
INSERT INTO events(job_id, type, data, created_at) VALUES (?, ?, ?, ?)`,
		jobID, eventType, data, nowText())
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func (s *Store) AppendEvent(ctx context.Context, jobID, eventType, data string) (int64, error) {
	if eventType == "verification" || eventType == "run_config" || eventType == "model" {
		transaction, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return 0, err
		}
		defer transaction.Rollback()
		switch eventType {
		case "verification":
			var check verification.Check
			if err := json.Unmarshal([]byte(data), &check); err != nil {
				return 0, err
			}
			if check.Status != "not_run" && check.Status != "running" && check.Status != "passed" && check.Status != "failed" {
				return 0, errors.New("invalid verification status")
			}
			_, err = transaction.ExecContext(ctx, "UPDATE jobs SET verification = ?, verification_command = ? WHERE id = ?", check.Status, check.Command, jobID)
		case "run_config":
			var config struct {
				Provider string `json:"provider"`
				Model    string `json:"model"`
			}
			if err := json.Unmarshal([]byte(data), &config); err != nil {
				return 0, err
			}
			_, err = transaction.ExecContext(ctx, "UPDATE jobs SET provider = ?, model = ? WHERE id = ?", config.Provider, config.Model, jobID)
		case "model":
			_, err = transaction.ExecContext(ctx, "UPDATE jobs SET model = ? WHERE id = ?", data, jobID)
		}
		if err != nil {
			return 0, err
		}
		sequence, err := appendEventTx(ctx, transaction, jobID, eventType, data)
		if err != nil {
			return 0, err
		}
		return sequence, transaction.Commit()
	}
	result, err := s.db.ExecContext(ctx, `
INSERT INTO events(job_id, type, data, created_at) VALUES (?, ?, ?, ?)`,
		jobID, eventType, data, nowText())
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func (s *Store) EventsAfter(ctx context.Context, jobID string, sequence int64, limit int) ([]Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT sequence, job_id, type, data, created_at FROM events
WHERE job_id = ? AND sequence > ? ORDER BY sequence LIMIT ?`, jobID, sequence, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []Event
	for rows.Next() {
		var event Event
		var created string
		if err := rows.Scan(&event.Sequence, &event.JobID, &event.Type, &event.Data, &created); err != nil {
			return nil, err
		}
		event.CreatedAt, err = parseTime(created)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

func (s *Store) StatusTransitions(ctx context.Context, jobID string) ([]Event, error) {
	return s.EventsOfType(ctx, jobID, "status")
}

func (s *Store) EventsOfType(ctx context.Context, jobID, eventType string) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT sequence, job_id, type, data, created_at FROM events
WHERE job_id = ? AND type = ? ORDER BY sequence LIMIT ?`, jobID, eventType, maxEventsOfType)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []Event
	for rows.Next() {
		var event Event
		var created string
		if err := rows.Scan(&event.Sequence, &event.JobID, &event.Type, &event.Data, &created); err != nil {
			return nil, err
		}
		event.CreatedAt, err = parseTime(created)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

func (s *Store) LoadTranscriptText(ctx context.Context, jobID string) (string, error) {
	var transcript string
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(CAST(transcript AS TEXT), '') FROM jobs WHERE id = ?", jobID).Scan(&transcript)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("job %q not found", jobID)
	}
	return transcript, err
}

func (s *Store) LoadTranscript(ctx context.Context, jobID string) ([]byte, error) {
	var transcript []byte
	err := s.db.QueryRowContext(ctx, "SELECT transcript FROM jobs WHERE id = ?", jobID).Scan(&transcript)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("job %q not found", jobID)
	}
	return transcript, err
}

func (s *Store) SaveTranscript(ctx context.Context, jobID string, transcript []byte) error {
	_, err := s.db.ExecContext(ctx, "UPDATE jobs SET transcript = ? WHERE id = ?", transcript, jobID)
	return err
}

// LoadAgentContext returns the compactable model context for a job. A nil
// value means the full transcript should be used, including for jobs created
// before agent context checkpoints were introduced.
func (s *Store) LoadAgentContext(ctx context.Context, jobID string) ([]byte, error) {
	var agentContext []byte
	err := s.db.QueryRowContext(ctx, "SELECT agent_context FROM jobs WHERE id = ?", jobID).Scan(&agentContext)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("job %q not found", jobID)
	}
	return agentContext, err
}

// SaveAgentCheckpoint updates the complete audit transcript and the model's
// compactable context atomically so a restart cannot observe mismatched state.
func (s *Store) SaveAgentCheckpoint(
	ctx context.Context,
	jobID string,
	transcript, agentContext []byte,
) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs SET transcript = ?, agent_context = ? WHERE id = ?`,
		transcript, agentContext, jobID)
	return err
}

func (s *Store) LoadToolResult(ctx context.Context, jobID, toolCallID string) ([]byte, bool, error) {
	var result string
	err := s.db.QueryRowContext(ctx, `
SELECT result FROM tool_executions WHERE job_id = ? AND tool_call_id = ?`,
		jobID, toolCallID).Scan(&result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return []byte(result), err == nil, err
}

func (s *Store) SaveToolResult(
	ctx context.Context,
	jobID, toolCallID, toolName, arguments string,
	result []byte,
) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO tool_executions(job_id, tool_call_id, tool_name, arguments, result, created_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(job_id, tool_call_id) DO NOTHING`,
		jobID, toolCallID, toolName, arguments, string(result), nowText())
	return err
}

func (s *Store) ListToolExecutions(ctx context.Context, jobID string) ([]ToolExecution, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT job_id, tool_call_id, tool_name, arguments, result, created_at
FROM tool_executions
WHERE job_id = ?
ORDER BY created_at, rowid
LIMIT ?`, jobID, maxToolExecutions)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var executions []ToolExecution
	for rows.Next() {
		var execution ToolExecution
		var created string
		if err := rows.Scan(
			&execution.JobID,
			&execution.ToolCallID,
			&execution.ToolName,
			&execution.Arguments,
			&execution.Result,
			&created,
		); err != nil {
			return nil, err
		}
		execution.CreatedAt, err = parseTime(created)
		if err != nil {
			return nil, err
		}
		executions = append(executions, execution)
	}
	return executions, rows.Err()
}
