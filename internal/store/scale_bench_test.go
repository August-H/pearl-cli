package store

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/internal/workspacechanges"
)

const (
	scaleTotalJobs       = 2000
	scaleArchivedJobs    = 500
	scaleQueuedJobs      = 40
	scaleRunningJobs     = 2
	scaleWaitingJobs     = 3
	scaleTotalEvents     = 50000
	scaleDiffJobs        = 200
	scaleUsageRows       = 5000
	scaleAutonomousCount = 20
	scaleSessionJobs     = 20
)

type scaleFixture struct {
	dir             string
	dbPath          string
	store           *Store
	hotJobID        string
	diffJobID       string
	transcriptJobID string
	hotSessionID    string
	afterSeq        int64
	seedBytes       int64
}

var (
	sharedScaleOnce    sync.Once
	sharedScaleFixture *scaleFixture
	sharedScaleErr     error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedScaleFixture != nil {
		if sharedScaleFixture.store != nil {
			_ = sharedScaleFixture.store.Close()
		}
		if sharedScaleFixture.dir != "" {
			_ = os.RemoveAll(sharedScaleFixture.dir)
		}
	}
	os.Exit(code)
}

func realisticTranscriptJSON(jobIdx int, sizeBytes int) []byte {
	type msg struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	msgs := make([]msg, 0, 64)
	total := 0
	turn := 0
	for total < sizeBytes {
		userText := fmt.Sprintf("Inspect internal/store/jobs.go section %d for job %d and verify query latency, allocation behavior, and error handling across edge cases.", turn, jobIdx)
		asstText := fmt.Sprintf("Checked section %d of job %d: found SQLite scan path allocating strings per column in scanJobs and missing partial indexes on jobs(archived_at, created_at) and events(job_id, type, sequence). Recommended adding covering/partial indexes and prepared statement caching to avoid recompiling SQL bytecode on every query.", turn, jobIdx)
		msgs = append(msgs,
			msg{Role: "user", Content: userText},
			msg{Role: "assistant", Content: asstText},
		)
		total += len(userText) + len(asstText) + 40
		turn++
	}
	encoded, _ := json.Marshal(msgs)
	return encoded
}

func realisticLargeDiffReport(jobIdx int, files int) workspacechanges.Report {
	changes := make([]workspacechanges.Change, 0, files)
	for f := range files {
		var diff strings.Builder
		fmt.Fprintf(&diff, "--- \"a/internal/pkg%d/file_%d.go\"\n+++ \"b/internal/pkg%d/file_%d.go\"\n", f%8, f, f%8, f)
		for h := range 6 {
			fmt.Fprintf(&diff, "@@ -%d,18 +%d,22 @@ func processBatch%d(ctx context.Context, items []Item) error {\n", h*30+1, h*34+1, h)
			for line := range 8 {
				fmt.Fprintf(&diff, " \t// context line %d for job %d file %d hunk %d\n", line, jobIdx, f, h)
			}
			for line := range 5 {
				fmt.Fprintf(&diff, "-\toldVal := computeLegacyMetric(items[%d], %d)\n", line, h)
				fmt.Fprintf(&diff, "+\tnewVal := computeOptimizedMetric(ctx, items[%d], %d, %d)\n", line, h, jobIdx)
			}
			for line := range 5 {
				fmt.Fprintf(&diff, " \tresults = append(results, formattedResult(newVal, %d))\n", line)
			}
		}
		changes = append(changes, workspacechanges.Change{
			Path:   fmt.Sprintf("internal/pkg%d/file_%d.go", f%8, f),
			Action: "modified",
			Diff:   diff.String(),
		})
	}
	return workspacechanges.Report{Changes: changes}
}

func realisticToolResult(jobIdx, callIdx int) []byte {
	var b strings.Builder
	b.WriteString(`{"status":"ok","stdout":"`)
	for line := range 40 {
		fmt.Fprintf(&b, "internal/store/jobs.go:%d: func (s *Store) method_%d_%d(ctx context.Context) error // ok\\n", line*10+1, jobIdx, callIdx)
	}
	b.WriteString(`","exit_code":0}`)
	return []byte(b.String())
}

func sqliteFilesTotalBytes(dbPath string) int64 {
	var total int64
	for _, path := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if info, err := os.Stat(path); err == nil {
			total += info.Size()
		}
	}
	return total
}

