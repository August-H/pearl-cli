package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/August-H/pearl-cli/internal/resource"
	"github.com/August-H/pearl-cli/internal/verification"
	"github.com/August-H/pearl-cli/internal/workspacepath"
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
	var hasLegacyBlob int
	err = transaction.QueryRowContext(
		ctx, "SELECT status, archived_at, (transcript IS NOT NULL OR agent_context IS NOT NULL) FROM jobs WHERE id = ?", id,
	).Scan(&status, &archived, &hasLegacyBlob)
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

	// Archived jobs can never resume, so drop compactable agent_context while
	// keeping the full audit transcript, events, tool executions, and diffs.
	reclaimed := false
	if hasLegacyBlob != 0 {
		var legacyTranscript []byte
		if err := transaction.QueryRowContext(ctx, "SELECT transcript FROM jobs WHERE id = ?", id).Scan(&legacyTranscript); err != nil {
			return err
		}
		if len(legacyTranscript) > 0 {
			if _, err := transaction.ExecContext(ctx, `
INSERT INTO job_payloads(job_id, transcript, agent_context) VALUES (?, ?, NULL)
ON CONFLICT(job_id) DO UPDATE SET
    transcript = COALESCE(job_payloads.transcript, excluded.transcript),
    agent_context = NULL`, id, compressBlob(legacyTranscript)); err != nil {
				return err
			}
		}
		reclaimed = true
	}
	result, err := transaction.ExecContext(ctx,
		"UPDATE jobs SET archived_at = ?, transcript = NULL, agent_context = NULL WHERE id = ? AND archived_at IS NULL",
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
	payloadRes, err := transaction.ExecContext(ctx,
		"UPDATE job_payloads SET agent_context = NULL WHERE job_id = ? AND agent_context IS NOT NULL", id,
	)
	if err != nil {
		return err
	}
	if n, err := payloadRes.RowsAffected(); err == nil && n > 0 {
		reclaimed = true
	}
	if _, err := appendEventTx(ctx, transaction, id, "archived", archivedAt); err != nil {
		return err
	}
	if err := transaction.Commit(); err != nil {
		return err
	}
	if reclaimed {
		_, _ = s.db.ExecContext(ctx, "PRAGMA incremental_vacuum(256)")
	}
	return nil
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
	st, err := s.prepared(ctx, stmtGetJob)
	if err != nil {
		return Job{}, err
	}
	job, err := scanPackedJobRow(st.QueryRowContext(context.Background(), id))
	if isNotFound(err) {
		return Job{}, fmt.Errorf("job %q not found", id)
	}
	return job, err
}

func (s *Store) JobStatus(ctx context.Context, id string) (string, error) {
	st, err := s.prepared(ctx, stmtJobStatus)
	if err != nil {
		return "", err
	}
	var status string
	err = st.QueryRowContext(context.Background(), id).Scan(&status)
	if isNotFound(err) {
		return "", fmt.Errorf("job %q not found", id)
	}
	return status, err
}

func (s *Store) ListJobs(ctx context.Context, limit int) ([]Job, error) {
	return s.ListJobsPage(ctx, limit, 0)
}

func (s *Store) ListJobsPage(ctx context.Context, limit, offset int) ([]Job, error) {
	return s.listJobsPage(ctx, limit, offset, stmtListJobsPage, false)
}

func (s *Store) ListJobSummaries(ctx context.Context, limit, offset int) ([]Job, error) {
	return s.listJobsPage(ctx, limit, offset, stmtListJobSummaries, true)
}

func (s *Store) listJobsPage(ctx context.Context, limit, offset int, id stmtID, summary bool) ([]Job, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	st, err := s.prepared(ctx, id)
	if err != nil {
		return nil, err
	}
	var packed string
	if err := st.QueryRowContext(context.Background(), limit, offset).Scan(&packed); err != nil {
		return nil, err
	}
	return unpackJobs(packed, min(limit, 64), summary)
}

const (
	maxActiveJobs     = 500
	maxEventsOfType   = 2000
	maxToolExecutions = 2000
)

func (s *Store) ListArchivedJobs(ctx context.Context, limit int) ([]Job, error) {
	return s.listArchivedJobs(ctx, limit, stmtListArchivedJobs, false)
}

func (s *Store) ListArchivedJobSummaries(ctx context.Context, limit int) ([]Job, error) {
	return s.listArchivedJobs(ctx, limit, stmtListArchivedJobSummaries, true)
}

func (s *Store) listArchivedJobs(ctx context.Context, limit int, id stmtID, summary bool) ([]Job, error) {
	if limit <= 0 {
		limit = 50
	} else if limit > 500 {
		limit = 500
	}
	st, err := s.prepared(ctx, id)
	if err != nil {
		return nil, err
	}
	var packed string
	if err := st.QueryRowContext(context.Background(), limit).Scan(&packed); err != nil {
		return nil, err
	}
	return unpackJobs(packed, min(limit, 64), summary)
}

