package store

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
)

type stmtID int

const (
	stmtGetJob stmtID = iota
	stmtJobStatus
	stmtListJobsPage
	stmtListJobSummaries
	stmtListArchivedJobs
	stmtListArchivedJobSummaries
	stmtListActiveJobs
	stmtCountJobs
	stmtAppendEvent
	stmtEventsAfter
	stmtEventRowsAfter
	stmtEventsOfTypeSparse
	stmtEventsOfTypeAll
	stmtLoadTranscript
	stmtSaveTranscript
	stmtLoadAgentContext
	stmtSaveAgentCheckpoint
	stmtLoadToolResult
	stmtSaveToolResult
	stmtListToolExecutions
	stmtListChangeRuns
	stmtLoadChangeBaseline
	stmtNextOpenChangeRun
	stmtBeginChangeRun
	stmtCompleteChangeRun
	stmtReadResourceLimits
	stmtReadUsageByScope
	stmtResourceStatus
	stmtGetAutonomousSession
	stmtLatestAutonomousSession
	stmtListOpenAutonomousSessions
	stmtListAutonomousJobs
	stmtAutonomousStatusEvents
	stmtListAutonomousTurns
	stmtAutonomousJobActivity
	stmtListFolders
	stmtGetFolder
	stmtClaimState
	stmtClaimUpdateJob
	stmtCount
)

// concat(...) computes the combined byte length once in SQLite C, avoiding
// O(N^2) intermediate allocations from chained || operators.
const jobSummaryPackExpr = `concat(` +
	`octet_length(id),':',id,` +
	`octet_length(prompt),':',prompt,` +
	`octet_length(workspace_root),':',workspace_root,` +
	`octet_length(status),':',status,` +
	`(cancel_requested!=0),(human_only!=0),(use_worktree!=0),` +
	`octet_length(input_question),':',input_question,` +
	`octet_length(created_at),':',created_at,` +
	`octet_length(COALESCE(started_at,'')),':',COALESCE(started_at,''),` +
	`octet_length(COALESCE(finished_at,'')),':',COALESCE(finished_at,''),` +
	`octet_length(COALESCE(archived_at,'')),':',COALESCE(archived_at,''),` +
	`octet_length(harness),':',harness,` +
	`octet_length(folder),':',folder,` +
	`octet_length(provider),':',provider,` +
	`octet_length(model),':',model,` +
	`octet_length(verification),':',verification,` +
	`octet_length(assigned_provider),':',assigned_provider,` +
	`octet_length(assigned_model),':',assigned_model,` +
	`octet_length(merge_status),':',merge_status)`

const jobFullPackExpr = `concat(` +
	`octet_length(id),':',id,` +
	`octet_length(prompt),':',prompt,` +
	`octet_length(workspace_root),':',workspace_root,` +
	`octet_length(status),':',status,` +
	`(cancel_requested!=0),(human_only!=0),(use_worktree!=0),` +
	`octet_length(input_question),':',input_question,` +
	`octet_length(created_at),':',created_at,` +
	`octet_length(COALESCE(started_at,'')),':',COALESCE(started_at,''),` +
	`octet_length(COALESCE(finished_at,'')),':',COALESCE(finished_at,''),` +
	`octet_length(COALESCE(archived_at,'')),':',COALESCE(archived_at,''),` +
	`octet_length(harness),':',harness,` +
	`octet_length(folder),':',folder,` +
	`octet_length(provider),':',provider,` +
	`octet_length(model),':',model,` +
	`octet_length(verification),':',verification,` +
	`octet_length(assigned_provider),':',assigned_provider,` +
	`octet_length(assigned_model),':',assigned_model,` +
	`octet_length(merge_status),':',merge_status,` +
	`octet_length(result),':',result,` +
	`octet_length(error),':',error,` +
	`octet_length(input_tool_call_id),':',input_tool_call_id,` +
	`octet_length(input_response),':',input_response,` +
	`octet_length(verification_command),':',verification_command,` +
	`octet_length(worktree_root),':',worktree_root,` +
	`octet_length(worktree_path),':',worktree_path,` +
	`octet_length(worktree_branch),':',worktree_branch,` +
	`octet_length(merge_commit),':',merge_commit,` +
	`octet_length(merge_error),':',merge_error)`

