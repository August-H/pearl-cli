package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSQLiteDSNKeepsDriveLetterInPath(t *testing.T) {
	dsn := sqliteDSN("C:/Pearl data/pearl?_foreign_keys=off.db")
	path, _, _ := strings.Cut(dsn, "?")
	if path != "file:C:/Pearl%20data/pearl%3F_foreign_keys=off.db" {
		t.Fatalf("unexpected SQLite URI path: %q", path)
	}
}

func TestOpenDSNIsNotInjectableThroughPath(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{
		"pearl?_foreign_keys=off&_journal_mode=DELETE.db",
		"pearl#frag.db",
		"pearl%3F_foreign_keys%3Doff.db",
		"pearl 100%.db",
	} {
		t.Run(name, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.Contains(name, "?") {
				t.Skip("Windows filenames cannot contain a question mark")
			}
			path := filepath.Join(t.TempDir(), name)
			state, err := Open(path)
			if err != nil {
				t.Fatalf("Open(%q): %v", path, err)
			}
			defer state.Close()
			if _, err := os.Lstat(path); err != nil {
				t.Fatalf("database was not created at literal path %q: %v", path, err)
			}
			var foreignKeys int
			if err := state.db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
				t.Fatalf("foreign_keys = %d, err = %v", foreignKeys, err)
			}
			var journal string
			if err := state.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal); err != nil || !strings.EqualFold(journal, "wal") {
				t.Fatalf("journal_mode = %q, err = %v", journal, err)
			}
			var secureDelete int
			if err := state.db.QueryRowContext(ctx, "PRAGMA secure_delete").Scan(&secureDelete); err != nil || secureDelete != 1 {
				t.Fatalf("secure_delete = %d, err = %v", secureDelete, err)
			}
		})
	}
}

func TestOpenRejectsSymlinkedDatabaseFiles(t *testing.T) {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		t.Run("suffix"+suffix, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "pearl.db")
			target := filepath.Join(t.TempDir(), "target")
			if err := os.WriteFile(target, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path+suffix); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			if state, err := Open(path); err == nil {
				state.Close()
				t.Fatalf("Open accepted symlinked %q", path+suffix)
			}
		})
	}
}

func TestOpenRejectsSymlinkedDirectory(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if state, err := Open(filepath.Join(link, "pearl.db")); err == nil {
		state.Close()
		t.Fatal("Open accepted a database inside a symlinked directory")
	}
}

func TestOpenSecuresDatabaseFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "pearl.db")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	state, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	if _, err := state.CreateJob(context.Background(), "x", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Lstat(file)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			t.Fatalf("%s mode = %o, want no group/other access", file, perm)
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Fatalf("directory mode = %o, want 0700", perm)
	}
}

