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

const currentSchemaVersion = 2

type Store struct {
	db    *sql.DB
	stmts stmtCache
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
		RawQuery: "_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL&_secure_delete=on&_synchronous=NORMAL&_cache_size=-16384",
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
	var foreignKeys, userVersion int
	if err := db.QueryRowContext(ctx,
		"SELECT (SELECT * FROM pragma_foreign_keys), (SELECT * FROM pragma_user_version)",
	).Scan(&foreignKeys, &userVersion); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("verify sqlite pragmas: %w", err)
	}
	if foreignKeys != 1 {
		_ = db.Close()
		return nil, errors.New("sqlite foreign_keys pragma is not enabled")
	}

	store := &Store{db: db}
	if err := store.migrate(ctx, userVersion); err != nil {
		_ = store.Close()
		return nil, err
	}
	for _, databaseFile := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Lstat(databaseFile)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			_ = store.Close()
			return nil, fmt.Errorf("inspect database file: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			_ = store.Close()
			return nil, fmt.Errorf("database file %q must be a regular non-symlink file", databaseFile)
		}
		if info.Mode().Perm() != 0o600 {
			if err := os.Chmod(databaseFile, 0o600); err != nil {
				_ = store.Close()
				return nil, fmt.Errorf("secure database file: %w", err)
			}
		}
	}
	return store, nil
}

func (s *Store) Close() error {
	s.closeStmts()
	return s.db.Close()
}

func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func (s *Store) migrate(ctx context.Context, userVersion int) error {
	if userVersion < currentSchemaVersion {
		fresh, err := s.migrateSchema(ctx)
		if err != nil {
			return err
		}
		if fresh {
			return nil
		}
	}
	var hasNamed, hasLegacy, hasErroredPending int
	if err := s.db.QueryRowContext(ctx, `
SELECT
    EXISTS(SELECT 1 FROM jobs WHERE name <> '' LIMIT 1),
    EXISTS(SELECT 1 FROM jobs WHERE id GLOB 'job_*' LIMIT 1),
    EXISTS(SELECT 1 FROM jobs WHERE status = 'pending' AND error <> '' AND finished_at IS NOT NULL AND archived_at IS NULL LIMIT 1)`).Scan(
		&hasNamed, &hasLegacy, &hasErroredPending,
	); err != nil {
		return err
	}
	if hasNamed != 0 {
		if err := s.migrateStoredJobNames(ctx); err != nil {
			return err
		}
	}
	if hasLegacy != 0 {
		if err := s.migrateLegacyJobIDs(ctx); err != nil {
			return err
		}
	}
	if hasErroredPending != 0 {
		return s.migrateErroredPendingJobs(ctx)
	}
	return nil
}