func seedScaleStore(dbPath string) (*scaleFixture, error) {
	ctx := context.Background()
	state, err := Open(dbPath)
	if err != nil {
		return nil, err
	}

	baseTime := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	// Create folders.
	for i := range 5 {
		if _, err := state.CreateFolder(ctx, fmt.Sprintf("folder-%d", i), fmt.Sprintf("/tmp/pearl-scale/folder-%d", i)); err != nil {
			_ = state.Close()
			return nil, err
		}
	}

	// Create autonomous sessions.
	sessionIDs := make([]string, scaleAutonomousCount)
	for i := range scaleAutonomousCount {
		sess, err := state.CreateAutonomousSession(ctx, AutonomousConfig{
			Goal:          fmt.Sprintf("Scale test goal %d: optimize storage and query paths", i),
			WorkspaceRoot: fmt.Sprintf("/tmp/pearl-scale/auto-%d", i),
			Orchestrator:  AutonomousModel{Provider: "claude", ID: "opus", Name: "Opus"},
			AllowedModels: []AutonomousModel{{Provider: "claude", ID: "sonnet"}, {Provider: "chatgpt", ID: "gpt-5"}},
			MaxSubagents:  4,
			MaxJobs:       100,
			MaxTokens:     10_000_000,
			MaxCostUSD:    100,
		})
		if err != nil {
			_ = state.Close()
			return nil, err
		}
		sessionIDs[i] = sess.ID
		if i < scaleAutonomousCount-2 {
			if err := state.UpdateAutonomousSession(ctx, sess.ID, AutonomousCompleted, "completed all tasks", ""); err != nil {
				_ = state.Close()
				return nil, err
			}
		}
	}
	hotSessionID := sessionIDs[scaleAutonomousCount-1]

	// Add turns to the hot session.
	for t := range 25 {
		turn, err := state.StartAutonomousTurn(ctx, hotSessionID, fmt.Sprintf("job update %d", t))
		if err != nil {
			_ = state.Close()
			return nil, err
		}
		reasoning := strings.Repeat(fmt.Sprintf("Evaluating worker output for step %d and planning next action. ", t), 40)
		if err := state.UpdateAutonomousTurn(ctx, hotSessionID, turn, reasoning, len(reasoning)); err != nil {
			_ = state.Close()
			return nil, err
		}
		if err := state.FinishAutonomousTurn(ctx, hotSessionID, turn, fmt.Sprintf("Dispatched job batch %d", t)); err != nil {
			_ = state.Close()
			return nil, err
		}
	}

	// Seed 2,000 jobs inside a transaction for fast setup.
	tx, err := state.db.BeginTx(ctx, nil)
	if err != nil {
		_ = state.Close()
		return nil, err
	}
	defer tx.Rollback()

	insertJobStmt, err := tx.PrepareContext(ctx, `
INSERT INTO jobs(
    id, prompt, workspace_root, status, result, error, cancel_requested,
    input_question, human_only, input_tool_call_id, input_response,
    created_at, started_at, finished_at, archived_at,
    harness, folder, provider, model, verification, verification_command,
    assigned_provider, assigned_model, use_worktree
) VALUES (?, ?, ?, ?, ?, ?, 0, ?, 0, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = state.Close()
		return nil, err
	}
	defer insertJobStmt.Close()

	insertAutoJobStmt, err := tx.PrepareContext(ctx, `INSERT INTO autonomous_jobs(session_id, job_id, created_at) VALUES (?, ?, ?)`)
	if err != nil {
		_ = state.Close()
		return nil, err
	}
	defer insertAutoJobStmt.Close()

	jobIDs := make([]string, scaleTotalJobs)
	for i := range scaleTotalJobs {
		id := fmt.Sprintf("scale-job-%04d", i)
		jobIDs[i] = id
		created := baseTime.Add(time.Duration(i) * time.Second)
		createdStr := created.Format(time.RFC3339Nano)
		startedStr := created.Add(2 * time.Second).Format(time.RFC3339Nano)
		finishedStr := created.Add(30 * time.Second).Format(time.RFC3339Nano)

		status := JobCompleted
		var started, finished, archived any = startedStr, finishedStr, nil
		resultText := fmt.Sprintf("Completed task %d with 4 files updated and all unit tests passing.", i)
		errText := ""
		question := ""
		inputCallID := ""
		switch {
		case i < scaleArchivedJobs:
			status = JobCompleted
			archived = created.Add(time.Hour).Format(time.RFC3339Nano)
		case i >= scaleTotalJobs-scaleRunningJobs:
			status = JobRunning
			finished = nil
			resultText = ""
		case i >= scaleTotalJobs-scaleRunningJobs-scaleWaitingJobs:
			status = JobWaitingInput
			finished = nil
			resultText = ""
			question = "Confirm migration?"
			inputCallID = fmt.Sprintf("input-%d", i)
		case i >= scaleTotalJobs-scaleRunningJobs-scaleWaitingJobs-scaleQueuedJobs:
			status = JobQueued
			started = nil
			finished = nil
			resultText = ""
		case i%17 == 0:
			status = JobFailed
			resultText = ""
			errText = "verification command exited with status 1"
		case i%23 == 0:
			status = JobPending
			started = nil
			finished = nil
			resultText = ""
		}

		folder := ""
		if i%4 == 0 {
			folder = fmt.Sprintf("folder-%d", i%5)
		}
		workspace := fmt.Sprintf("/tmp/pearl-scale/ws-%d", i%50)
		useWorktree := 0
		if i%3 == 0 {
			useWorktree = 1
		}
		if _, err := insertJobStmt.ExecContext(ctx,
			id,
			fmt.Sprintf("Implement feature and tests for module %d", i),
			workspace,
			status,
			resultText,
			errText,
			question,
			inputCallID,
			createdStr,
			started,
			finished,
			archived,
			HarnessPearl,
			folder,
			"claude",
			"sonnet",
			"passed",
			"go test ./...",
			"claude",
			"sonnet",
			useWorktree,
		); err != nil {
			_ = state.Close()
			return nil, err
		}

		// Link 400 non-archived jobs into autonomous sessions (20 each), including
		// the queued tail so ClaimNextJob exercises both autonomous and ordinary queues.
		if i >= 1200 && i < 1200+scaleAutonomousCount*scaleSessionJobs {
			sessIdx := (i - 1200) / scaleSessionJobs
			if _, err := insertAutoJobStmt.ExecContext(ctx, sessionIDs[sessIdx], id, createdStr); err != nil {
				_ = state.Close()
				return nil, err
			}
		} else if status == JobQueued && i%2 == 0 {
			if _, err := insertAutoJobStmt.ExecContext(ctx, hotSessionID, id, createdStr); err != nil {
				_ = state.Close()
				return nil, err
			}
		}
		if i >= scaleTotalJobs-scaleRunningJobs {
			// Make running jobs belong to an autonomous session so queued ordinary
			// and autonomous jobs can still be claimed during ClaimNextJob benchmarks.
			if _, err := insertAutoJobStmt.ExecContext(ctx, sessionIDs[scaleAutonomousCount-2], id, createdStr); err != nil {
				_ = state.Close()
				return nil, err
			}
		}
	}

	// Seed 5,000 resource_usage rows.
	insertUsageStmt, err := tx.PrepareContext(ctx, `INSERT INTO resource_usage(job_id, session_id, tokens, cost_usd, created_at) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		_ = state.Close()
		return nil, err
	}
	defer insertUsageStmt.Close()
	for i := range scaleUsageRows {
		sessID := ""
		if i%2 == 0 {
			sessID = sessionIDs[i%len(sessionIDs)]
		}
		if _, err := insertUsageStmt.ExecContext(ctx,
			jobIDs[i%len(jobIDs)],
			sessID,
			500+(i%1500),
			0.0025,
			baseTime.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano),
		); err != nil {
			_ = state.Close()
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		_ = state.Close()
		return nil, err
	}

	// Seed transcripts and agent contexts via Store API so storage format is exercised fairly.
	// 250 jobs get realistic 32 KB transcripts + 24 KB agent contexts; one hot job gets 128 KB.
	transcriptJobID := jobIDs[1500]
	for i := range 250 {
		jobID := jobIDs[i*6]
		size := 32 << 10
		if jobID == transcriptJobID {
			size = 128 << 10
		}
		tr := realisticTranscriptJSON(i, size)
		ac := realisticTranscriptJSON(i, size*3/4)
		if err := state.SaveAgentCheckpoint(ctx, jobID, tr, ac); err != nil {
			_ = state.Close()
			return nil, err
		}
	}
	if err := state.SaveAgentCheckpoint(ctx, transcriptJobID, realisticTranscriptJSON(1500, 128<<10), realisticTranscriptJSON(1500, 96<<10)); err != nil {
		_ = state.Close()
		return nil, err
	}

	// Seed 50,000 events across jobs (including heavy events on hotJobID and hotSessionID jobs).
	hotJobID := jobIDs[1200+(scaleAutonomousCount-1)*scaleSessionJobs]
	eventTypes := []string{"reasoning", "answer", "tool", "answer", "reasoning"}
	var afterSeq int64
	eventsWritten := 0

	// Write events in batches via AppendEvent / appendEventTx to keep seeding fast while using Store's encoding.
	batchTx, err := state.db.BeginTx(ctx, nil)
	if err != nil {
		_ = state.Close()
		return nil, err
	}
	defer batchTx.Rollback()

	appendBatch := func(jobID, evType, data string) (int64, error) {
		seq, err := appendEventTx(ctx, batchTx, jobID, evType, data)
		if err != nil {
			return 0, err
		}
		eventsWritten++
		return seq, nil
	}

	// Give each job in the hot autonomous session 250 events (5,000 events total for hot session).
	hotSessionStart := 1200 + (scaleAutonomousCount-1)*scaleSessionJobs
	for offset := range scaleSessionJobs {
		jid := jobIDs[hotSessionStart+offset]
		if _, err := appendBatch(jid, "status", JobQueued); err != nil {
			_ = state.Close()
			return nil, err
		}
		if _, err := appendBatch(jid, "status", JobRunning); err != nil {
			_ = state.Close()
			return nil, err
		}
		for e := range 247 {
			evType := eventTypes[e%len(eventTypes)]
			var data string
			switch evType {
			case "tool":
				data = fmt.Sprintf(`{"tool":"read_file","path":"internal/store/jobs.go","offset":%d,"summary":"inspected query plan and index definitions for job %s step %d"}`, e*50, jid, e)
			case "reasoning":
				if e%3 == 0 {
					data = "ok" // short fragment (<24 chars)
				} else {
					data = fmt.Sprintf("Analyzing SQLite index selectivity and heap allocations for step %d of %s across 2,000 jobs and 50,000 events.", e, jid)
				}
			default:
				if e%4 == 0 {
					data = "chunk" // short streaming fragment
				} else {
					data = fmt.Sprintf("Updated query planner step %d in %s: replaced full table scan with partial covering index lookup and verified zero temp B-tree sort.", e, jid)
				}
			}
			seq, err := appendBatch(jid, evType, data)
			if err != nil {
				_ = state.Close()
				return nil, err
			}
			if jid == hotJobID && e == 120 {
				afterSeq = seq
			}
		}
		if _, err := appendBatch(jid, "status", JobCompleted); err != nil {
			_ = state.Close()
			return nil, err
		}
	}

	// Distribute remaining events up to 50,000 across all 2,000 jobs.
	remainingEvents := scaleTotalEvents - eventsWritten
	for i := range remainingEvents {
		jid := jobIDs[i%scaleTotalJobs]
		evType := "answer"
		data := fmt.Sprintf("Execution log entry %d for %s: verified step output and recorded checkpoint metrics.", i, jid)
		switch i % 10 {
		case 0:
			evType = "status"
			data = JobCompleted
		case 1, 2:
			evType = "tool"
			data = fmt.Sprintf(`{"tool":"shell","cmd":"go test ./internal/store","step":%d,"job":"%s","output":"PASS ok github.com/August-H/pearl-cli/internal/store 0.42s"}`, i, jid)
		case 3, 4:
			evType = "reasoning"
			data = fmt.Sprintf("Checking dependency graph and lock ordering for %s step %d before applying edits.", jid, i)
		}
		if _, err := appendBatch(jid, evType, data); err != nil {
			_ = state.Close()
			return nil, err
		}
	}
	if err := batchTx.Commit(); err != nil {
		_ = state.Close()
		return nil, err
	}

	// Seed tool executions (200 on hotJobID, plus 2,000 across other jobs).
	for i := range 200 {
		if err := state.SaveToolResult(ctx, hotJobID, fmt.Sprintf("call-%04d", i), "run_command", `{"cmd":"go test ./...","timeout":30}`, realisticToolResult(0, i)); err != nil {
			_ = state.Close()
			return nil, err
		}
	}
	for i := range 1000 {
		jid := jobIDs[(i*2+1)%scaleTotalJobs]
		if err := state.SaveToolResult(ctx, jid, fmt.Sprintf("call-%04d", i), "read_file", `{"path":"internal/store/jobs.go"}`, realisticToolResult(i, i)); err != nil {
			_ = state.Close()
			return nil, err
		}
	}

	// Seed 200 large change runs (each with a realistic multi-file diff report).
	diffJobID := jobIDs[1001]
	for i := range scaleDiffJobs {
		jid := jobIDs[i*8]
		report := realisticLargeDiffReport(i, 6)
		runID, err := state.BeginChangeRun(ctx, jid, nil, workspacechanges.Report{})
		if err != nil {
			_ = state.Close()
			return nil, err
		}
		if err := state.CompleteChangeRun(ctx, runID, report); err != nil {
			_ = state.Close()
			return nil, err
		}
	}
	// Give diffJobID 3 change runs with large diffs (~120 KB total).
	for r := range 3 {
		runID, err := state.BeginChangeRun(ctx, diffJobID, nil, workspacechanges.Report{})
		if err != nil {
			_ = state.Close()
			return nil, err
		}
		if err := state.CompleteChangeRun(ctx, runID, realisticLargeDiffReport(1000+r, 8)); err != nil {
			_ = state.Close()
			return nil, err
		}
	}

	// Checkpoint WAL so on-disk size measurement is deterministic.
	if _, err := state.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		_ = state.Close()
		return nil, err
	}

	return &scaleFixture{
		dir:             filepath.Dir(dbPath),
		dbPath:          dbPath,
		store:           state,
		hotJobID:        hotJobID,
		diffJobID:       diffJobID,
		transcriptJobID: transcriptJobID,
		hotSessionID:    hotSessionID,
		afterSeq:        afterSeq,
		seedBytes:       sqliteFilesTotalBytes(dbPath),
	}, nil
}