// Polling and full session details must agree on assignment order, even
// when the clock gives consecutive inserts the same creation timestamp.
const autonomousJobRows = `FROM jobs WHERE id IN (SELECT job_id FROM autonomous_jobs WHERE session_id = ?)
ORDER BY created_at, rowid`

var stmtSQL = [stmtCount]string{
	stmtGetJob:    `SELECT ` + jobFullPackExpr + ` FROM jobs WHERE id = ?`,
	stmtJobStatus: `SELECT status FROM jobs WHERE id = ?`,
	stmtListJobsPage: `SELECT COALESCE(group_concat(row_data, ''), '') FROM (
SELECT ` + jobFullPackExpr + ` AS row_data
FROM jobs WHERE archived_at IS NULL ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?)`,
	stmtListJobSummaries: `SELECT COALESCE(group_concat(row_data, ''), '') FROM (
SELECT ` + jobSummaryPackExpr + ` AS row_data
FROM jobs WHERE archived_at IS NULL ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?)`,
	stmtListArchivedJobs: `SELECT COALESCE(group_concat(row_data, ''), '') FROM (
SELECT ` + jobFullPackExpr + ` AS row_data
FROM jobs WHERE archived_at IS NOT NULL ORDER BY archived_at DESC LIMIT ?)`,
	stmtListArchivedJobSummaries: `SELECT COALESCE(group_concat(row_data, ''), '') FROM (
SELECT ` + jobSummaryPackExpr + ` AS row_data
FROM jobs WHERE archived_at IS NOT NULL ORDER BY archived_at DESC LIMIT ?)`,
	stmtListActiveJobs: `SELECT COALESCE(group_concat(row_data, ''), '') FROM (
SELECT row_data FROM (
    SELECT ` + jobFullPackExpr + ` AS row_data FROM jobs WHERE archived_at IS NULL AND status = 'running' ORDER BY created_at, id LIMIT ?
)
UNION ALL
SELECT row_data FROM (
    SELECT ` + jobFullPackExpr + ` AS row_data FROM jobs WHERE archived_at IS NULL AND status = 'waiting_input' ORDER BY created_at, id LIMIT ?
)
UNION ALL
SELECT row_data FROM (
    SELECT ` + jobFullPackExpr + ` AS row_data FROM jobs WHERE archived_at IS NULL AND status = 'queued' ORDER BY created_at, id LIMIT ?
)
LIMIT ?)`,
	stmtCountJobs:   `SELECT COUNT(*) FROM jobs WHERE archived_at IS NULL AND status = ?`,
	stmtAppendEvent: `INSERT INTO events(job_id, type, data, created_at) VALUES (?, ?, ?, ?)`,
	// Transfer a page of short deltas in one SQLite call. A NULL row
	// signals that we need the incremental path to bound decoded bytes.
	stmtEventsAfter: `SELECT count(*), CASE WHEN count(row_data) = count(*) THEN group_concat(row_data, '') END FROM (
SELECT CASE WHEN typeof(data) = 'text' AND octet_length(data) <= 256 THEN concat(
    sequence,':',
    octet_length(type),':',type,
    'T',octet_length(data),':',data,
    octet_length(created_at),':',created_at
) END AS row_data
FROM events WHERE job_id = ? AND sequence > ? ORDER BY sequence LIMIT ?)`,
	stmtEventRowsAfter: `SELECT sequence, type, data, created_at
FROM events WHERE job_id = ? AND sequence > ? ORDER BY sequence LIMIT ?`,
	stmtEventsOfTypeSparse: `SELECT COALESCE(group_concat(row_data, ''), '') FROM (
SELECT concat(
    sequence,':',
    CASE WHEN typeof(data)='blob' THEN concat('B',octet_length(data)*2,':',hex(data)) ELSE concat('T',octet_length(data),':',data) END,
    octet_length(created_at),':',created_at
) AS row_data
FROM events WHERE job_id = ? AND type = ? AND type NOT IN ('answer', 'reasoning', 'tool') ORDER BY sequence LIMIT ?)`,
	stmtEventsOfTypeAll: `SELECT COALESCE(group_concat(row_data, ''), '') FROM (
SELECT concat(
    sequence,':',
    CASE WHEN typeof(data)='blob' THEN concat('B',octet_length(data)*2,':',hex(data)) ELSE concat('T',octet_length(data),':',data) END,
    octet_length(created_at),':',created_at
) AS row_data
FROM events WHERE job_id = ? AND type = ? ORDER BY sequence LIMIT ?)`,
	stmtLoadTranscript: `SELECT CASE WHEN p.job_id IS NOT NULL THEN p.transcript ELSE j.transcript END FROM jobs AS j LEFT JOIN job_payloads AS p ON p.job_id = j.id WHERE j.id = ?`,
	stmtSaveTranscript: `INSERT INTO job_payloads(job_id, transcript, agent_context)
SELECT j.id, ?, j.agent_context FROM jobs AS j WHERE j.id = ?
ON CONFLICT(job_id) DO UPDATE SET transcript = excluded.transcript`,
	stmtLoadAgentContext: `SELECT CASE WHEN p.job_id IS NOT NULL THEN p.agent_context ELSE j.agent_context END FROM jobs AS j LEFT JOIN job_payloads AS p ON p.job_id = j.id WHERE j.id = ?`,
	stmtSaveAgentCheckpoint: `INSERT INTO job_payloads(job_id, transcript, agent_context)
SELECT id, ?, ? FROM jobs WHERE id = ?
ON CONFLICT(job_id) DO UPDATE SET transcript = excluded.transcript, agent_context = excluded.agent_context`,
	stmtLoadToolResult: `SELECT result FROM tool_executions WHERE job_id = ? AND tool_call_id = ?`,
	stmtSaveToolResult: `INSERT INTO tool_executions(job_id, tool_call_id, tool_name, arguments, result, created_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(job_id, tool_call_id) DO NOTHING`,
	stmtListToolExecutions: `SELECT COALESCE(group_concat(row_data, ''), '') FROM (
SELECT concat(
    octet_length(tool_call_id),':',tool_call_id,
    octet_length(tool_name),':',tool_name,
    CASE WHEN typeof(arguments)='blob' THEN concat('B',octet_length(arguments)*2,':',hex(arguments)) ELSE concat('T',octet_length(arguments),':',arguments) END,
    CASE WHEN typeof(result)='blob' THEN concat('B',octet_length(result)*2,':',hex(result)) ELSE concat('T',octet_length(result),':',result) END,
    octet_length(created_at),':',created_at
) AS row_data
FROM tool_executions
WHERE job_id = ?
ORDER BY created_at, rowid
LIMIT ?)`,
	stmtListChangeRuns:     `SELECT id, started_at, finished_at, report FROM job_change_runs WHERE job_id = ? ORDER BY id LIMIT ?`,
	stmtLoadChangeBaseline: `SELECT baseline FROM job_change_runs WHERE id = ? AND finished_at IS NULL`,
	stmtNextOpenChangeRun: `SELECT capture.id,
CASE WHEN jobs.worktree_path <> '' THEN jobs.worktree_path ELSE jobs.workspace_root END,
capture.baseline, capture.report
FROM job_change_runs AS capture JOIN jobs ON jobs.id = capture.job_id
WHERE capture.finished_at IS NULL ORDER BY capture.id LIMIT 1`,
	stmtBeginChangeRun:     `INSERT INTO job_change_runs(job_id, baseline, report, started_at) VALUES (?, ?, ?, ?)`,
	stmtCompleteChangeRun:  `UPDATE job_change_runs SET baseline = NULL, report = ?, finished_at = ? WHERE id = ? AND finished_at IS NULL`,
	stmtReadResourceLimits: `SELECT max_concurrency, max_session_jobs, max_tokens, max_cost_usd, session_max_tokens, session_max_cost_usd FROM resource_limits WHERE id=1`,
	stmtReadUsageByScope:   `SELECT tokens, cost_usd FROM resource_usage_totals WHERE scope = ?`,
	stmtResourceStatus: `SELECT l.max_concurrency, l.max_session_jobs, l.max_tokens, l.max_cost_usd, l.session_max_tokens, l.session_max_cost_usd,
COALESCE(u.tokens, 0), COALESCE(u.cost_usd, 0)
FROM resource_limits AS l
LEFT JOIN resource_usage_totals AS u ON u.scope = ''
WHERE l.id = 1`,
	stmtGetAutonomousSession: `SELECT concat(` +
		`octet_length(id),':',id,` +
		`octet_length(goal),':',goal,` +
		`octet_length(workspace_root),':',workspace_root,` +
		`octet_length(status),':',status,` +
		`octet_length(summary),':',summary,` +
		`octet_length(error),':',error,` +
		`octet_length(orchestrator_provider),':',orchestrator_provider,` +
		`octet_length(orchestrator_model),':',orchestrator_model,` +
		`octet_length(orchestrator_name),':',orchestrator_name,` +
		`octet_length(allowed_models),':',allowed_models,` +
		`(all_models!=0),(worktrees_enabled!=0),` +
		`max_subagents,':',max_jobs,':',max_tokens,':',` +
		`octet_length(CAST(max_cost_usd AS TEXT)),':',CAST(max_cost_usd AS TEXT),` +
		`octet_length(plan),':',plan,` +
		`octet_length(created_at),':',created_at,` +
		`octet_length(updated_at),':',updated_at,` +
		`octet_length(COALESCE(finished_at,'')),':',COALESCE(finished_at,'')` +
		`) FROM autonomous_sessions WHERE id = ?`,
	stmtLatestAutonomousSession:    `SELECT ` + autonomousSessionColumns + ` FROM autonomous_sessions ORDER BY created_at DESC LIMIT 1`,
	stmtListOpenAutonomousSessions: `SELECT ` + autonomousSessionColumns + ` FROM autonomous_sessions WHERE status IN ('running', 'reviewing', 'waiting_input') ORDER BY created_at`,
	stmtListAutonomousJobs: `SELECT COALESCE(group_concat(row_data, ''), '') FROM (
SELECT ` + jobFullPackExpr + ` AS row_data ` + autonomousJobRows + `)`,
	stmtAutonomousStatusEvents: `SELECT COALESCE(group_concat(row_data, ''), '') FROM (
SELECT concat(
    events.sequence,':',
    octet_length(events.job_id),':',events.job_id,
    CASE WHEN typeof(events.data)='blob' THEN concat('B',octet_length(events.data)*2,':',hex(events.data)) ELSE concat('T',octet_length(events.data),':',events.data) END,
    octet_length(events.created_at),':',events.created_at
) AS row_data
FROM autonomous_jobs
JOIN events ON events.job_id = autonomous_jobs.job_id
WHERE autonomous_jobs.session_id = ? AND events.type = 'status' AND events.type NOT IN ('answer', 'reasoning', 'tool')
ORDER BY events.sequence
LIMIT ?)`,
	stmtListAutonomousTurns: `SELECT COALESCE(group_concat(concat(
    turn,':',
    octet_length(trigger_text),':',trigger_text,
    octet_length(r),':',r,
    decision_bytes,':',
    octet_length(outcome),':',outcome,
    octet_length(COALESCE(updated_at,'')),':',COALESCE(updated_at,''),
    octet_length(started_at),':',started_at,
    octet_length(COALESCE(finished_at,'')),':',COALESCE(finished_at,'')
), ''), '') FROM (
SELECT turn, trigger_text, substr(reasoning, -?) AS r, decision_bytes, outcome, updated_at, started_at, finished_at
FROM autonomous_turns WHERE session_id = ? ORDER BY turn DESC LIMIT ?)`,
	stmtAutonomousJobActivity: `SELECT COALESCE(group_concat(concat(
    octet_length(job_id),':',job_id,
    octet_length(type),':',type,
    CASE WHEN is_blob THEN concat('B',octet_length(val)*2,':',hex(val))
         WHEN type='reasoning' THEN concat('T',octet_length(val)+10,':thinking: ',val)
         ELSE concat('T',octet_length(val),':',val) END
), ''), '') FROM (
SELECT aj.job_id, e.type,
    (typeof(e.data)='blob') AS is_blob,
    CASE WHEN typeof(e.data)='blob' THEN e.data ELSE substr(e.data, 1, 400) END AS val
FROM autonomous_jobs AS aj
JOIN events AS e ON e.sequence = (
    SELECT ev.sequence FROM events AS ev
    WHERE ev.job_id = aj.job_id
      AND (ev.type IN ('tool', 'merge', 'worktree') OR (ev.type IN ('reasoning', 'answer') AND (typeof(ev.data) = 'blob' OR length(ev.data) >= 24)))
    ORDER BY ev.sequence DESC
    LIMIT 1
)
WHERE aj.session_id = ?)`,
	stmtListFolders: `SELECT name, workspace_root, created_at FROM folders ORDER BY name COLLATE NOCASE`,
	stmtGetFolder:   `SELECT name, workspace_root, created_at FROM folders WHERE name = ?`,
	stmtClaimState: `SELECT l.max_concurrency, l.max_tokens, l.max_cost_usd,
       COALESCE(u.tokens, 0), COALESCE(u.cost_usd, 0),
       COALESCE((
           SELECT group_concat(concat(
               octet_length(j.workspace_root), ':', j.workspace_root,
               (j.use_worktree != 0),
               octet_length(COALESCE(aj.session_id, '')), ':', COALESCE(aj.session_id, '')
           ), '')
           FROM jobs AS j
           LEFT JOIN autonomous_jobs AS aj ON aj.job_id = j.id
           WHERE j.status = 'running'
       ), ''),
       CASE WHEN (SELECT COUNT(*) FROM jobs WHERE status = 'running') < l.max_concurrency THEN
           COALESCE((
               SELECT group_concat(row_data, '') FROM (
                   SELECT concat(
                       octet_length(j.id), ':', j.id,
                       octet_length(j.workspace_root), ':', j.workspace_root,
                       (j.use_worktree != 0),
                       octet_length(COALESCE(aj.session_id, '')), ':', COALESCE(aj.session_id, ''),
                       COALESCE(s.max_subagents, 0), ':',
                       CASE WHEN aj.session_id IS NOT NULL AND (
                           (s.max_tokens > 0 AND COALESCE(u.tokens, 0) >= s.max_tokens)
                           OR (s.max_cost_usd > 0 AND COALESCE(u.cost_usd, 0) >= s.max_cost_usd)
                       ) THEN '1' ELSE '0' END
                   ) AS row_data
                   FROM jobs AS j
                   LEFT JOIN autonomous_jobs AS aj ON aj.job_id = j.id
                   LEFT JOIN autonomous_sessions AS s ON s.id = aj.session_id
                   LEFT JOIN resource_usage_totals AS u ON u.scope = aj.session_id
                   WHERE j.archived_at IS NULL AND j.status = 'queued'
                   ORDER BY j.created_at, j.id
               )
           ), '')
       ELSE '' END
FROM resource_limits AS l
LEFT JOIN resource_usage_totals AS u ON u.scope = ''
WHERE l.id = 1`,
	stmtClaimUpdateJob: `UPDATE jobs SET status = ?, started_at = ?, finished_at = NULL, error = '', human_only = 0, verification = '', verification_command = '', provider = '', model = '', merge_status = '', merge_commit = '', merge_error = ''
WHERE id = ? AND status = ?
RETURNING ` + jobFullPackExpr,
}