const coreSchemaDDL = `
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
CREATE TABLE IF NOT EXISTS resource_usage_totals (
 scope TEXT PRIMARY KEY,
 tokens INTEGER NOT NULL DEFAULT 0,
 cost_usd REAL NOT NULL DEFAULT 0
);
INSERT OR IGNORE INTO resource_usage_totals(scope, tokens, cost_usd) VALUES('', 0, 0);
CREATE TRIGGER IF NOT EXISTS resource_usage_ai AFTER INSERT ON resource_usage BEGIN
 INSERT INTO resource_usage_totals(scope, tokens, cost_usd)
 VALUES('', NEW.tokens, NEW.cost_usd)
 ON CONFLICT(scope) DO UPDATE SET tokens = tokens + excluded.tokens, cost_usd = cost_usd + excluded.cost_usd;
 INSERT INTO resource_usage_totals(scope, tokens, cost_usd)
 SELECT NEW.session_id, NEW.tokens, NEW.cost_usd WHERE NEW.session_id <> ''
 ON CONFLICT(scope) DO UPDATE SET tokens = tokens + excluded.tokens, cost_usd = cost_usd + excluded.cost_usd;
END;
CREATE TRIGGER IF NOT EXISTS resource_usage_ad AFTER DELETE ON resource_usage BEGIN
 UPDATE resource_usage_totals SET tokens = tokens - OLD.tokens, cost_usd = cost_usd - OLD.cost_usd WHERE scope = '';
 UPDATE resource_usage_totals SET tokens = tokens - OLD.tokens, cost_usd = cost_usd - OLD.cost_usd WHERE OLD.session_id <> '' AND scope = OLD.session_id;
END;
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
    archived_at TEXT,
    harness TEXT NOT NULL DEFAULT '',
    folder TEXT NOT NULL DEFAULT '',
    provider TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    verification TEXT NOT NULL DEFAULT '',
    verification_command TEXT NOT NULL DEFAULT '',
    assigned_provider TEXT NOT NULL DEFAULT '',
    assigned_model TEXT NOT NULL DEFAULT '',
    use_worktree INTEGER NOT NULL DEFAULT 0,
    worktree_root TEXT NOT NULL DEFAULT '',
    worktree_path TEXT NOT NULL DEFAULT '',
    worktree_branch TEXT NOT NULL DEFAULT '',
    merge_status TEXT NOT NULL DEFAULT '',
    merge_commit TEXT NOT NULL DEFAULT '',
    merge_error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS jobs_queue ON jobs(status, created_at);

CREATE TABLE IF NOT EXISTS job_payloads (
    job_id TEXT PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE,
    transcript BLOB,
    agent_context BLOB
);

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
    finished_at TEXT,
    orchestrator_provider TEXT NOT NULL DEFAULT '',
    orchestrator_model TEXT NOT NULL DEFAULT '',
    orchestrator_name TEXT NOT NULL DEFAULT '',
    allowed_models TEXT NOT NULL DEFAULT '',
    all_models INTEGER NOT NULL DEFAULT 0,
    max_subagents INTEGER NOT NULL DEFAULT 1,
    max_jobs INTEGER NOT NULL DEFAULT 100,
    max_tokens INTEGER NOT NULL DEFAULT 0,
    max_cost_usd REAL NOT NULL DEFAULT 0,
    worktrees_enabled INTEGER NOT NULL DEFAULT 0,
    plan TEXT NOT NULL DEFAULT ''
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

const secondaryIndexesDDL = `
CREATE INDEX IF NOT EXISTS jobs_active_created
    ON jobs(created_at DESC, id DESC) WHERE archived_at IS NULL;
CREATE INDEX IF NOT EXISTS jobs_archived_at
    ON jobs(archived_at DESC) WHERE archived_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS jobs_unarchived_status
    ON jobs(status, created_at, id) WHERE archived_at IS NULL;
CREATE INDEX IF NOT EXISTS jobs_running_workspace
    ON jobs(workspace_root) WHERE status = 'running' AND use_worktree = 0;
CREATE INDEX IF NOT EXISTS jobs_folder
    ON jobs(folder) WHERE folder <> '';
CREATE INDEX IF NOT EXISTS jobs_legacy_name
    ON jobs(created_at) WHERE name <> '';
CREATE INDEX IF NOT EXISTS jobs_errored_pending
    ON jobs(id) WHERE status = 'pending' AND error <> '' AND finished_at IS NOT NULL AND archived_at IS NULL;
CREATE INDEX IF NOT EXISTS events_job_type_sequence
    ON events(job_id, type, sequence) WHERE type NOT IN ('answer', 'reasoning', 'tool');
CREATE INDEX IF NOT EXISTS tool_executions_job_created
    ON tool_executions(job_id, created_at);
CREATE INDEX IF NOT EXISTS job_change_runs_open
    ON job_change_runs(id) WHERE finished_at IS NULL;
CREATE INDEX IF NOT EXISTS autonomous_sessions_created
    ON autonomous_sessions(created_at DESC);
CREATE INDEX IF NOT EXISTS autonomous_sessions_open
    ON autonomous_sessions(created_at) WHERE status IN ('running', 'reviewing', 'waiting_input');
