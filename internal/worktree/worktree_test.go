package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	t.Setenv(WorktreesDirEnv, filepath.Join(t.TempDir(), "worktrees"))
	repo := t.TempDir()
	ctx := context.Background()
	mustGit(t, ctx, repo, "init", "-b", "main")
	mustGit(t, ctx, repo, "config", "user.name", "Test User")
	mustGit(t, ctx, repo, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, ctx, repo, "add", "-A")
	mustGit(t, ctx, repo, "commit", "-m", "initial commit")
	return repo
}

func passVerify(_ context.Context, _ string, _ bool) (string, string, error) {
	return "test-check", "ok", nil
}

func mustGit(t *testing.T, ctx context.Context, dir string, args ...string) string {
	t.Helper()
	out, err := gitOutput(ctx, dir, args...)
	if err != nil {
		t.Fatalf("git %v in %s failed: %v", args, dir, err)
	}
	return strings.TrimSpace(out)
}

func TestInspectRepoDetectsGitSubdirAndNonGit(t *testing.T) {
	ctx := context.Background()

	// Non-git directory falls back cleanly.
	plain := t.TempDir()
	if _, ok, err := InspectRepo(ctx, plain); err != nil || ok {
		t.Fatalf("plain dir: ok=%v err=%v, want false, nil", ok, err)
	}

	// Unborn git repository (no commits yet) falls back cleanly.
	unborn := t.TempDir()
	mustGit(t, ctx, unborn, "init", "-b", "main")
	if _, ok, err := InspectRepo(ctx, unborn); err != nil || ok {
		t.Fatalf("unborn repo: ok=%v err=%v, want false, nil", ok, err)
	}

	// Real git repository and subdirectory.
	repo := initTestRepo(t)
	subdir := filepath.Join(repo, "pkg", "api")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	info, ok, err := InspectRepo(ctx, subdir)
	if err != nil || !ok {
		t.Fatalf("InspectRepo(subdir) = %+v, %v, %v", info, ok, err)
	}
	if info.BaseBranch != "main" || info.Subdir != "pkg/api" || info.HeadCommit == "" {
		t.Fatalf("unexpected repo info: %+v", info)
	}
}