func getScaleFixture(tb testing.TB) *scaleFixture {
	tb.Helper()
	sharedScaleOnce.Do(func() {
		dir, err := os.MkdirTemp("", "pearl-store-scale-*")
		if err != nil {
			sharedScaleErr = err
			return
		}
		sharedScaleFixture, sharedScaleErr = seedScaleStore(filepath.Join(dir, "pearl.db"))
	})
	if sharedScaleErr != nil {
		tb.Fatalf("seed scale store: %v", sharedScaleErr)
	}
	return sharedScaleFixture
}

func cloneScaleFixture(b *testing.B) (*Store, *scaleFixture) {
	b.Helper()
	src := getScaleFixture(b)
	// Ensure src WAL is flushed so copying the main DB file produces a complete copy.
	if _, err := src.store.db.ExecContext(b.Context(), "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		b.Fatal(err)
	}
	dstDir := b.TempDir()
	dstPath := filepath.Join(dstDir, "pearl.db")
	raw, err := os.ReadFile(src.dbPath)
	if err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(dstPath, raw, 0o600); err != nil {
		b.Fatal(err)
	}
	cloned, err := Open(dstPath)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = cloned.Close() })
	return cloned, src
}

func BenchmarkScaleListJobSummaries(b *testing.B) {
	f := getScaleFixture(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		jobs, err := f.store.ListJobSummaries(ctx, 50, 0)
		if err != nil || len(jobs) != 50 {
			b.Fatalf("ListJobSummaries: len=%d err=%v", len(jobs), err)
		}
	}
}