func TestListArchivedJobsClampsLimit(t *testing.T) {
	ctx := context.Background()
	state := openTestStore(t)
	workspace := t.TempDir()
	for i := 0; i < 55; i++ {
		job, err := state.CreatePendingJob(ctx, "", "p", workspace, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := state.ArchiveJob(ctx, job.ID); err != nil {
			t.Fatal(err)
		}
	}
	for _, limit := range []int{0, -1} {
		jobs, err := state.ListArchivedJobs(ctx, limit)
		if err != nil || len(jobs) != 50 {
			t.Fatalf("ListArchivedJobs(%d) = %d jobs, err = %v; want 50", limit, len(jobs), err)
		}
	}
	jobs, err := state.ListArchivedJobs(ctx, 10_000)
	if err != nil || len(jobs) != 55 {
		t.Fatalf("ListArchivedJobs(10000) = %d jobs, err = %v; want 55", len(jobs), err)
	}
	jobs, err = state.ListArchivedJobs(ctx, 3)
	if err != nil || len(jobs) != 3 {
		t.Fatalf("ListArchivedJobs(3) = %d jobs, err = %v", len(jobs), err)
	}
}

func TestListQueriesAreCapped(t *testing.T) {
	ctx := context.Background()
	state := openTestStore(t)
	job, err := state.CreateJob(ctx, "capped", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := state.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := nowText()
	for i := 0; i < maxToolExecutions+5; i++ {
		if _, err := transaction.ExecContext(ctx, `INSERT INTO tool_executions(job_id, tool_call_id, tool_name, arguments, result, created_at) VALUES (?, ?, 't', '{}', '{}', ?)`, job.ID, fmt.Sprintf("call-%d", i), now); err != nil {
			t.Fatal(err)
		}
		if _, err := transaction.ExecContext(ctx, `INSERT INTO events(job_id, type, data, created_at) VALUES (?, 'noise', 'x', ?)`, job.ID, now); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < maxChangeRuns+5; i++ {
		if _, err := transaction.ExecContext(ctx, `INSERT INTO job_change_runs(job_id, report, started_at) VALUES (?, '{}', ?)`, job.ID, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := transaction.Commit(); err != nil {
		t.Fatal(err)
	}
	if executions, err := state.ListToolExecutions(ctx, job.ID); err != nil || len(executions) != maxToolExecutions {
		t.Fatalf("ListToolExecutions = %d, err = %v; want %d", len(executions), err, maxToolExecutions)
	}
	if events, err := state.EventsOfType(ctx, job.ID, "noise"); err != nil || len(events) != maxEventsOfType {
		t.Fatalf("EventsOfType = %d, err = %v; want %d", len(events), err, maxEventsOfType)
	}
	if runs, err := state.ListChangeRuns(ctx, job.ID); err != nil || len(runs) != maxChangeRuns {
		t.Fatalf("ListChangeRuns = %d, err = %v; want %d", len(runs), err, maxChangeRuns)
	}
}

func TestListActiveJobsIsCapped(t *testing.T) {
	ctx := context.Background()
	state := openTestStore(t)
	workspace := t.TempDir()
	transaction, err := state.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := nowText()
	for i := 0; i < maxActiveJobs+5; i++ {
		if _, err := transaction.ExecContext(ctx, `INSERT INTO jobs(id, prompt, workspace_root, status, created_at) VALUES (?, 'p', ?, ?, ?)`, fmt.Sprintf("job-%d", i), workspace, JobQueued, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := transaction.Commit(); err != nil {
		t.Fatal(err)
	}
	if jobs, err := state.ListActiveJobs(ctx); err != nil || len(jobs) != maxActiveJobs {
		t.Fatalf("ListActiveJobs = %d, err = %v; want %d", len(jobs), err, maxActiveJobs)
	}
}

func TestAutonomousStatusEventsAreCapped(t *testing.T) {
	ctx := context.Background()
	state := openTestStore(t)
	session, err := state.CreateAutonomousSession(ctx, AutonomousConfig{Goal: "g", WorkspaceRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	job, err := state.CreateAutonomousJob(ctx, session.ID, "work", "", "")
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := state.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxAutonomousStatusEvents+5; i++ {
		if _, err := appendEventTx(ctx, transaction, job.ID, "status", JobQueued); err != nil {
			t.Fatal(err)
		}
	}
	if err := transaction.Commit(); err != nil {
		t.Fatal(err)
	}
	if events, err := state.AutonomousStatusEvents(ctx, session.ID); err != nil || len(events) != maxAutonomousStatusEvents {
		t.Fatalf("AutonomousStatusEvents = %d, err = %v; want %d", len(events), err, maxAutonomousStatusEvents)
	}
}

func TestUpdateAutonomousTurnTruncatesReasoning(t *testing.T) {
	ctx := context.Background()
	state := openTestStore(t)
	session, err := state.CreateAutonomousSession(ctx, AutonomousConfig{Goal: "g", WorkspaceRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := state.StartAutonomousTurn(ctx, session.ID, "start")
	if err != nil {
		t.Fatal(err)
	}
	// Multi-byte runes make sure truncation never splits a UTF-8 sequence.
	reasoning := strings.Repeat("é", autonomousReasoningShown) + "END"
	if err := state.UpdateAutonomousTurn(ctx, session.ID, turn, reasoning, 1); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := state.db.QueryRowContext(ctx, `SELECT reasoning FROM autonomous_turns WHERE session_id = ? AND turn = ?`, session.ID, turn).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if len(stored) > autonomousReasoningShown || !strings.HasSuffix(stored, "END") || !utf8.ValidString(stored) {
		t.Fatalf("stored reasoning len = %d, suffix ok = %v, valid = %v", len(stored), strings.HasSuffix(stored, "END"), utf8.ValidString(stored))
	}
	if got := truncateTailUTF8("short", autonomousReasoningShown); got != "short" {
		t.Fatalf("short reasoning changed: %q", got)
	}
}

func TestRetryJobRejectsNonTerminalStatusAtomically(t *testing.T) {
	ctx := context.Background()
	state := openTestStore(t)
	job, err := state.CreateJob(ctx, "retry", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := state.RetryJob(ctx, job.ID); err == nil {
		t.Fatal("retried a queued job")
	}
	if _, found, err := state.ClaimNextJob(ctx); err != nil || !found {
		t.Fatalf("claim: %v %v", found, err)
	}
	before, err := state.EventsOfType(ctx, job.ID, "status")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := state.RetryJob(ctx, job.ID); err == nil {
		t.Fatal("retried a running job")
	}
	after, err := state.EventsOfType(ctx, job.ID, "status")
	if err != nil || len(after) != len(before) {
		t.Fatalf("rejected retry appended events: before %d after %d err %v", len(before), len(after), err)
	}
	if stored, err := state.GetJob(ctx, job.ID); err != nil || stored.Status != JobRunning {
		t.Fatalf("running job changed: %+v %v", stored, err)
	}
	if _, _, err := state.RetryJob(ctx, "missing"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("retry missing = %v", err)
	}
	if err := state.FinishJob(ctx, job.ID, JobFailed, "", "boom"); err != nil {
		t.Fatal(err)
	}
	retried, sequence, err := state.RetryJob(ctx, job.ID)
	if err != nil || retried.Status != JobQueued || sequence == 0 {
		t.Fatalf("retry = %+v %d %v", retried, sequence, err)
	}
	// A second retry while queued must fail rather than append another event.
	if _, _, err := state.RetryJob(ctx, job.ID); err == nil {
		t.Fatal("retried an already queued job")
	}
}

func TestHumanOnlyPromptsRejectOrchestratorResponses(t *testing.T) {
	ctx := context.Background()
	state := openTestStore(t)
	session, err := state.CreateAutonomousSession(ctx, AutonomousConfig{Goal: "g", WorkspaceRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	job, err := state.CreateAutonomousJob(ctx, session.ID, "work", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := state.ClaimNextJob(ctx); err != nil || !found {
		t.Fatalf("claim: %v %v", found, err)
	}
	if err := state.PauseForHumanInput(ctx, job.ID, "approve-1", "Allow rm -rf build?"); err != nil {
		t.Fatal(err)
	}
	waiting, err := state.GetJob(ctx, job.ID)
	if err != nil || !waiting.HumanOnly || waiting.Status != JobWaitingInput {
		t.Fatalf("waiting = %+v, %v", waiting, err)
	}
	if _, _, err := state.RespondToAutonomousJob(ctx, session.ID, job.ID, "approve-1", "yes"); err == nil || !strings.Contains(err.Error(), "human approval") {
		t.Fatalf("orchestrator answered human-only prompt: %v", err)
	}
	if events, err := state.EventsOfType(ctx, job.ID, "orchestrator_response"); err != nil || len(events) != 0 {
		t.Fatalf("orchestrator response recorded: %+v %v", events, err)
	}
	if still, _ := state.GetJob(ctx, job.ID); still.Status != JobWaitingInput || !still.HumanOnly {
		t.Fatalf("rejected response changed job: %+v", still)
	}
	// A human can answer, and that clears the flag.
	answered, _, err := state.RespondToJob(ctx, job.ID, "yes")
	if err != nil || answered.HumanOnly {
		t.Fatalf("human answer = %+v, %v", answered, err)
	}
	if stored, _ := state.GetJob(ctx, job.ID); stored.HumanOnly {
		t.Fatal("human_only persisted after answer")
	}

	// Ordinary PauseForInput still defaults to orchestrator-answerable.
	if _, found, err := state.ClaimNextJob(ctx); err != nil || !found {
		t.Fatalf("reclaim: %v %v", found, err)
	}
	if err := state.PauseForInput(ctx, job.ID, "q2", "Which API?"); err != nil {
		t.Fatal(err)
	}
	if stored, _ := state.GetJob(ctx, job.ID); stored.HumanOnly {
		t.Fatal("PauseForInput set human_only")
	}
	if _, _, err := state.RespondToAutonomousJob(ctx, session.ID, job.ID, "q2", "existing"); err != nil {
		t.Fatalf("orchestrator response to ordinary prompt: %v", err)
	}
}

func TestMigrationAddsHumanOnlyColumn(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pearl.db")
	state, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := state.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('jobs') WHERE name = 'human_only'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("human_only column count = %d, err = %v", count, err)
	}
	state.Close()
}
