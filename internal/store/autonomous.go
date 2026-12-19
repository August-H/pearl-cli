package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/August-H/pearl-cli/internal/resource"
)

// ErrAutonomousSessionCancelled is returned when attempting to transition an
// already-cancelled autonomous session to another status.
var ErrAutonomousSessionCancelled = errors.New("autonomous session is already cancelled")

const maxAutonomousStatusEvents = 500

const autonomousSessionColumns = `id, goal, workspace_root, status, NULLIF(summary, ''), NULLIF(error, ''),
NULLIF(orchestrator_provider, ''), NULLIF(orchestrator_model, ''), NULLIF(orchestrator_name, ''), NULLIF(allowed_models, ''), all_models,
max_subagents, max_jobs, max_tokens, max_cost_usd, worktrees_enabled, NULLIF(plan, ''), created_at, updated_at, finished_at`

func (s *Store) CreateAutonomousSession(
	ctx context.Context,
	config AutonomousConfig,
) (AutonomousSession, error) {
	goal := strings.TrimSpace(config.Goal)
	workspaceRoot := strings.TrimSpace(config.WorkspaceRoot)
	if goal == "" {
		return AutonomousSession{}, errors.New("goal cannot be empty")
	}
	if workspaceRoot == "" {
		return AutonomousSession{}, errors.New("workspace root cannot be empty")
	}
	limits, err := s.readResourceLimitsFast(ctx)
	if err != nil {
		return AutonomousSession{}, err
	}
	if config.MaxJobs < 0 || !(resource.Usage{Tokens: config.MaxTokens, CostUSD: config.MaxCostUSD}).Valid() {
		return AutonomousSession{}, errors.New("session limits must be finite and nonnegative")
	}
	if config.MaxJobs == 0 {
		config.MaxJobs = limits.MaxSessionJobs
	} else if limits.MaxSessionJobs > 0 && config.MaxJobs > limits.MaxSessionJobs {
		return AutonomousSession{}, fmt.Errorf("requested max_jobs %d exceeds configured limit %d", config.MaxJobs, limits.MaxSessionJobs)
	}
	if config.MaxTokens == 0 {
		config.MaxTokens = limits.SessionMaxTokens
	} else if limits.SessionMaxTokens > 0 && config.MaxTokens > limits.SessionMaxTokens {
		return AutonomousSession{}, fmt.Errorf("requested max_tokens %d exceeds configured limit %d", config.MaxTokens, limits.SessionMaxTokens)
	}
	if config.MaxCostUSD == 0 {
		config.MaxCostUSD = limits.SessionMaxCostUSD
	} else if limits.SessionMaxCostUSD > 0 && config.MaxCostUSD > limits.SessionMaxCostUSD {
		return AutonomousSession{}, fmt.Errorf("requested max_cost_usd %.6f exceeds configured limit %.6f", config.MaxCostUSD, limits.SessionMaxCostUSD)
	}
	allowed, err := json.Marshal(config.AllowedModels)
	if err != nil {
		return AutonomousSession{}, err
	}
	now := time.Now().UTC()
	session := AutonomousSession{
		ID:            newID("auto"),
		Goal:          goal,
		WorkspaceRoot: workspaceRoot,
		Status:        AutonomousRunning,
		Orchestrator:  config.Orchestrator,
		AllowedModels: config.AllowedModels,
		AllModels:     config.AllModels,
		MaxSubagents:  max(1, config.MaxSubagents),
		MaxJobs:       config.MaxJobs, MaxTokens: config.MaxTokens, MaxCostUSD: config.MaxCostUSD,
		CreatedAt: now,
		UpdatedAt: now,
	}
	nowStr := now.Format(time.RFC3339Nano)
	_, err = s.db.ExecContext(ctx, `
INSERT INTO autonomous_sessions (
    id, goal, workspace_root, status, orchestrator_provider, orchestrator_model,
    orchestrator_name, allowed_models, all_models, max_subagents, max_jobs, max_tokens, max_cost_usd, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		session.ID, session.Goal, session.WorkspaceRoot, session.Status,
		session.Orchestrator.Provider, session.Orchestrator.ID, session.Orchestrator.Name,
		string(allowed), session.AllModels, session.MaxSubagents, session.MaxJobs, session.MaxTokens, session.MaxCostUSD,
		nowStr, nowStr,
	)
	return session, err
}

// SetAutonomousPlan saves the orchestrator's notes, which it reads back each turn.
func (s *Store) SetAutonomousPlan(ctx context.Context, id, plan string) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE autonomous_sessions SET plan = ?, updated_at = ? WHERE id = ?`,
		strings.TrimSpace(plan), nowText(), id)
	return err
}

