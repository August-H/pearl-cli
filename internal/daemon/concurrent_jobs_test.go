package daemon

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
)

// Hold all runners at a barrier so both the initial captures and the final
// comparisons come in bursts. No provider subprocesses or credentials needed.
func parallelJobBatch(t testing.TB, count, files int) func() {
	t.Helper()
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	state, err := store.Open(filepath.Join(t.TempDir(), "pearl.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { state.Close() })
	ctx := t.Context()
	if err := state.SetResourceLimits(ctx, store.ResourceLimits{MaxConcurrency: count, MaxSessionJobs: math.MaxInt}); err != nil {
		t.Fatal(err)
	}
	sessions := make([]string, count)
	var data []byte
	if files > 0 {
		data = bytes.Repeat([]byte("some file contents for snapshot\n"), 16384) // 512 KiB
	}
	for i := range sessions {
		root := t.TempDir()
		for f := range files {
			if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("%d.txt", f)), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		session, err := state.CreateAutonomousSession(ctx, store.AutonomousConfig{Goal: "edit", WorkspaceRoot: root})
		if err != nil {
			t.Fatal(err)
		}
		sessions[i] = session.ID
	}
	return func() {
		t.Helper()
		batch, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var started atomic.Int32
		ready := make(chan struct{})
		runner := &childRunner{answer: func(job store.Job) (string, error) {
			if int(started.Add(1)) == count {
				close(ready)
			}
			select {
			case <-ready:
			case <-batch.Done():
				return "", batch.Err()
			}
			return "done", os.WriteFile(filepath.Join(job.WorkspaceRoot, "result.txt"), []byte(job.ID+"\n"), 0o600)
		}}
		manager := NewManager(state, runner)
		jobs := make([]store.Job, count)
		for i, session := range sessions {
			if _, err := state.CreateAutonomousJob(batch, session, "edit", "", ""); err != nil {
				t.Fatal(err)
			}
			job, ok, err := state.ClaimNextJob(batch)
			if err != nil || !ok {
				t.Fatalf("claim %d: found %v, err %v", i, ok, err)
			}
			jobs[i] = job
		}
		var wg sync.WaitGroup
		for _, job := range jobs {
			wg.Go(func() { manager.runJob(batch, job) })
		}
		wg.Wait()
		for _, job := range jobs {
			status, err := state.JobStatus(ctx, job.ID)
			if err != nil || status != store.JobCompleted {
				t.Fatalf("job %s: status %q, err %v", job.ID, status, err)
			}
			runs, err := state.ListChangeRuns(ctx, job.ID)
			if err != nil || len(runs) != 1 || len(runs[0].Report.Changes) != 1 ||
				!strings.Contains(runs[0].Report.Changes[0].Diff, "+"+job.ID+"\n") {
				t.Fatalf("job %s: reports %+v, err %v", job.ID, runs, err)
			}
		}
	}
}

func TestParallelJobsCaptureIndependentChanges(t *testing.T) {
	parallelJobBatch(t, 6, 0)()
}

// For peak RSS, run each sub-benchmark in a fresh test process with -benchtime=1x.
func BenchmarkParallelJobs(b *testing.B) {
	for _, count := range []int{1, 6} {
		b.Run(fmt.Sprintf("jobs=%d", count), func(b *testing.B) {
			batch := parallelJobBatch(b, count, 32)
			b.ReportAllocs()
			for b.Loop() {
				batch()
			}
		})
	}
}