type cachedStmt struct {
	stmt *sql.Stmt
}

func (c cachedStmt) QueryRowContext(ctx context.Context, args ...any) *sql.Row {
	return c.stmt.QueryRowContext(ctx, args...)
}

func (c cachedStmt) QueryContext(ctx context.Context, args ...any) (*sql.Rows, error) {
	return c.stmt.QueryContext(ctx, args...)
}

func (c cachedStmt) ExecContext(ctx context.Context, args ...any) (sql.Result, error) {
	return c.stmt.ExecContext(ctx, args...)
}

type stmtCache struct {
	mu     sync.Mutex
	closed bool
	slots  [stmtCount]atomic.Pointer[sql.Stmt]
}

func (s *Store) prepared(ctx context.Context, id stmtID) (cachedStmt, error) {
	if err := ctx.Err(); err != nil {
		return cachedStmt{}, err
	}
	if st := s.stmts.slots[id].Load(); st != nil {
		return cachedStmt{stmt: st}, nil
	}
	s.stmts.mu.Lock()
	defer s.stmts.mu.Unlock()
	if s.stmts.closed {
		return cachedStmt{}, errors.New("store is closed")
	}
	if st := s.stmts.slots[id].Load(); st != nil {
		return cachedStmt{stmt: st}, nil
	}
	st, err := s.db.PrepareContext(context.Background(), stmtSQL[id]) //nolint:sqlclosecheck // cached in Store.stmts and closed by Store.closeStmts
	if err != nil {
		return cachedStmt{}, err
	}
	s.stmts.slots[id].Store(st)
	return cachedStmt{stmt: st}, nil
}

func (s *Store) closeStmts() {
	s.stmts.mu.Lock()
	defer s.stmts.mu.Unlock()
	s.stmts.closed = true
	for i := range s.stmts.slots {
		if st := s.stmts.slots[i].Swap(nil); st != nil {
			_ = st.Close() //nolint:sqlclosecheck // closing cached statements during Store.Close
		}
	}
}