// SetAutonomousWorktreesEnabled records whether a session isolates subagent jobs
// in per-job Git worktrees.
func (s *Store) SetAutonomousWorktreesEnabled(ctx context.Context, id string, enabled bool) error {
	flag := 0
	if enabled {
		flag = 1
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE autonomous_sessions SET worktrees_enabled = ?, updated_at = ? WHERE id = ?`,
		flag, nowText(), id)
	return err
}

func (s *Store) GetAutonomousSession(
	ctx context.Context,
	id string,
) (AutonomousSession, error) {
	st, err := s.prepared(ctx, stmtGetAutonomousSession)
	if err != nil {
		return AutonomousSession{}, err
	}
	var packed string
	err = st.QueryRowContext(context.Background(), id).Scan(&packed)
	if errors.Is(err, sql.ErrNoRows) {
		return AutonomousSession{}, fmt.Errorf("autonomous session %q not found", id)
	}
	if err != nil {
		return AutonomousSession{}, err
	}
	return unpackAutonomousSession(packed)
}

func (s *Store) LatestAutonomousSession(
	ctx context.Context,
) (AutonomousSession, error) {
	st, err := s.prepared(ctx, stmtLatestAutonomousSession)
	if err != nil {
		return AutonomousSession{}, err
	}
	session, err := scanAutonomousSessionRow(st.QueryRowContext(context.Background()))
	if errors.Is(err, sql.ErrNoRows) {
		return AutonomousSession{}, errors.New("no autonomous sessions found")
	}
	return session, err
}

func (s *Store) ListOpenAutonomousSessions(
	ctx context.Context,
) ([]AutonomousSession, error) {
	st, err := s.prepared(ctx, stmtListOpenAutonomousSessions)
	if err != nil {
		return nil, err
	}
	rows, err := st.QueryContext(context.Background())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sessions := make([]AutonomousSession, 0, 8)
	var scratch autonomousSessionScratch
	for rows.Next() {
		sessions = append(sessions, AutonomousSession{})
		sess := &sessions[len(sessions)-1]
		if err := rows.Scan(scratch.bind(sess)...); err != nil {
			return nil, err
		}
		if err := scratch.finalize(sess); err != nil {
			return nil, err
		}
	}
	return sessions, rows.Err()
}

// AutonomousState is all the scheduler needs between turns. In particular,
// neither polling nor checking for unanswered questions needs the reports.
type AutonomousState struct {
	ID, Status string
}

func (s *Store) OpenAutonomousSessionStates(ctx context.Context) ([]AutonomousState, error) {
	return s.autonomousStates(ctx, `
SELECT id, status FROM autonomous_sessions
WHERE status IN ('running', 'reviewing', 'waiting_input') ORDER BY created_at`)
}

func (s *Store) AutonomousJobStates(ctx context.Context, sessionID string) ([]AutonomousState, error) {
	return s.autonomousStates(ctx, `
SELECT id, status FROM jobs
WHERE id IN (SELECT job_id FROM autonomous_jobs WHERE session_id = ?) ORDER BY created_at`, sessionID)
}

func (s *Store) autonomousStates(ctx context.Context, query string, args ...any) ([]AutonomousState, error) {
	// As with job details, transfer the rows in one SQLite call. Only these
	// two small fields share the backing string, regardless of report size.
	var packed string
	var count int
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*), COALESCE(group_concat(concat(
    octet_length(id), ':', id, octet_length(status), ':', status
), ''), '') FROM (`+query+`)`, args...).Scan(&count, &packed)
	if err != nil {
		return nil, err
	}
	states := make([]AutonomousState, count)
	pos := 0
	for i := range states {
		if states[i].ID, err = readPackedField(packed, &pos); err != nil {
			return nil, err
		}
		if states[i].Status, err = readPackedField(packed, &pos); err != nil {
			return nil, err
		}
	}
	return states, nil
}