`

var freshSchemaStmts = []string{
	`CREATE TABLE IF NOT EXISTS resource_limits (id INTEGER PRIMARY KEY CHECK(id=1), max_concurrency INTEGER NOT NULL DEFAULT 4, max_session_jobs INTEGER NOT NULL DEFAULT 100, max_tokens INTEGER NOT NULL DEFAULT 0, max_cost_usd REAL NOT NULL DEFAULT 0, session_max_tokens INTEGER NOT NULL DEFAULT 0, session_max_cost_usd REAL NOT NULL DEFAULT 0)`,
	`INSERT OR IGNORE INTO resource_limits(id) VALUES(1)`,
	`CREATE TABLE IF NOT EXISTS resource_usage (sequence INTEGER PRIMARY KEY AUTOINCREMENT, job_id TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '', tokens INTEGER NOT NULL, cost_usd REAL NOT NULL, created_at TEXT NOT NULL)`,
	`CREATE INDEX IF NOT EXISTS resource_usage_session ON resource_usage(session_id)`,
	`CREATE TABLE IF NOT EXISTS resource_usage_totals (scope TEXT PRIMARY KEY, tokens INTEGER NOT NULL DEFAULT 0, cost_usd REAL NOT NULL DEFAULT 0)`,
	`INSERT OR IGNORE INTO resource_usage_totals(scope, tokens, cost_usd) VALUES('', 0, 0)`,
	`CREATE TRIGGER IF NOT EXISTS resource_usage_ai AFTER INSERT ON resource_usage BEGIN INSERT INTO resource_usage_totals(scope, tokens, cost_usd) VALUES('', NEW.tokens, NEW.cost_usd) ON CONFLICT(scope) DO UPDATE SET tokens = tokens + excluded.tokens, cost_usd = cost_usd + excluded.cost_usd; INSERT INTO resource_usage_totals(scope, tokens, cost_usd) SELECT NEW.session_id, NEW.tokens, NEW.cost_usd WHERE NEW.session_id <> '' ON CONFLICT(scope) DO UPDATE SET tokens = tokens + excluded.tokens, cost_usd = cost_usd + excluded.cost_usd; END`,
	`CREATE TRIGGER IF NOT EXISTS resource_usage_ad AFTER DELETE ON resource_usage BEGIN UPDATE resource_usage_totals SET tokens = tokens - OLD.tokens, cost_usd = cost_usd - OLD.cost_usd WHERE scope = ''; UPDATE resource_usage_totals SET tokens = tokens - OLD.tokens, cost_usd = cost_usd - OLD.cost_usd WHERE OLD.session_id <> '' AND scope = OLD.session_id; END`,
	`CREATE TABLE IF NOT EXISTS jobs (id TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', prompt TEXT NOT NULL, workspace_root TEXT NOT NULL, status TEXT NOT NULL, result TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '', cancel_requested INTEGER NOT NULL DEFAULT 0, transcript BLOB, agent_context BLOB, input_question TEXT NOT NULL DEFAULT '', human_only INTEGER NOT NULL DEFAULT 0, input_tool_call_id TEXT NOT NULL DEFAULT '', input_response TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, started_at TEXT, finished_at TEXT, archived_at TEXT, harness TEXT NOT NULL DEFAULT '', folder TEXT NOT NULL DEFAULT '', provider TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '', verification TEXT NOT NULL DEFAULT '', verification_command TEXT NOT NULL DEFAULT '', assigned_provider TEXT NOT NULL DEFAULT '', assigned_model TEXT NOT NULL DEFAULT '', use_worktree INTEGER NOT NULL DEFAULT 0, worktree_root TEXT NOT NULL DEFAULT '', worktree_path TEXT NOT NULL DEFAULT '', worktree_branch TEXT NOT NULL DEFAULT '', merge_status TEXT NOT NULL DEFAULT '', merge_commit TEXT NOT NULL DEFAULT '', merge_error TEXT NOT NULL DEFAULT '')`,
	`CREATE INDEX IF NOT EXISTS jobs_queue ON jobs(status, created_at)`,
	`CREATE INDEX IF NOT EXISTS jobs_active_created ON jobs(created_at DESC, id DESC) WHERE archived_at IS NULL`,
	`CREATE INDEX IF NOT EXISTS jobs_archived_at ON jobs(archived_at DESC) WHERE archived_at IS NOT NULL`,
	`CREATE INDEX IF NOT EXISTS jobs_unarchived_status ON jobs(status, created_at, id) WHERE archived_at IS NULL`,
	`CREATE INDEX IF NOT EXISTS jobs_running_workspace ON jobs(workspace_root) WHERE status = 'running' AND use_worktree = 0`,
	`CREATE INDEX IF NOT EXISTS jobs_folder ON jobs(folder) WHERE folder <> ''`,
	`CREATE INDEX IF NOT EXISTS jobs_legacy_name ON jobs(created_at) WHERE name <> ''`,
	`CREATE INDEX IF NOT EXISTS jobs_errored_pending ON jobs(id) WHERE status = 'pending' AND error <> '' AND finished_at IS NOT NULL AND archived_at IS NULL`,
	`CREATE TABLE IF NOT EXISTS job_payloads (job_id TEXT PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE, transcript BLOB, agent_context BLOB)`,
	`CREATE TABLE IF NOT EXISTS events (sequence INTEGER PRIMARY KEY AUTOINCREMENT, job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE, type TEXT NOT NULL, data TEXT NOT NULL, created_at TEXT NOT NULL)`,
	`CREATE INDEX IF NOT EXISTS events_job_sequence ON events(job_id, sequence)`,
	`CREATE INDEX IF NOT EXISTS events_job_type_sequence ON events(job_id, type, sequence) WHERE type NOT IN ('answer', 'reasoning', 'tool')`,
	`CREATE TABLE IF NOT EXISTS tool_executions (job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE, tool_call_id TEXT NOT NULL, tool_name TEXT NOT NULL, arguments TEXT NOT NULL, result TEXT NOT NULL, created_at TEXT NOT NULL, PRIMARY KEY(job_id, tool_call_id))`,
	`CREATE INDEX IF NOT EXISTS tool_executions_job_created ON tool_executions(job_id, created_at)`,
	`CREATE TABLE IF NOT EXISTS job_change_runs (id INTEGER PRIMARY KEY AUTOINCREMENT, job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE, baseline BLOB, report BLOB NOT NULL, started_at TEXT NOT NULL, finished_at TEXT)`,
	`CREATE INDEX IF NOT EXISTS job_change_runs_job ON job_change_runs(job_id, id)`,
	`CREATE INDEX IF NOT EXISTS job_change_runs_open ON job_change_runs(id) WHERE finished_at IS NULL`,
	`CREATE TABLE IF NOT EXISTS autonomous_sessions (id TEXT PRIMARY KEY, goal TEXT NOT NULL, workspace_root TEXT NOT NULL, status TEXT NOT NULL, summary TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL, finished_at TEXT, orchestrator_provider TEXT NOT NULL DEFAULT '', orchestrator_model TEXT NOT NULL DEFAULT '', orchestrator_name TEXT NOT NULL DEFAULT '', allowed_models TEXT NOT NULL DEFAULT '', all_models INTEGER NOT NULL DEFAULT 0, max_subagents INTEGER NOT NULL DEFAULT 1, max_jobs INTEGER NOT NULL DEFAULT 100, max_tokens INTEGER NOT NULL DEFAULT 0, max_cost_usd REAL NOT NULL DEFAULT 0, worktrees_enabled INTEGER NOT NULL DEFAULT 0, plan TEXT NOT NULL DEFAULT '')`,
	`CREATE INDEX IF NOT EXISTS autonomous_sessions_status ON autonomous_sessions(status, updated_at)`,
	`CREATE INDEX IF NOT EXISTS autonomous_sessions_created ON autonomous_sessions(created_at DESC)`,
	`CREATE INDEX IF NOT EXISTS autonomous_sessions_open ON autonomous_sessions(created_at) WHERE status IN ('running', 'reviewing', 'waiting_input')`,
	`CREATE TABLE IF NOT EXISTS autonomous_jobs (session_id TEXT NOT NULL REFERENCES autonomous_sessions(id) ON DELETE CASCADE, job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id) ON DELETE CASCADE, created_at TEXT NOT NULL, PRIMARY KEY(session_id, job_id))`,
	`CREATE INDEX IF NOT EXISTS autonomous_jobs_session ON autonomous_jobs(session_id, created_at)`,
	`CREATE TABLE IF NOT EXISTS autonomous_turns (session_id TEXT NOT NULL REFERENCES autonomous_sessions(id) ON DELETE CASCADE, turn INTEGER NOT NULL, trigger_text TEXT NOT NULL DEFAULT '', reasoning TEXT NOT NULL DEFAULT '', decision_bytes INTEGER NOT NULL DEFAULT 0, outcome TEXT NOT NULL DEFAULT '', updated_at TEXT, started_at TEXT NOT NULL, finished_at TEXT, PRIMARY KEY(session_id, turn))`,
	`CREATE TABLE IF NOT EXISTS folders (name TEXT PRIMARY KEY, workspace_root TEXT NOT NULL, created_at TEXT NOT NULL)`,
	`PRAGMA user_version = 2`,
}