func BenchmarkScaleListJobsPageOffset(b *testing.B) {
	f := getScaleFixture(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		jobs, err := f.store.ListJobsPage(ctx, 50, 200)
		if err != nil || len(jobs) != 50 {
			b.Fatalf("ListJobsPage: len=%d err=%v", len(jobs), err)
		}
	}
}

func BenchmarkScaleListArchivedJobSummaries(b *testing.B) {
	f := getScaleFixture(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		jobs, err := f.store.ListArchivedJobSummaries(ctx, 50)
		if err != nil || len(jobs) != 50 {
			b.Fatalf("ListArchivedJobSummaries: len=%d err=%v", len(jobs), err)
		}
	}
}

func BenchmarkScaleListActiveJobs(b *testing.B) {
	f := getScaleFixture(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		jobs, err := f.store.ListActiveJobs(ctx)
		if err != nil || len(jobs) == 0 {
			b.Fatalf("ListActiveJobs: len=%d err=%v", len(jobs), err)
		}
	}
}

func BenchmarkScaleGetJob(b *testing.B) {
	f := getScaleFixture(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		job, err := f.store.GetJob(ctx, f.transcriptJobID)
		if err != nil || job.ID != f.transcriptJobID {
			b.Fatalf("GetJob: %+v err=%v", job.ID, err)
		}
	}
}