func (s *Store) ListActiveJobs(ctx context.Context) ([]Job, error) {
	st, err := s.prepared(ctx, stmtListActiveJobs)
	if err != nil {
		return nil, err
	}
	var packed string
	if err := st.QueryRowContext(context.Background(), maxActiveJobs, maxActiveJobs, maxActiveJobs, maxActiveJobs).Scan(&packed); err != nil {
		return nil, err
	}
	return unpackJobs(packed, 64, false)
}

func (s *Store) CountJobs(ctx context.Context, status string) (int, error) {
	st, err := s.prepared(ctx, stmtCountJobs)
	if err != nil {
		return 0, err
	}
	var count int
	err = st.QueryRowContext(context.Background(), status).Scan(&count)
	return count, err
}

// ClaimNextJob starts the oldest queued job that has a slot free.
// Ordinary jobs run one at a time. A session's subagents run side by side,
// up to its Max Subagents, and don't wait for ordinary jobs.
func (s *Store) ClaimNextJob(ctx context.Context) (Job, bool, error) {
	if err := ctx.Err(); err != nil {
		return Job{}, false, err
	}
	stateSt, err := s.prepared(ctx, stmtClaimState)
	if err != nil {
		return Job{}, false, err
	}
	updateSt, err := s.prepared(ctx, stmtClaimUpdateJob)
	if err != nil {
		return Job{}, false, err
	}
	eventSt, err := s.prepared(ctx, stmtAppendEvent)
	if err != nil {
		return Job{}, false, err
	}

	bg := context.Background()
	transaction, err := s.db.BeginTx(bg, nil)
	if err != nil {
		return Job{}, false, err
	}
	defer transaction.Rollback()

	// Single query fetches daemon limits, daemon usage, packed running jobs,
	// and packed queued candidates with session slot & budget eligibility.
	txStateSt := transaction.StmtContext(bg, stateSt.stmt)
	defer txStateSt.Close()
	var maxConcurrency int
	var maxTokens, usedTokens int64
	var maxCostUSD, usedCostUSD float64
	var runningPacked, candidatesPacked string
	if err := txStateSt.QueryRowContext(bg).Scan(&maxConcurrency, &maxTokens, &maxCostUSD, &usedTokens, &usedCostUSD, &runningPacked, &candidatesPacked); err != nil {
		return Job{}, false, err
	}
	if maxTokens > 0 || maxCostUSD > 0 {
		if err := budgetError(resource.Usage{Tokens: usedTokens, CostUSD: usedCostUSD}, maxTokens, maxCostUSD, "daemon"); err != nil {
			if errors.Is(err, resource.ErrBudgetExceeded) {
				return Job{}, false, nil
			}
			return Job{}, false, err
		}
	}
	if candidatesPacked == "" {
		return Job{}, false, nil
	}

	var runningCount int
	var ordinaryRunning bool
	var occupiedRaw []string
	var occupiedCanon []string
	var sessionRunning map[string]int
	for pos := 0; pos < len(runningPacked); {
		root, err := readPackedField(runningPacked, &pos)
		if err != nil {
			return Job{}, false, err
		}
		flags, err := readPackedFlags(runningPacked, &pos, 1)
		if err != nil {
			return Job{}, false, err
		}
		sessionID, err := readPackedField(runningPacked, &pos)
		if err != nil {
			return Job{}, false, err
		}
		runningCount++
		if flags[0] == '0' {
			occupiedRaw = append(occupiedRaw, root)
		}
		if sessionID == "" {
			ordinaryRunning = true
		} else {
			if sessionRunning == nil {
				sessionRunning = make(map[string]int, 4)
			}
			sessionRunning[sessionID]++
		}
	}
	if runningCount >= maxConcurrency {
		return Job{}, false, nil
	}

	var winnerID string
	var canonCache map[string]string
	for pos := 0; pos < len(candidatesPacked); {
		id, err := readPackedField(candidatesPacked, &pos)
		if err != nil {
			return Job{}, false, err
		}
		root, err := readPackedField(candidatesPacked, &pos)
		if err != nil {
			return Job{}, false, err
		}
		wtFlags, err := readPackedFlags(candidatesPacked, &pos, 1)
		if err != nil {
			return Job{}, false, err
		}
		sessionID, err := readPackedField(candidatesPacked, &pos)
		if err != nil {
			return Job{}, false, err
		}
		maxSubagents, err := readPackedInt(candidatesPacked, &pos)
		if err != nil {
			return Job{}, false, err
		}
		budgetExceeded, err := readPackedFlags(candidatesPacked, &pos, 1)
		if err != nil {
			return Job{}, false, err
		}
		if sessionID == "" {
			if ordinaryRunning {
				continue
			}
		} else {
			if budgetExceeded[0] != '0' || sessionRunning[sessionID] >= int(maxSubagents) {
				continue
			}
		}
		if wtFlags[0] == '0' && len(occupiedRaw) > 0 {
			if occupiedCanon == nil {
				occupiedCanon = make([]string, len(occupiedRaw))
				for i, r := range occupiedRaw {
					occupiedCanon[i] = normalizeCanonicalForOverlap(workspacepath.CanonicalPath(r))
				}
			}
			candCanon, ok := canonCache[root]
			if !ok {
				candCanon = normalizeCanonicalForOverlap(workspacepath.CanonicalPath(root))
				if canonCache == nil {
					canonCache = make(map[string]string, 4)
				}
				canonCache[root] = candCanon
			}
			if isCanonicalWorkspaceOccupied(occupiedCanon, candCanon) {
				continue
			}
		}
		winnerID = id
		break
	}

	if winnerID == "" {
		return Job{}, false, nil
	}

	started := time.Now().UTC()
	startedStr := started.Format(time.RFC3339Nano)
	txUpdateSt := transaction.StmtContext(bg, updateSt.stmt)
	defer txUpdateSt.Close()
	var jobPacked string
	err = txUpdateSt.QueryRowContext(bg, JobRunning, startedStr, winnerID, JobQueued).Scan(&jobPacked)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, false, nil
	}
	if err != nil {
		return Job{}, false, err
	}
	job, err := unpackSingleJob(jobPacked)
	if err != nil {
		return Job{}, false, err
	}
	txEventSt := transaction.StmtContext(bg, eventSt.stmt)
	defer txEventSt.Close()
	if _, err := txEventSt.ExecContext(bg, job.ID, "status", JobRunning, nowText()); err != nil {
		return Job{}, false, err
	}
	if err := transaction.Commit(); err != nil {
		return Job{}, false, err
	}
	job.StartedAt = &started
	return job, true, nil
}