func (s *Store) migrateSchema(ctx context.Context) (bool, error) {
	var hasTables int
	if err := s.db.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' LIMIT 1)",
	).Scan(&hasTables); err != nil {
		return false, err
	}
	if hasTables == 0 {
		// Enable incremental auto_vacuum before creating any pages on a brand-new DB.
		if _, err := s.db.ExecContext(ctx, "PRAGMA auto_vacuum = INCREMENTAL"); err != nil {
			return false, err
		}
		transaction, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		defer transaction.Rollback()
		for _, stmt := range freshSchemaStmts {
			if _, err := transaction.ExecContext(ctx, stmt); err != nil {
				return false, err
			}
		}
		return true, transaction.Commit()
	}

	// Commit schema changes together instead of syncing each CREATE/ALTER to
	// disk separately. A failed upgrade leaves the previous schema intact.
	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer transaction.Rollback()
	if _, err := transaction.ExecContext(ctx, coreSchemaDDL); err != nil {
		return false, err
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
		return false, err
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
		return false, err
	}
	if _, err := transaction.ExecContext(ctx, secondaryIndexesDDL); err != nil {
		return false, err
	}

	// Backfill materialized usage rollups when upgrading an existing non-empty DB.
	var hasUsage int
	if err := transaction.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM resource_usage LIMIT 1)").Scan(&hasUsage); err != nil {
		return false, err
	}
	if hasUsage != 0 {
		if _, err := transaction.ExecContext(ctx, `
DELETE FROM resource_usage_totals;
INSERT INTO resource_usage_totals(scope, tokens, cost_usd)
SELECT '', COALESCE(SUM(tokens), 0), COALESCE(SUM(cost_usd), 0) FROM resource_usage;
INSERT INTO resource_usage_totals(scope, tokens, cost_usd)
SELECT session_id, COALESCE(SUM(tokens), 0), COALESCE(SUM(cost_usd), 0)
FROM resource_usage WHERE session_id <> '' GROUP BY session_id;
`); err != nil {
			return false, err
		}
	}

	if _, err := transaction.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", currentSchemaVersion)); err != nil {
		return false, err
	}
	return false, transaction.Commit()
}