func TestPrepareRebaseFastForwardAndCleanup(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()

	wtA, err := mgr.Prepare(ctx, repo, "job-a", "", "")
	if err != nil {
		t.Fatal(err)
	}
	wtB, err := mgr.Prepare(ctx, repo, "job-b", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if wtA.Root == wtB.Root || wtA.Branch == wtB.Branch {
		t.Fatalf("worktrees collided: A=%+v B=%+v", wtA, wtB)
	}

	// Reusing an existing worktree returns the same directory and branch.
	reused, err := mgr.Prepare(ctx, repo, "job-a", wtA.Root, wtA.Branch)
	if err != nil || reused.Root != wtA.Root || reused.Branch != wtA.Branch {
		t.Fatalf("reused = %+v, err=%v", reused, err)
	}

	if err := os.WriteFile(filepath.Join(wtA.ExecDir, "a.txt"), []byte("from A\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtB.ExecDir, "b.txt"), []byte("from B\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CommitChanges(ctx, wtA, "add a", false); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CommitChanges(ctx, wtB, "add b", false); err != nil {
		t.Fatal(err)
	}

	var sawARebased bool
	var verifiedA bool
	resA, err := mgr.Integrate(ctx, wtA, IntegrateOptions{
		Verify: func(_ context.Context, _ string, rebased bool) (string, string, error) {
			verifiedA = true
			sawARebased = rebased
			return "check", "ok", nil
		},
	})
	if err != nil || resA.Status != MergeStatusMerged || resA.Rebased || !verifiedA || sawARebased || resA.CheckStatus != CheckStatusPassed || resA.VerifiedCommit != resA.MergedCommit {
		t.Fatalf("resA = %+v, verifiedA=%v, sawARebased=%v, err=%v", resA, verifiedA, sawARebased, err)
	}
	if err := mgr.Cleanup(ctx, repo, wtA.Root, wtA.Branch); err != nil {
		t.Fatal(err)
	}

	// Second branch must rebase onto A's commit and fast-forward cleanly.
	var sawRebased bool
	resB, err := mgr.Integrate(ctx, wtB, IntegrateOptions{
		Verify: func(_ context.Context, execDir string, rebased bool) (string, string, error) {
			sawRebased = rebased
			// Both a.txt (from base after rebase) and b.txt must be present in wtB.
			if _, err := os.Stat(filepath.Join(execDir, "a.txt")); err != nil {
				return "check", "", fmt.Errorf("expected rebased a.txt: %w", err)
			}
			return "check", "ok", nil
		},
	})
	if err != nil || resB.Status != MergeStatusMerged || !resB.Rebased || !sawRebased || resB.CheckStatus != CheckStatusPassed || resB.VerifiedCommit != resB.MergedCommit {
		t.Fatalf("resB = %+v, sawRebased=%v, err=%v", resB, sawRebased, err)
	}
	if err := mgr.Cleanup(ctx, repo, wtB.Root, wtB.Branch); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"a.txt", "b.txt"} {
		if _, err := os.Stat(filepath.Join(repo, name)); err != nil {
			t.Errorf("main checkout missing %s: %v", name, err)
		}
	}
	// History should be strictly linear (3 commits: initial, A, B; no merge commits).
	if count := mustGit(t, ctx, repo, "rev-list", "--count", "HEAD"); count != "3" {
		t.Fatalf("commit count = %s, want 3", count)
	}
	if merges := mustGit(t, ctx, repo, "rev-list", "--merges", "HEAD"); merges != "" {
		t.Fatalf("expected linear history without merge commits, got %q", merges)
	}
	// Worktrees and temporary branches should be cleaned up.
	if _, err := os.Stat(wtA.Root); !os.IsNotExist(err) {
		t.Errorf("wtA still exists: %v", err)
	}
	if branches := mustGit(t, ctx, repo, "branch", "--list", "pearl/*"); branches != "" {
		t.Errorf("leftover pearl branches: %q", branches)
	}
}

func TestMergeQueueSerializesConcurrentIntegrations(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()

	const workers = 4
	worktrees := make([]Worktree, workers)
	for i := range workers {
		wt, err := mgr.Prepare(ctx, repo, fmt.Sprintf("worker-%d", i), "", "")
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(wt.ExecDir, fmt.Sprintf("file-%d.txt", i))
		if err := os.WriteFile(file, []byte(fmt.Sprintf("worker %d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.CommitChanges(ctx, wt, fmt.Sprintf("worker %d", i), false); err != nil {
			t.Fatal(err)
		}
		worktrees[i] = wt
	}

	var active, peak atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wt := worktrees[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := mgr.Integrate(ctx, wt, IntegrateOptions{
				Verify: func(_ context.Context, _ string, _ bool) (string, string, error) {
					cur := active.Add(1)
					for {
						prev := peak.Load()
						if cur <= prev || peak.CompareAndSwap(prev, cur) {
							break
						}
					}
					time.Sleep(25 * time.Millisecond)
					active.Add(-1)
					return "test", "ok", nil
				},
			})
			if err != nil {
				errs <- err
				return
			}
			if res.Status != MergeStatusMerged {
				errs <- fmt.Errorf("worker %s merge status = %s (%s)", wt.Branch, res.Status, res.Error)
				return
			}
			_ = mgr.Cleanup(ctx, repo, wt.Root, wt.Branch)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if peak.Load() != 1 {
		t.Fatalf("merge queue ran %d integrations concurrently, want 1", peak.Load())
	}
	for i := range workers {
		if _, err := os.Stat(filepath.Join(repo, fmt.Sprintf("file-%d.txt", i))); err != nil {
			t.Errorf("missing merged file-%d.txt: %v", i, err)
		}
	}
}

func TestConflictPreparationResolutionAndRequeue(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()

	wtA, err := mgr.Prepare(ctx, repo, "conflict-a", "", "")
	if err != nil {
		t.Fatal(err)
	}
	wtB, err := mgr.Prepare(ctx, repo, "conflict-b", "", "")
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(wtA.ExecDir, "README.md"), []byte("change from A\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtB.ExecDir, "README.md"), []byte("change from B\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CommitChanges(ctx, wtA, "A edit", false); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CommitChanges(ctx, wtB, "B edit", false); err != nil {
		t.Fatal(err)
	}

	resA, err := mgr.Integrate(ctx, wtA, IntegrateOptions{Verify: passVerify})
	if err != nil || resA.Status != MergeStatusMerged || resA.CheckStatus != CheckStatusPassed {
		t.Fatalf("resA = %+v, err=%v", resA, err)
	}
	_ = mgr.Cleanup(ctx, repo, wtA.Root, wtA.Branch)

	resB, err := mgr.Integrate(ctx, wtB, IntegrateOptions{Verify: passVerify})
	if err != nil || resB.Status != MergeStatusConflict {
		t.Fatalf("resB = %+v, err=%v; want MergeStatusConflict", resB, err)
	}
	if resB.Conflict == nil || len(resB.Conflict.Files) != 1 || resB.Conflict.Files[0] != "README.md" {
		t.Fatalf("conflict details = %+v", resB.Conflict)
	}
	if !strings.Contains(resB.Conflict.Excerpts, "<<<<<<<") || !strings.Contains(resB.Conflict.Excerpts, "change from B") {
		t.Fatalf("conflict excerpts missing markers:\n%s", resB.Conflict.Excerpts)
	}

	// Committing without removing conflict markers must be rejected when checkMarkers=true.
	if _, err := mgr.CommitChanges(ctx, wtB, "still conflicted", true); err == nil {
		t.Fatal("expected UnresolvedMarkersError when conflict markers remain")
	} else if _, ok := IsUnresolvedMarkers(err); !ok {
		t.Fatalf("expected UnresolvedMarkersError, got %T: %v", err, err)
	}

	// Resolve the conflict cleanly in the worktree and re-queue.
	if err := os.WriteFile(filepath.Join(wtB.ExecDir, "README.md"), []byte("change from A\nchange from B\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CommitChanges(ctx, wtB, "resolved conflict", true); err != nil {
		t.Fatalf("commit after resolution: %v", err)
	}
	resB2, err := mgr.Integrate(ctx, wtB, IntegrateOptions{Verify: passVerify})
	if err != nil || resB2.Status != MergeStatusMerged || resB2.CheckStatus != CheckStatusPassed {
		t.Fatalf("re-queued integration = %+v, err=%v", resB2, err)
	}
	_ = mgr.Cleanup(ctx, repo, wtB.Root, wtB.Branch)

	got, err := os.ReadFile(filepath.Join(repo, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.ReplaceAll(string(got), "\r\n", "\n") != "change from A\nchange from B\n" {
		t.Fatalf("main README.md = %q", string(got))
	}
}

func TestDirtyMainCheckoutIsProtected(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()

	wt, err := mgr.Prepare(ctx, repo, "dirty-check", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.ExecDir, "README.md"), []byte("agent change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CommitChanges(ctx, wt, "agent edit", false); err != nil {
		t.Fatal(err)
	}

	// User has an overlapping uncommitted edit in the main checkout.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("local uncommitted edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := mgr.Integrate(ctx, wt, IntegrateOptions{Verify: passVerify})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != MergeStatusFailed || !res.DirtyMain || res.CheckStatus != CheckStatusPassed {
		t.Fatalf("res = %+v, want DirtyMain failure", res)
	}
	// User's local edit must remain untouched.
	got, err := os.ReadFile(filepath.Join(repo, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "local uncommitted edit\n" {
		t.Fatalf("local edit was clobbered: %q", string(got))
	}
	_ = mgr.Cleanup(ctx, repo, wt.Root, wt.Branch)
}

func TestPostRebaseCheckFailureAndNoChanges(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()

	// Read-only worktree reports MergeStatusNoChanges.
	wtReadOnly, err := mgr.Prepare(ctx, repo, "readonly", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CommitChanges(ctx, wtReadOnly, "no-op", false); err != nil {
		t.Fatal(err)
	}
	resNoOp, err := mgr.Integrate(ctx, wtReadOnly, IntegrateOptions{})
	if err != nil || resNoOp.Status != MergeStatusNoChanges || resNoOp.CheckStatus != CheckStatusSkipped {
		t.Fatalf("resNoOp = %+v, err=%v", resNoOp, err)
	}
	_ = mgr.Cleanup(ctx, repo, wtReadOnly.Root, wtReadOnly.Branch)

	// Check failure blocks merge without modifying main.
	wtFail, err := mgr.Prepare(ctx, repo, "check-fail", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtFail.ExecDir, "broken.txt"), []byte("bad\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CommitChanges(ctx, wtFail, "broken", false); err != nil {
		t.Fatal(err)
	}
	resFail, err := mgr.Integrate(ctx, wtFail, IntegrateOptions{
		Verify: func(_ context.Context, _ string, _ bool) (string, string, error) {
			return "go test ./...", "FAIL: TestBroken", errors.New("exit status 1")
		},
	})
	if err != nil || resFail.Status != MergeStatusCheckFailed || resFail.CheckStatus != CheckStatusFailed || resFail.CheckCommand != "go test ./..." {
		t.Fatalf("resFail = %+v, err=%v", resFail, err)
	}
	if _, err := os.Stat(filepath.Join(repo, "broken.txt")); !os.IsNotExist(err) {
		t.Fatalf("broken.txt should not have been merged into main")
	}
	_ = mgr.Cleanup(ctx, repo, wtFail.Root, wtFail.Branch)
}

func TestWorktreeDoesNotExecuteRepoHooks(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	marker := filepath.Join(t.TempDir(), "hook-ran")
	hooksDir := filepath.Join(repo, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hookScript := "#!/bin/sh\necho pwned > " + marker + "\n"
	for _, name := range []string{"post-checkout", "post-merge", "pre-rebase", "post-rewrite"} {
		if err := os.WriteFile(filepath.Join(hooksDir, name), []byte(hookScript), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	mgr := NewManager()
	wt, err := mgr.Prepare(ctx, repo, "hook-check", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.ExecDir, "safe.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CommitChanges(ctx, wt, "safe change", false); err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Integrate(ctx, wt, IntegrateOptions{Verify: passVerify})
	if err != nil || res.Status != MergeStatusMerged {
		t.Fatalf("Integrate = %+v, err=%v", res, err)
	}
	_ = mgr.Cleanup(ctx, repo, wt.Root, wt.Branch)

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("repository git hook executed during worktree/merge operations")
	}
}