func normalizeCanonicalForOverlap(path string) string {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

func containsCanonicalPath(root, target string) bool {
	if root == target {
		return true
	}
	if len(target) <= len(root) || !strings.HasPrefix(target, root) {
		return false
	}
	if len(root) > 0 && root[len(root)-1] == filepath.Separator {
		return true
	}
	return target[len(root)] == filepath.Separator
}

func isCanonicalWorkspaceOccupied(occupied []string, candidate string) bool {
	for _, root := range occupied {
		if containsCanonicalPath(root, candidate) || containsCanonicalPath(candidate, root) {
			return true
		}
	}
	return false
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
	job, err := scanPackedJobRow(transaction.QueryRowContext(ctx,
		"SELECT "+jobFullPackExpr+" FROM jobs WHERE id = ?", id))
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

	job, err := scanPackedJobRow(transaction.QueryRowContext(ctx,
		"SELECT "+jobFullPackExpr+" FROM jobs WHERE id = ?", id))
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
	job, err := scanPackedJobRow(transaction.QueryRowContext(ctx,
		"SELECT "+jobFullPackExpr+" FROM jobs WHERE id = ?", id))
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
		jobID, eventType, compressTextForSQL(data, minCompressTextBytes), nowText())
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
			switch check.Status {
			case "not_run", "running", "passed", "failed", "unavailable", "skipped":
			default:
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
	st, err := s.prepared(ctx, stmtAppendEvent)
	if err != nil {
		return 0, err
	}
	var result sql.Result
	if len(data) < minCompressTextBytes {
		result, err = st.ExecContext(context.Background(), jobID, eventType, data, nowText())
	} else {
		result, err = st.ExecContext(context.Background(), jobID, eventType, compressTextForSQL(data, minCompressTextBytes), nowText())
	}
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

// EventsAfter reads a page of at most limit events. Continue from the last
// sequence until the page is empty, since large payloads end a page early.
func (s *Store) EventsAfter(ctx context.Context, jobID string, sequence int64, limit int) ([]Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	st, err := s.prepared(ctx, stmtEventsAfter)
	if err != nil {
		return nil, err
	}
	var count int
	var packed sql.NullString
	if err := st.QueryRowContext(context.Background(), jobID, sequence, limit).Scan(&count, &packed); err != nil {
		return nil, err
	}
	if count == 0 || packed.Valid {
		return unpackEvents(packed.String, jobID, "", count)
	}
	// Decode one row at a time. A small compressed BLOB can expand to MiBs,
	// so bound the decoded data, always including at least one whole event.
	st, err = s.prepared(ctx, stmtEventRowsAfter)
	if err != nil {
		return nil, err
	}
	rows, err := st.QueryContext(context.Background(), jobID, sequence, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []Event
	var event Event
	var data compressedString
	var created string
	remaining := 256 << 10
	for rows.Next() {
		if err := rows.Scan(&event.Sequence, &event.Type, &data, &created); err != nil {
			return nil, err
		}
		event.CreatedAt, err = parseTimeFast(created)
		if err != nil {
			return nil, err
		}
		event.JobID, event.Data = jobID, string(data)
		events = append(events, event)
		remaining -= len(data)
		if remaining <= 0 {
			break
		}
	}
	return events, rows.Err()
}

func (s *Store) StatusTransitions(ctx context.Context, jobID string) ([]Event, error) {
	return s.EventsOfType(ctx, jobID, "status")
}

func (s *Store) EventsOfType(ctx context.Context, jobID, eventType string) ([]Event, error) {
	id := stmtEventsOfTypeSparse
	if eventType == "answer" || eventType == "reasoning" || eventType == "tool" {
		id = stmtEventsOfTypeAll
	}
	st, err := s.prepared(ctx, id)
	if err != nil {
		return nil, err
	}
	var packed string
	if err := st.QueryRowContext(context.Background(), jobID, eventType, maxEventsOfType).Scan(&packed); err != nil {
		return nil, err
	}
	return unpackEvents(packed, jobID, eventType, 16)
}

func (s *Store) LoadTranscriptText(ctx context.Context, jobID string) (string, error) {
	st, err := s.prepared(ctx, stmtLoadTranscript)
	if err != nil {
		return "", err
	}
	var transcript compressedString
	err = st.QueryRowContext(context.Background(), jobID).Scan(&transcript)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("job %q not found", jobID)
	}
	return string(transcript), err
}

func (s *Store) LoadTranscript(ctx context.Context, jobID string) ([]byte, error) {
	st, err := s.prepared(ctx, stmtLoadTranscript)
	if err != nil {
		return nil, err
	}
	var transcript compressedBytes
	err = st.QueryRowContext(context.Background(), jobID).Scan(&transcript)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("job %q not found", jobID)
	}
	return transcript.data, err
}

func (s *Store) SaveTranscript(ctx context.Context, jobID string, transcript []byte) error {
	st, err := s.prepared(ctx, stmtSaveTranscript)
	if err != nil {
		return err
	}
	_, err = st.ExecContext(context.Background(), compressBlob(transcript), jobID)
	return err
}

// LoadAgentContext returns the compactable model context for a job. A nil
// value means the full transcript should be used, including for jobs created
// before agent context checkpoints were introduced.
func (s *Store) LoadAgentContext(ctx context.Context, jobID string) ([]byte, error) {
	st, err := s.prepared(ctx, stmtLoadAgentContext)
	if err != nil {
		return nil, err
	}
	var agentContext compressedBytes
	err = st.QueryRowContext(context.Background(), jobID).Scan(&agentContext)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("job %q not found", jobID)
	}
	return agentContext.data, err
}