func BenchmarkScaleEventsAfter(b *testing.B) {
	f := getScaleFixture(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		events, err := f.store.EventsAfter(ctx, f.hotJobID, f.afterSeq, 200)
		if err != nil || len(events) == 0 {
			b.Fatalf("EventsAfter: len=%d err=%v", len(events), err)
		}
	}
}

func BenchmarkScaleEventsOfType(b *testing.B) {
	f := getScaleFixture(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		events, err := f.store.EventsOfType(ctx, f.hotJobID, "status")
		if err != nil || len(events) == 0 {
			b.Fatalf("EventsOfType: len=%d err=%v", len(events), err)
		}
	}
}

func BenchmarkScaleListToolExecutions(b *testing.B) {
	f := getScaleFixture(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		execs, err := f.store.ListToolExecutions(ctx, f.hotJobID)
		if err != nil || len(execs) != 200 {
			b.Fatalf("ListToolExecutions: len=%d err=%v", len(execs), err)
		}
	}
}

func BenchmarkScaleLoadTranscript(b *testing.B) {
	f := getScaleFixture(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		data, err := f.store.LoadTranscript(ctx, f.transcriptJobID)
		if err != nil || len(data) == 0 {
			b.Fatalf("LoadTranscript: len=%d err=%v", len(data), err)
		}
	}
}

func BenchmarkScaleListChangeRuns(b *testing.B) {
	f := getScaleFixture(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		runs, err := f.store.ListChangeRuns(ctx, f.diffJobID)
		if err != nil || len(runs) != 3 {
			b.Fatalf("ListChangeRuns: len=%d err=%v", len(runs), err)
		}
	}
}

func BenchmarkScaleNextOpenChangeRun(b *testing.B) {
	f := getScaleFixture(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		_, found, err := f.store.NextOpenChangeRun(ctx)
		if err != nil || found {
			b.Fatalf("NextOpenChangeRun: found=%v err=%v", found, err)
		}
	}
}

func BenchmarkScaleAutonomousDetails(b *testing.B) {
	f := getScaleFixture(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		details, err := f.store.AutonomousDetails(ctx, f.hotSessionID)
		if err != nil || len(details.Jobs) < scaleSessionJobs {
			b.Fatalf("AutonomousDetails: jobs=%d err=%v", len(details.Jobs), err)
		}
	}
}

func BenchmarkScaleClaimNextJob(b *testing.B) {
	cloned, _ := cloneScaleFixture(b)
	ctx := b.Context()
	if err := cloned.SetResourceLimits(ctx, ResourceLimits{MaxConcurrency: 16}); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		job, found, err := cloned.ClaimNextJob(ctx)
		if err != nil || !found {
			b.Fatalf("ClaimNextJob: found=%v err=%v", found, err)
		}
		// Reset claimed job back to queued without timing it so each iteration claims on full DB.
		b.StopTimer()
		if _, err := cloned.db.ExecContext(ctx, "UPDATE jobs SET status = ?, started_at = NULL WHERE id = ?", JobQueued, job.ID); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}

