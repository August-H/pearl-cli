package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

type Store struct {
	db *sql.DB
}

func ensureNotSymlink(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect database file %q: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("database file %q must not be a symlink", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("database file %q must be a regular file", path)
	}
	return nil
}

func sqliteDSN(path string) string {
	path = filepath.ToSlash(path)
	return (&url.URL{
		Scheme:   "file",
		OmitHost: !strings.HasPrefix(path, "/"),
		Path:     path,
		RawQuery: "_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL",
	}).String()
}

func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("database path cannot be empty")
	}
	if err := prepareDatabaseDirectory(filepath.Dir(path)); err != nil {
		return nil, err
	}
	for _, databaseFile := range []string{path, path + "-wal", path + "-shm"} {
		if err := ensureNotSymlink(databaseFile); err != nil {
			return nil, err
		}
	}
	if err := precreateDatabaseFile(path); err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite3", sqliteDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)

	ctx := context.Background()
	if _, err := db.ExecContext(ctx, "PRAGMA secure_delete = ON"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("enable secure_delete pragma: %w", err)
	}
	var foreignKeys int
	if err := db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("verify foreign_keys pragma: %w", err)
	}
	if foreignKeys != 1 {
		_ = db.Close()
		return nil, errors.New("sqlite foreign_keys pragma is not enabled")
	}

	store := &Store{db: db}
	if err := store.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	for _, databaseFile := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Lstat(databaseFile)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("inspect database file: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			_ = db.Close()
			return nil, fmt.Errorf("database file %q must be a regular non-symlink file", databaseFile)
		}
		if err := os.Chmod(databaseFile, 0o600); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("secure database file: %w", err)
		}
	}
	return store, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func (s *Store) migrate(ctx context.Context) error {
	// Commit schema changes together instead of syncing each CREATE/ALTER to
	// disk separately. A failed upgrade leaves the previous schema intact.
	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer transaction.Rollback()
	const schema = `
CREATE TABLE IF NOT EXISTS resource_limits (
 id INTEGER PRIMARY KEY CHECK(id=1),
 max_concurrency INTEGER NOT NULL DEFAULT 4,
 max_session_jobs INTEGER NOT NULL DEFAULT 100,
 max_tokens INTEGER NOT NULL DEFAULT 0,
 max_cost_usd REAL NOT NULL DEFAULT 0,
 session_max_tokens INTEGER NOT NULL DEFAULT 0,
 session_max_cost_usd REAL NOT NULL DEFAULT 0
);
INSERT OR IGNORE INTO resource_limits(id) VALUES(1);
CREATE TABLE IF NOT EXISTS resource_usage (
 sequence INTEGER PRIMARY KEY AUTOINCREMENT,
 job_id TEXT NOT NULL DEFAULT '',
 session_id TEXT NOT NULL DEFAULT '',
 tokens INTEGER NOT NULL,
 cost_usd REAL NOT NULL,
 created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS resource_usage_session ON resource_usage(session_id);
CREATE TABLE IF NOT EXISTS jobs (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL DEFAULT '',
    prompt TEXT NOT NULL,
    workspace_root TEXT NOT NULL,
    status TEXT NOT NULL,
    result TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    cancel_requested INTEGER NOT NULL DEFAULT 0,
    transcript BLOB,
    agent_context BLOB,
    input_question TEXT NOT NULL DEFAULT '',
    human_only INTEGER NOT NULL DEFAULT 0,
    input_tool_call_id TEXT NOT NULL DEFAULT '',
    input_response TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    started_at TEXT,
    finished_at TEXT,
    archived_at TEXT
);
CREATE INDEX IF NOT EXISTS jobs_queue ON jobs(status, created_at);

CREATE TABLE IF NOT EXISTS events (
    sequence INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    type TEXT NOT NULL,
    data TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS events_job_sequence ON events(job_id, sequence);

CREATE TABLE IF NOT EXISTS tool_executions (
    job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    tool_call_id TEXT NOT NULL,
    tool_name TEXT NOT NULL,
    arguments TEXT NOT NULL,
    result TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY(job_id, tool_call_id)
);

CREATE TABLE IF NOT EXISTS job_change_runs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    baseline BLOB,
    report BLOB NOT NULL,
    started_at TEXT NOT NULL,
    finished_at TEXT
);
CREATE INDEX IF NOT EXISTS job_change_runs_job ON job_change_runs(job_id, id);

CREATE TABLE IF NOT EXISTS autonomous_sessions (
    id TEXT PRIMARY KEY,
    goal TEXT NOT NULL,
    workspace_root TEXT NOT NULL,
    status TEXT NOT NULL,
    summary TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    finished_at TEXT
);
CREATE INDEX IF NOT EXISTS autonomous_sessions_status
ON autonomous_sessions(status, updated_at);

CREATE TABLE IF NOT EXISTS autonomous_jobs (
    session_id TEXT NOT NULL REFERENCES autonomous_sessions(id) ON DELETE CASCADE,
    job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    PRIMARY KEY(session_id, job_id)
);
CREATE INDEX IF NOT EXISTS autonomous_jobs_session
ON autonomous_jobs(session_id, created_at);

CREATE TABLE IF NOT EXISTS autonomous_turns (
    session_id TEXT NOT NULL REFERENCES autonomous_sessions(id) ON DELETE CASCADE,
    turn INTEGER NOT NULL,
    trigger_text TEXT NOT NULL DEFAULT '',
    reasoning TEXT NOT NULL DEFAULT '',
    decision_bytes INTEGER NOT NULL DEFAULT 0,
    outcome TEXT NOT NULL DEFAULT '',
    updated_at TEXT,
    started_at TEXT NOT NULL,
    finished_at TEXT,
    PRIMARY KEY(session_id, turn)
);

CREATE TABLE IF NOT EXISTS folders (
    name TEXT PRIMARY KEY,
    workspace_root TEXT NOT NULL,
    created_at TEXT NOT NULL
);
`
	if _, err := transaction.ExecContext(ctx, schema); err != nil {
		return err
	}
	if err := ensureColumns(ctx, transaction, "jobs", []schemaColumn{
		{name: "name", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "agent_context", definition: "BLOB"},
		{name: "input_question", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "human_only", definition: "INTEGER NOT NULL DEFAULT 0"},
		{name: "input_tool_call_id", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "input_response", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "archived_at", definition: "TEXT"},
		{name: "harness", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "folder", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "provider", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "model", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "verification", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "verification_command", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "assigned_provider", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "assigned_model", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "use_worktree", definition: "INTEGER NOT NULL DEFAULT 0"},
		{name: "worktree_root", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "worktree_path", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "worktree_branch", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "merge_status", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "merge_commit", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "merge_error", definition: "TEXT NOT NULL DEFAULT ''"},
	}); err != nil {
		return err
	}
	if err := ensureColumns(ctx, transaction, "autonomous_sessions", []schemaColumn{
		{name: "orchestrator_provider", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "orchestrator_model", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "orchestrator_name", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "allowed_models", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "all_models", definition: "INTEGER NOT NULL DEFAULT 0"},
		// Sessions from before this setting ran their jobs one at a time.
		{name: "max_subagents", definition: "INTEGER NOT NULL DEFAULT 1"},
		{name: "max_jobs", definition: "INTEGER NOT NULL DEFAULT 100"},
		{name: "max_tokens", definition: "INTEGER NOT NULL DEFAULT 0"},
		{name: "max_cost_usd", definition: "REAL NOT NULL DEFAULT 0"},
		{name: "worktrees_enabled", definition: "INTEGER NOT NULL DEFAULT 0"},
		{name: "plan", definition: "TEXT NOT NULL DEFAULT ''"},
	}); err != nil {
		return err
	}
	if err := transaction.Commit(); err != nil {
		return err
	}
	if err := s.migrateStoredJobNames(ctx); err != nil {
		return err
	}
	if err := s.migrateLegacyJobIDs(ctx); err != nil {
		return err
	}
	return s.migrateErroredPendingJobs(ctx)
}