func (s *Store) migrateErroredPendingJobs(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE jobs
SET status = ?
WHERE status = 'pending'
AND error <> ''
AND finished_at IS NOT NULL
AND archived_at IS NULL`, JobFailed)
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
	found := make(map[string]bool, len(columns)+16)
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

func parseOptionalTime(value sql.NullString) (*time.Time, error) {
	if !value.Valid {
		return nil, nil
	}
	parsed, err := parseTimeFast(value.String)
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

type timeSlab struct {
	buf []time.Time
}

func newTimeSlab(capHints int) timeSlab {
	if capHints <= 0 {
		return timeSlab{}
	}
	return timeSlab{buf: make([]time.Time, 0, capHints)}
}

func (s *timeSlab) parseOptional(value sql.NullString) (*time.Time, error) {
	if !value.Valid {
		return nil, nil
	}
	parsed, err := parseTimeFast(value.String)
	if err != nil {
		return nil, err
	}
	if len(s.buf) == cap(s.buf) {
		s.buf = make([]time.Time, 0, max(16, cap(s.buf)))
	}
	s.buf = append(s.buf, parsed)
	return &s.buf[len(s.buf)-1], nil
}

func scanPackedJobRow(row *sql.Row) (Job, error) {
	var packed string
	if err := row.Scan(&packed); err != nil {
		return Job{}, err
	}
	return unpackSingleJob(packed)
}

func isNotFound(err error) bool { return errors.Is(err, sql.ErrNoRows) }