func BenchmarkScaleResourceStatus(b *testing.B) {
	f := getScaleFixture(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		status, err := f.store.ResourceStatus(ctx)
		if err != nil || status.Usage.Tokens == 0 {
			b.Fatalf("ResourceStatus: %+v err=%v", status, err)
		}
	}
}

func BenchmarkScaleOpenExisting(b *testing.B) {
	f := getScaleFixture(b)
	// Flush WAL once before benchmarking Open/Close on the 2,000-job DB.
	if _, err := f.store.db.ExecContext(b.Context(), "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		s, err := Open(f.dbPath)
		if err != nil {
			b.Fatal(err)
		}
		if err := s.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkScaleAppendEvent(b *testing.B) {
	cloned, src := cloneScaleFixture(b)
	ctx := b.Context()
	payload := `{"tool":"read_file","path":"internal/store/jobs.go","lines":"1-120","summary":"loaded job query implementations and inspected index usage"}`
	b.ReportAllocs()
	for b.Loop() {
		if _, err := cloned.AppendEvent(ctx, src.hotJobID, "tool", payload); err != nil {
			b.Fatal(err)
		}
	}
}

func TestScaleDBSizeAfterSeedingAndArchiving(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "pearl.db")
	fixture, err := seedScaleStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer fixture.store.Close()

	seededBytes := fixture.seedBytes

	// Also record an open baseline (like an active change run) and complete it,
	// plus archive 500 completed jobs that carry transcripts & agent contexts.
	ctx := t.Context()
	var archivedCount int
	for i := range 250 {
		jid := fmt.Sprintf("scale-job-%04d", i*6)
		if i*6 < scaleArchivedJobs {
			continue
		}
		job, err := fixture.store.GetJob(ctx, jid)
		if err != nil {
			t.Fatal(err)
		}
		if job.Status == JobQueued || job.Status == JobRunning || job.ArchivedAt != nil {
			continue
		}
		if err := fixture.store.ArchiveJob(ctx, jid); err != nil {
			t.Fatalf("ArchiveJob(%s): %v", jid, err)
		}
		archivedCount++
	}
	if _, err := fixture.store.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	afterArchiveBytes := sqliteFilesTotalBytes(dbPath)

	// Record a usage check to make sure ResourceStatus matches seeded rows.
	status, err := fixture.store.ResourceStatus(ctx)
	if err != nil || status.Usage.Tokens <= 0 {
		t.Fatalf("ResourceStatus = %+v, err = %v", status, err)
	}

	t.Logf("scale DB size: seeded=%d bytes (%.2f MiB), after archiving %d jobs=%d bytes (%.2f MiB)",
		seededBytes, float64(seededBytes)/(1<<20),
		archivedCount, afterArchiveBytes, float64(afterArchiveBytes)/(1<<20),
	)
}

func explainQueryPlan(t *testing.T, state *Store, query string, args ...any) []string {
	t.Helper()
	rows, err := state.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN %s: %v", query, err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return details
}

func TestExplainHotQueryPlans(t *testing.T) {
	f := getScaleFixture(t)
	queries := []struct {
		name  string
		query string
		args  []any
	}{
		{
			name:  "ListJobSummaries",
			query: stmtSQL[stmtListJobSummaries],
			args:  []any{50, 0},
		},
		{
			name:  "ListJobsPage",
			query: stmtSQL[stmtListJobsPage],
			args:  []any{50, 200},
		},
		{
			name:  "ListArchivedJobSummaries",
			query: stmtSQL[stmtListArchivedJobSummaries],
			args:  []any{50},
		},
		{
			name:  "CountJobs",
			query: stmtSQL[stmtCountJobs],
			args:  []any{JobQueued},
		},
		{
			name:  "ListActiveJobs",
			query: stmtSQL[stmtListActiveJobs],
			args:  []any{maxActiveJobs, maxActiveJobs, maxActiveJobs, maxActiveJobs},
		},
		{
			name:  "EventsAfter",
			query: stmtSQL[stmtEventsAfter],
			args:  []any{f.hotJobID, f.afterSeq, 200},
		},
		{
			name:  "EventsOfTypeSparse",
			query: stmtSQL[stmtEventsOfTypeSparse],
			args:  []any{f.hotJobID, "status", maxEventsOfType},
		},
		{
			name:  "ListToolExecutions",
			query: stmtSQL[stmtListToolExecutions],
			args:  []any{f.hotJobID, maxToolExecutions},
		},
		{
			name:  "NextOpenChangeRun",
			query: stmtSQL[stmtNextOpenChangeRun],
		},
		{
			name:  "ListAutonomousJobs",
			query: stmtSQL[stmtListAutonomousJobs],
			args:  []any{f.hotSessionID},
		},
		{
			name:  "AutonomousStatusEvents",
			query: stmtSQL[stmtAutonomousStatusEvents],
			args:  []any{f.hotSessionID, maxAutonomousStatusEvents},
		},
		{
			name:  "AutonomousJobActivity",
			query: stmtSQL[stmtAutonomousJobActivity],
			args:  []any{f.hotSessionID},
		},
		{
			name:  "LatestAutonomousSession",
			query: stmtSQL[stmtLatestAutonomousSession],
		},
		{
			name:  "ListOpenAutonomousSessions",
			query: stmtSQL[stmtListOpenAutonomousSessions],
		},
		{
			name:  "ReadUsageGlobal",
			query: stmtSQL[stmtReadUsageByScope],
			args:  []any{""},
		},
		{
			name:  "ReadUsageSession",
			query: stmtSQL[stmtReadUsageByScope],
			args:  []any{f.hotSessionID},
		},
		{
			name:  "ClaimNextRunning",
			query: "SELECT j.workspace_root, j.use_worktree, COALESCE(aj.session_id, '') FROM jobs AS j LEFT JOIN autonomous_jobs AS aj ON aj.job_id = j.id WHERE j.status = ?",
			args:  []any{JobRunning},
		},
		{
			name:  "ClaimNextCandidates",
			query: "SELECT j.id, j.workspace_root, j.use_worktree, COALESCE(aj.session_id, '') FROM jobs AS j LEFT JOIN autonomous_jobs AS aj ON aj.job_id = j.id WHERE j.archived_at IS NULL AND j.status = ? ORDER BY j.created_at, j.id",
			args:  []any{JobQueued},
		},
		{
			name:  "MigrateStoredJobNames",
			query: "SELECT id, name FROM jobs WHERE name <> '' ORDER BY created_at",
		},
		{
			name:  "MigrateLegacyJobIDs",
			query: "SELECT id FROM jobs WHERE id GLOB 'job_*' ORDER BY created_at",
		},
		{
			name:  "MigrateErroredPending",
			query: "SELECT 1 FROM jobs WHERE status = 'pending' AND error <> '' AND finished_at IS NOT NULL AND archived_at IS NULL LIMIT 1",
		},
		{
			name:  "SetFolderWorkspace",
			query: "UPDATE jobs SET workspace_root = ? WHERE folder = ? AND folder <> '' AND status NOT IN (?, ?)",
			args:  []any{"/tmp/x", "folder-0", JobRunning, JobWaitingInput},
		},
	}
	for _, tc := range queries {
		plan := explainQueryPlan(t, f.store, tc.query, tc.args...)
		joined := strings.Join(plan, " | ")
		t.Logf("%-28s => %s", tc.name, joined)
		for _, step := range plan {
			// Full table scans on real tables appear as "SCAN <table>" without "USING".
			// Reading an already-indexed bounded subquery ("SCAN <subquery-name>") is expected
			// when aggregating a limited result set via group_concat.
			if strings.HasPrefix(step, "SCAN ") && !strings.Contains(step, "USING ") {
				target := strings.TrimPrefix(step, "SCAN ")
				if idx := strings.IndexByte(target, ' '); idx >= 0 {
					target = target[:idx]
				}
				switch target {
				case "jobs", "events", "tool_executions", "job_change_runs",
					"resource_usage", "autonomous_sessions", "autonomous_jobs",
					"autonomous_turns", "job_payloads", "capture", "j", "e", "ev":
					t.Errorf("hot query %s has unintended full table scan: %s (full plan: %s)", tc.name, step, joined)
				}
			}
		}
	}
}

func TestLegacyUpgradeAndCodecRoundTrip(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy-upgrade.db")

	// Simulate an older schema (user_version=0) with uncompressed JSON transcripts,
	// agent contexts, change reports, tool executions, events, and resource usage.
	legacy, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := legacy.CreateAutonomousSession(ctx, AutonomousConfig{
		Goal:          "upgrade test: multi-line\ngoal with émojis 🎯",
		WorkspaceRoot: t.TempDir(),
		MaxSubagents:  2,
	})
	if err != nil {
		t.Fatal(err)
	}
	job, err := legacy.CreateAutonomousJob(ctx, sess.ID, "prompt: with\ncolons: and UTF-8 日本語", "claude", "opus")
	if err != nil {
		t.Fatal(err)
	}
	rawTranscript := []byte(`[{"role":"user","content":"legacy uncompressed transcript"}]`)
	rawContext := []byte(`[{"role":"user","content":"legacy uncompressed context"}]`)
	rawReport := `{"changes":[{"path":"a.go","action":"modified","diff":"--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n"}]}`
	now := nowText()

	// Write raw legacy data directly into old columns and downgrade user_version=0.
	if _, err := legacy.db.ExecContext(ctx, `UPDATE jobs SET transcript = ?, agent_context = ? WHERE id = ?`, rawTranscript, rawContext, job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.db.ExecContext(ctx, `DELETE FROM job_payloads WHERE job_id = ?`, job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.db.ExecContext(ctx, `INSERT INTO job_change_runs(job_id, report, started_at, finished_at) VALUES (?, ?, ?, ?)`, job.ID, []byte(rawReport), now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.db.ExecContext(ctx, `INSERT INTO tool_executions(job_id, tool_call_id, tool_name, arguments, result, created_at) VALUES (?, 'legacy-call', 'shell', '{"cmd":"echo hi"}', '{"out":"hi"}', ?)`, job.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.db.ExecContext(ctx, `DELETE FROM resource_usage_totals`); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS resource_usage_ai`); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.db.ExecContext(ctx, `INSERT INTO resource_usage(job_id, session_id, tokens, cost_usd, created_at) VALUES (?, ?, 1234, 0.42, ?)`, job.ID, sess.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.db.ExecContext(ctx, `PRAGMA user_version = 0`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	// Re-open and verify seamless migration, backfilled usage totals, and mixed codec reads.
	upgraded, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen upgraded DB: %v", err)
	}
	defer upgraded.Close()

	// Verify guardrails remain enabled.
	var fk, sd int
	var jm string
	if err := upgraded.db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys=%d err=%v", fk, err)
	}
	if err := upgraded.db.QueryRowContext(ctx, "PRAGMA secure_delete").Scan(&sd); err != nil || sd != 1 {
		t.Fatalf("secure_delete=%d err=%v", sd, err)
	}
	if err := upgraded.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&jm); err != nil || !strings.EqualFold(jm, "wal") {
		t.Fatalf("journal_mode=%q err=%v", jm, err)
	}

	gotTr, err := upgraded.LoadTranscript(ctx, job.ID)
	if err != nil || string(gotTr) != string(rawTranscript) {
		t.Fatalf("legacy transcript = %q, err = %v", gotTr, err)
	}
	gotTrText, err := upgraded.LoadTranscriptText(ctx, job.ID)
	if err != nil || gotTrText != string(rawTranscript) {
		t.Fatalf("legacy transcript text = %q, err = %v", gotTrText, err)
	}
	gotCtx, err := upgraded.LoadAgentContext(ctx, job.ID)
	if err != nil || string(gotCtx) != string(rawContext) {
		t.Fatalf("legacy agent_context = %q, err = %v", gotCtx, err)
	}
	runs, err := upgraded.ListChangeRuns(ctx, job.ID)
	if err != nil || len(runs) != 1 || len(runs[0].Report.Changes) != 1 || runs[0].Report.Changes[0].Path != "a.go" {
		t.Fatalf("legacy change runs = %+v, err = %v", runs, err)
	}
	tools, err := upgraded.ListToolExecutions(ctx, job.ID)
	if err != nil || len(tools) != 1 || tools[0].Result != `{"out":"hi"}` {
		t.Fatalf("legacy tool executions = %+v, err = %v", tools, err)
	}
	status, err := upgraded.ResourceStatus(ctx)
	if err != nil || status.Usage.Tokens != 1234 {
		t.Fatalf("backfilled global usage = %+v, err = %v", status, err)
	}
	details, err := upgraded.AutonomousDetails(ctx, sess.ID)
	if err != nil || details.Usage.Tokens != 1234 || details.Session.Goal != sess.Goal || len(details.Jobs) != 1 || details.Jobs[0].Prompt != job.Prompt {
		t.Fatalf("upgraded AutonomousDetails = %+v, err = %v", details, err)
	}

	// Append a large compressed event (>256 bytes) and verify EventsAfter & activity decode it identically.
	longReasoning := "Investigating multi-byte UTF-8 café 日本語: " + strings.Repeat("detailed reasoning step with colons: and newlines\n", 15)
	if _, err := upgraded.AppendEvent(ctx, job.ID, "reasoning", longReasoning); err != nil {
		t.Fatal(err)
	}
	evs, err := upgraded.EventsAfter(ctx, job.ID, 0, 50)
	if err != nil || len(evs) < 2 || evs[len(evs)-1].Data != longReasoning {
		t.Fatalf("compressed event round-trip failed: len=%d err=%v", len(evs), err)
	}
	details, err = upgraded.AutonomousDetails(ctx, sess.ID)
	if err != nil || !strings.HasPrefix(details.JobActivity[job.ID], "thinking: Investigating multi-byte UTF-8 café 日本語: ") {
		t.Fatalf("compressed activity = %q, err = %v", details.JobActivity[job.ID], err)
	}

	// Claim, finish, and archive the legacy job, verifying transcript survives while agent_context is reclaimed.
	if _, found, err := upgraded.ClaimNextJob(ctx); err != nil || !found {
		t.Fatalf("claim upgraded job: found=%v err=%v", found, err)
	}
	if err := upgraded.FinishJob(ctx, job.ID, JobCompleted, "all good", ""); err != nil {
		t.Fatal(err)
	}
	if err := upgraded.ArchiveJob(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	gotTrAfterArchive, err := upgraded.LoadTranscript(ctx, job.ID)
	if err != nil || string(gotTrAfterArchive) != string(rawTranscript) {
		t.Fatalf("archived legacy transcript = %q, err = %v", gotTrAfterArchive, err)
	}
	gotCtxAfterArchive, err := upgraded.LoadAgentContext(ctx, job.ID)
	if err != nil || gotCtxAfterArchive != nil {
		t.Fatalf("archived agent_context = %q, err = %v; want nil", gotCtxAfterArchive, err)
	}
}