func (s *Store) AutonomousDetails(
	ctx context.Context,
	id string,
) (AutonomousDetails, error) {
	session, err := s.GetAutonomousSession(ctx, id)
	if err != nil {
		return AutonomousDetails{}, err
	}
	jobs, err := s.ListAutonomousJobs(ctx, id)
	if err != nil {
		return AutonomousDetails{}, err
	}
	events, err := s.AutonomousStatusEvents(ctx, id)
	if err != nil {
		return AutonomousDetails{}, err
	}
	turns, err := s.ListAutonomousTurns(ctx, id)
	if err != nil {
		return AutonomousDetails{}, err
	}
	activity, err := s.autonomousJobActivity(ctx, id)
	if err != nil {
		return AutonomousDetails{}, err
	}
	usage, err := s.readUsageFast(ctx, id)
	if err != nil {
		return AutonomousDetails{}, err
	}
	return AutonomousDetails{Usage: usage, Session: session, Jobs: jobs, Events: events, Turns: turns, JobActivity: activity}, nil
}

// StartAutonomousTurn records that the orchestrator is being asked again. Any turn
// still open was cut off, as when the daemon stopped partway through it.
func (s *Store) StartAutonomousTurn(ctx context.Context, sessionID, trigger string) (int, error) {
	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer transaction.Rollback()
	now := nowText()
	if _, err := transaction.ExecContext(ctx, `
UPDATE autonomous_turns SET finished_at = ?, outcome = 'Cut off before it finished'
WHERE session_id = ? AND finished_at IS NULL`, now, sessionID); err != nil {
		return 0, err
	}
	var turn int
	if err := transaction.QueryRowContext(ctx, `
SELECT COALESCE(MAX(turn), 0) + 1 FROM autonomous_turns WHERE session_id = ?`, sessionID).Scan(&turn); err != nil {
		return 0, err
	}
	if _, err := transaction.ExecContext(ctx, `
INSERT INTO autonomous_turns(session_id, turn, trigger_text, started_at) VALUES (?, ?, ?, ?)`,
		sessionID, turn, trigger, now); err != nil {
		return 0, err
	}
	return turn, transaction.Commit()
}

// UpdateAutonomousTurn saves what the orchestrator has said so far.
func (s *Store) UpdateAutonomousTurn(ctx context.Context, sessionID string, turn int, reasoning string, decisionBytes int) error {
	reasoning = truncateTailUTF8(reasoning, autonomousReasoningShown)
	_, err := s.db.ExecContext(ctx, `
UPDATE autonomous_turns SET reasoning = ?, decision_bytes = ?, updated_at = ? WHERE session_id = ? AND turn = ?`,
		reasoning, decisionBytes, nowText(), sessionID, turn)
	return err
}

func truncateTailUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func (s *Store) FinishAutonomousTurn(ctx context.Context, sessionID string, turn int, outcome string) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE autonomous_turns SET outcome = ?, finished_at = ? WHERE session_id = ? AND turn = ?`,
		outcome, nowText(), sessionID, turn)
	return err
}

// Screens poll for these, so very old turns and very long reasoning are left out.
const (
	autonomousTurnsShown     = 60
	autonomousReasoningShown = 64 << 10
)

func (s *Store) ListAutonomousTurns(ctx context.Context, sessionID string) ([]AutonomousTurn, error) {
	st, err := s.prepared(ctx, stmtListAutonomousTurns)
	if err != nil {
		return nil, err
	}
	var packed string
	if err := st.QueryRowContext(context.Background(), autonomousReasoningShown, sessionID, autonomousTurnsShown).Scan(&packed); err != nil {
		return nil, err
	}
	return unpackAutonomousTurns(packed)
}

// autonomousJobActivity finds each job's latest step. Some harnesses stream their
// words a few at a time, and those fragments say nothing on their own.
func (s *Store) autonomousJobActivity(ctx context.Context, sessionID string) (map[string]string, error) {
	st, err := s.prepared(ctx, stmtAutonomousJobActivity)
	if err != nil {
		return nil, err
	}
	var packed string
	if err := st.QueryRowContext(context.Background(), sessionID).Scan(&packed); err != nil {
		return nil, err
	}
	return unpackAutonomousActivity(packed)
}

func (s *Store) CreateAutonomousJob(
	ctx context.Context,
	sessionID, prompt, provider, model string,
) (Job, error) {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return Job{}, errors.New("job prompt cannot be empty")
	}
	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer transaction.Rollback()

	var workspaceRoot, sessionStatus string
	var worktreesEnabled int
	if err := transaction.QueryRowContext(ctx, `