// SaveAgentCheckpoint updates the complete audit transcript and the model's
// compactable context atomically so a restart cannot observe mismatched state.
func (s *Store) SaveAgentCheckpoint(
	ctx context.Context,
	jobID string,
	transcript, agentContext []byte,
) error {
	st, err := s.prepared(ctx, stmtSaveAgentCheckpoint)
	if err != nil {
		return err
	}
	_, err = st.ExecContext(context.Background(), compressBlob(transcript), compressBlob(agentContext), jobID)
	return err
}

func (s *Store) LoadToolResult(ctx context.Context, jobID, toolCallID string) ([]byte, bool, error) {
	st, err := s.prepared(ctx, stmtLoadToolResult)
	if err != nil {
		return nil, false, err
	}
	var result compressedBytes
	err = st.QueryRowContext(context.Background(), jobID, toolCallID).Scan(&result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return result.data, err == nil, err
}

func (s *Store) SaveToolResult(
	ctx context.Context,
	jobID, toolCallID, toolName, arguments string,
	result []byte,
) error {
	st, err := s.prepared(ctx, stmtSaveToolResult)
	if err != nil {
		return err
	}
	storedArgs := compressTextForSQL(arguments, minCompressTextBytes)
	var storedResult any
	if compressed := compressBlob(result); len(compressed) < len(result) {
		storedResult = compressed
	} else {
		storedResult = string(result)
	}
	_, err = st.ExecContext(context.Background(), jobID, toolCallID, toolName, storedArgs, storedResult, nowText())
	return err
}

func (s *Store) ListToolExecutions(ctx context.Context, jobID string) ([]ToolExecution, error) {
	st, err := s.prepared(ctx, stmtListToolExecutions)
	if err != nil {
		return nil, err
	}
	var packed string
	if err := st.QueryRowContext(context.Background(), jobID, maxToolExecutions).Scan(&packed); err != nil {
		return nil, err
	}
	return unpackToolExecutions(packed, jobID)
}