func (s *Store) migrateErroredPendingJobs(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs
SET status = ?
WHERE status = ?
AND error <> ''
AND finished_at IS NOT NULL
AND archived_at IS NULL`, JobFailed, JobPending)
	return err
}

type schemaColumn struct {
	name       string
	definition string
}

func ensureColumns(ctx context.Context, transaction *sql.Tx, table string, columns []schemaColumn) error {
	rows, err := transaction.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return err
	}
	defer rows.Close()
	found := make(map[string]bool)
	for rows.Next() {
		var id, notNull, primaryKey int
		var name, dataType string
		var defaultValue any
		if err := rows.Scan(&id, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			return err
		}
		found[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, column := range columns {
		if found[column.name] {
			continue
		}
		if _, err := transaction.ExecContext(ctx, fmt.Sprintf(
			"ALTER TABLE %s ADD COLUMN %s %s", table, column.name, column.definition,
		)); err != nil {
			return err
		}
	}
	return nil
}

func nowText() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func parseTime(value string) (time.Time, error) { return time.Parse(time.RFC3339Nano, value) }

func parseOptionalTime(value sql.NullString) (*time.Time, error) {
	if !value.Valid {
		return nil, nil
	}
	parsed, err := parseTime(value.String)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func newID(prefix string) string {
	var random [8]byte
	if _, err := rand.Read(random[:]); err == nil {
		return prefix + "_" + hex.EncodeToString(random[:])
	}
	return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
}

func scanJob(scanner interface{ Scan(...any) error }) (Job, error) {
	var job Job
	var created string
	var started, finished, archived sql.NullString
	var cancelRequested, humanOnly, useWorktree int
	err := scanner.Scan(
		&job.ID, &job.Prompt, &job.WorkspaceRoot, &job.Status, &job.Result,
		&job.Error, &cancelRequested, &job.Question, &humanOnly, &job.InputToolCallID,
		&job.InputResponse, &created, &started, &finished, &archived, &job.Harness,
		&job.Folder,
		&job.Provider, &job.Model, &job.Verification, &job.VerificationCommand,
		&job.AssignedProvider, &job.AssignedModel,
		&useWorktree, &job.WorktreeRoot, &job.WorktreePath, &job.WorktreeBranch,
		&job.MergeStatus, &job.MergeCommit, &job.MergeError,
	)
	if err != nil {
		return Job{}, err
	}
	job.CancelRequested = cancelRequested != 0
	job.HumanOnly = humanOnly != 0
	job.UseWorktree = useWorktree != 0
	job.CreatedAt, err = parseTime(created)
	if err != nil {
		return Job{}, err
	}
	job.StartedAt, err = parseOptionalTime(started)
	if err != nil {
		return Job{}, err
	}
	job.FinishedAt, err = parseOptionalTime(finished)
	if err != nil {
		return Job{}, err
	}
	job.ArchivedAt, err = parseOptionalTime(archived)
	return job, err
}

const jobIdentityColumns = `id, prompt, workspace_root, status, `
const jobMetadataColumns = `created_at, started_at, finished_at, archived_at, harness, folder, provider, model, verification, `

const jobColumns = jobIdentityColumns + `result, error,
cancel_requested, input_question, human_only, input_tool_call_id, input_response, ` +
	jobMetadataColumns + `verification_command, assigned_provider, assigned_model,
use_worktree, worktree_root, worktree_path, worktree_branch, merge_status, merge_commit, merge_error`

const jobSummaryColumns = jobIdentityColumns + `'' AS result, '' AS error,
cancel_requested, input_question, human_only, '' AS input_tool_call_id, '' AS input_response, ` +
	jobMetadataColumns + `'' AS verification_command, assigned_provider, assigned_model,
use_worktree, '' AS worktree_root, '' AS worktree_path, '' AS worktree_branch,
merge_status, '' AS merge_commit, '' AS merge_error`

func isNotFound(err error) bool { return errors.Is(err, sql.ErrNoRows) }