SELECT workspace_root, status, worktrees_enabled FROM autonomous_sessions WHERE id = ?`,
		sessionID).Scan(&workspaceRoot, &sessionStatus, &worktreesEnabled); errors.Is(err, sql.ErrNoRows) {
		return Job{}, fmt.Errorf("autonomous session %q not found", sessionID)
	} else if err != nil {
		return Job{}, err
	}
	if autonomousStatusTerminal(sessionStatus) {
		return Job{}, fmt.Errorf(
			"autonomous session %q is already %s", sessionID, sessionStatus,
		)
	}

	if err := checkResourceBudget(ctx, transaction, sessionID); err != nil {
		return Job{}, err
	}
	var count, limit int
	if err := transaction.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM autonomous_jobs WHERE session_id=?), max_jobs FROM autonomous_sessions WHERE id=?`, sessionID, sessionID).Scan(&count, &limit); err != nil {
		return Job{}, err
	}
	if count >= limit {
		return Job{}, fmt.Errorf("session reached its limit of %d jobs", limit)
	}
	created := time.Now().UTC()
	createdStr := created.Format(time.RFC3339Nano)
	job := Job{
		Prompt: prompt, WorkspaceRoot: workspaceRoot,
		Status: JobQueued, CreatedAt: created,
		AssignedProvider: provider, AssignedModel: model,
		UseWorktree: worktreesEnabled != 0,
	}
	job.ID, err = availableJobID(ctx, transaction)
	if err != nil {
		return Job{}, err
	}
	if _, err := transaction.ExecContext(ctx, `
INSERT INTO jobs(id, prompt, workspace_root, status, created_at, assigned_provider, assigned_model, use_worktree)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, job.ID, job.Prompt, job.WorkspaceRoot, job.Status,
		createdStr, provider, model, worktreesEnabled); err != nil {
		return Job{}, err
	}
	if _, err := appendEventTx(ctx, transaction, job.ID, "status", job.Status); err != nil {
		return Job{}, err
	}
	if _, err := transaction.ExecContext(ctx, `
INSERT INTO autonomous_jobs(session_id, job_id, created_at)
VALUES (?, ?, ?)`, sessionID, job.ID, createdStr); err != nil {
		return Job{}, err
	}
	if _, err := transaction.ExecContext(ctx, `
UPDATE autonomous_sessions
SET status = ?, error = '', updated_at = ?, finished_at = NULL
WHERE id = ?`, AutonomousRunning, createdStr, sessionID); err != nil {
		return Job{}, err
	}
	return job, transaction.Commit()
}

func (s *Store) ListAutonomousJobs(
	ctx context.Context,
	sessionID string,
) ([]Job, error) {
	st, err := s.prepared(ctx, stmtListAutonomousJobs)
	if err != nil {
		return nil, err
	}
	var packed string
	if err := st.QueryRowContext(context.Background(), sessionID).Scan(&packed); err != nil {
		return nil, err
	}
	return unpackJobs(packed, 32, false)
}

func (s *Store) AutonomousStatusEvents(
	ctx context.Context,
	sessionID string,
) ([]Event, error) {
	st, err := s.prepared(ctx, stmtAutonomousStatusEvents)
	if err != nil {
		return nil, err
	}
	var packed string
	if err := st.QueryRowContext(context.Background(), sessionID, maxAutonomousStatusEvents).Scan(&packed); err != nil {
		return nil, err
	}
	return unpackEvents(packed, "", "status", 32)
}

func (s *Store) UpdateAutonomousSession(
	ctx context.Context,
	id, status, summary, errorText string,
) error {
	if !validAutonomousStatus(status) {
		return fmt.Errorf("invalid autonomous status %q", status)
	}
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339Nano)
	var finished any
	if autonomousStatusTerminal(status) {
		finished = nowStr
	}
	result, err := s.db.ExecContext(ctx, `
UPDATE autonomous_sessions
SET status = ?, summary = ?, error = ?, updated_at = ?, finished_at = ?
WHERE id = ? AND status <> ?`, status, strings.TrimSpace(summary), strings.TrimSpace(errorText),
		nowStr, finished, id, AutonomousCancelled)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		// A stopped session stays stopped, whatever its last turn was doing.
		existing, err := s.GetAutonomousSession(ctx, id)
		if err != nil {
			return err
		}
		if existing.Status == AutonomousCancelled {
			if status == AutonomousCancelled {
				return nil
			}
			return fmt.Errorf("%w: %s", ErrAutonomousSessionCancelled, id)
		}
		return fmt.Errorf("autonomous session %q was not updated", id)
	}
	return nil
}

type autonomousSessionScratch struct {
	created          string
	updated          string
	allowed          optString
	finished         sql.NullString
	worktreesEnabled int
	dest             [20]any
}

func (s *autonomousSessionScratch) bind(session *AutonomousSession) []any {
	s.dest[0] = &session.ID
	s.dest[1] = &session.Goal
	s.dest[2] = &session.WorkspaceRoot
	s.dest[3] = &session.Status
	s.dest[4] = (*optString)(&session.Summary)
	s.dest[5] = (*optString)(&session.Error)
	s.dest[6] = (*optString)(&session.Orchestrator.Provider)
	s.dest[7] = (*optString)(&session.Orchestrator.ID)
	s.dest[8] = (*optString)(&session.Orchestrator.Name)
	s.dest[9] = &s.allowed
	s.dest[10] = &session.AllModels
	s.dest[11] = &session.MaxSubagents
	s.dest[12] = &session.MaxJobs
	s.dest[13] = &session.MaxTokens
	s.dest[14] = &session.MaxCostUSD
	s.dest[15] = &s.worktreesEnabled
	s.dest[16] = (*optString)(&session.Plan)
	s.dest[17] = &s.created
	s.dest[18] = &s.updated
	s.dest[19] = &s.finished
	return s.dest[:]
}

func (s *autonomousSessionScratch) finalize(session *AutonomousSession) error {
	session.WorktreesEnabled = s.worktreesEnabled != 0
	if s.allowed != "" {
		if err := json.Unmarshal([]byte(s.allowed), &session.AllowedModels); err != nil {
			return fmt.Errorf("read allowed models: %w", err)
		}
	}
	var err error
	session.CreatedAt, err = parseTimeFast(s.created)
	if err != nil {
		return err
	}
	session.UpdatedAt, err = parseTimeFast(s.updated)
	if err != nil {
		return err
	}
	session.FinishedAt, err = parseOptionalTime(s.finished)
	return err
}

func scanAutonomousSessionRow(row *sql.Row) (AutonomousSession, error) {
	var session AutonomousSession
	var scratch autonomousSessionScratch
	if err := row.Scan(scratch.bind(&session)...); err != nil {
		return AutonomousSession{}, err
	}
	if err := scratch.finalize(&session); err != nil {
		return AutonomousSession{}, err
	}
	return session, nil
}

func validAutonomousStatus(status string) bool {
	switch status {
	case AutonomousRunning, AutonomousReviewing, AutonomousWaitingInput,
		AutonomousCompleted, AutonomousFailed, AutonomousCancelled:
		return true
	default:
		return false
	}
}

func autonomousStatusTerminal(status string) bool {
	return status == AutonomousCompleted || status == AutonomousFailed ||
		status == AutonomousCancelled
}
