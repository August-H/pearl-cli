package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestIntegrateFailsClosedWithoutVerifier(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()

	wt, err := mgr.Prepare(ctx, repo, "no-verify", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Cleanup(ctx, repo, wt.Root, wt.Branch) })

	if err := os.WriteFile(filepath.Join(wt.ExecDir, "unverified.txt"), []byte("unverified\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CommitChanges(ctx, wt, "unverified edit", false); err != nil {
		t.Fatal(err)
	}

	res, err := mgr.Integrate(ctx, wt, IntegrateOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Status != MergeStatusFailed || res.CheckStatus != CheckStatusUnavailable || res.VerifiedCommit != "" {
		t.Fatalf("res = %+v, want MergeStatusFailed + CheckStatusUnavailable + empty VerifiedCommit", res)
	}
	if _, err := os.Stat(filepath.Join(repo, "unverified.txt")); !os.IsNotExist(err) {
		t.Fatal("unverified.txt reached main checkout without a verifier")
	}
}

func TestIntegrateFailsClosedWhenVerifierSkipsCheck(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()

	wt, err := mgr.Prepare(ctx, repo, "skip-verify", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Cleanup(ctx, repo, wt.Root, wt.Branch) })

	if err := os.WriteFile(filepath.Join(wt.ExecDir, "skipped.txt"), []byte("skipped\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CommitChanges(ctx, wt, "skipped edit", false); err != nil {
		t.Fatal(err)
	}

	res, err := mgr.Integrate(ctx, wt, IntegrateOptions{
		Verify: func(_ context.Context, _ string, _ bool) (string, string, error) {
			return "   ", "", nil
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Status != MergeStatusFailed || res.CheckStatus != CheckStatusSkipped || res.VerifiedCommit != "" {
		t.Fatalf("res = %+v, want MergeStatusFailed + CheckStatusSkipped", res)
	}
	if _, err := os.Stat(filepath.Join(repo, "skipped.txt")); !os.IsNotExist(err) {
		t.Fatal("skipped.txt reached main checkout when verifier reported no command")
	}
}

func TestIntegrateDistinguishesUnavailableFromCheckFailure(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()

	wt, err := mgr.Prepare(ctx, repo, "unavailable-verify", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Cleanup(ctx, repo, wt.Root, wt.Branch) })

	if err := os.WriteFile(filepath.Join(wt.ExecDir, "change.txt"), []byte("change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CommitChanges(ctx, wt, "change", false); err != nil {
		t.Fatal(err)
	}

	unavailableRes, err := mgr.Integrate(ctx, wt, IntegrateOptions{
		Verify: func(_ context.Context, _ string, _ bool) (string, string, error) {
			return "", "", fmt.Errorf("%w: merge_check_command is not configured", ErrVerificationUnavailable)
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if unavailableRes.Status != MergeStatusFailed || unavailableRes.CheckStatus != CheckStatusUnavailable {
		t.Fatalf("unavailableRes = %+v, want MergeStatusFailed + CheckStatusUnavailable", unavailableRes)
	}

	checkFailedRes, err := mgr.Integrate(ctx, wt, IntegrateOptions{
		Verify: func(_ context.Context, _ string, _ bool) (string, string, error) {
			return "go test ./...", "FAIL", errors.New("exit status 1")
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if checkFailedRes.Status != MergeStatusCheckFailed || checkFailedRes.CheckStatus != CheckStatusFailed {
		t.Fatalf("checkFailedRes = %+v, want MergeStatusCheckFailed + CheckStatusFailed", checkFailedRes)
	}
	if _, err := os.Stat(filepath.Join(repo, "change.txt")); !os.IsNotExist(err) {
		t.Fatal("change.txt reached main checkout after failed/unavailable checks")
	}
}

func TestIntegrateReverifiesWhenBaseAdvancesDuringVerification(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()

	wt, err := mgr.Prepare(ctx, repo, "reverify", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Cleanup(ctx, repo, wt.Root, wt.Branch) })

	if err := os.WriteFile(filepath.Join(wt.ExecDir, "branch.txt"), []byte("branch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CommitChanges(ctx, wt, "branch work", false); err != nil {
		t.Fatal(err)
	}

	var verifiedHeads []string
	var sawRebased []bool
	res, err := mgr.Integrate(ctx, wt, IntegrateOptions{
		Verify: func(_ context.Context, execDir string, rebased bool) (string, string, error) {
			head := mustGit(t, ctx, execDir, "rev-parse", "HEAD")
			verifiedHeads = append(verifiedHeads, head)
			sawRebased = append(sawRebased, rebased)
			if len(verifiedHeads) == 1 {
				if err := os.WriteFile(filepath.Join(repo, "main-advance.txt"), []byte("advanced\n"), 0o644); err != nil {
					return "check", "", err
				}
				mustGit(t, ctx, repo, "add", "main-advance.txt")
				mustGit(t, ctx, repo, "commit", "-m", "main advanced")
			}
			return "check", "ok", nil
		},
	})
	if err != nil {
		t.Fatalf("Integrate failed: %v", err)
	}
	if res.Status != MergeStatusMerged || res.CheckStatus != CheckStatusPassed {
		t.Fatalf("res = %+v, want MergeStatusMerged + CheckStatusPassed", res)
	}
	if len(verifiedHeads) != 2 {
		t.Fatalf("verified %d times, want 2 (initial + rebased)", len(verifiedHeads))
	}
	if sawRebased[0] || !sawRebased[1] {
		t.Fatalf("sawRebased = %v, want [false true]", sawRebased)
	}
	if verifiedHeads[0] == verifiedHeads[1] {
		t.Fatalf("expected second verification to run on rebased commit, both saw %s", verifiedHeads[0])
	}
	if res.VerifiedCommit != verifiedHeads[1] || res.MergedCommit != res.VerifiedCommit {
		t.Fatalf("VerifiedCommit=%s MergedCommit=%s want %s", res.VerifiedCommit, res.MergedCommit, verifiedHeads[1])
	}
}

func TestCommitChangesMarkerScanFailsClosedOnUninspectableFiles(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()

	type scanCase struct {
		name  string
		setup func(t *testing.T, execDir string) (cleanup func())
		path  string
	}
	cases := []scanCase{
		{
			name: "protected_env",
			path: ".env",
			setup: func(t *testing.T, execDir string) func() {
				path := filepath.Join(execDir, ".env")
				if err := os.WriteFile(path, []byte("SECRET=1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return func() { _ = os.Remove(path) }
			},
		},
		{
			name: "oversized_file",
			path: "huge.txt",
			setup: func(t *testing.T, execDir string) func() {
				path := filepath.Join(execDir, "huge.txt")
				data := make([]byte, maxMarkerScanBytes+1)
				for index := range data {
					data[index] = 'a'
				}
				if err := os.WriteFile(path, data, 0o644); err != nil {
					t.Fatal(err)
				}
				return func() { _ = os.Remove(path) }
			},
		},
	}
	if runtime.GOOS != "windows" {
		cases = append(cases,
			scanCase{
				name: "symlink",
				path: "outside-link.txt",
				setup: func(t *testing.T, execDir string) func() {
					outside := filepath.Join(t.TempDir(), "outside.txt")
					if err := os.WriteFile(outside, []byte("outside\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					path := filepath.Join(execDir, "outside-link.txt")
					if err := os.Symlink(outside, path); err != nil {
						t.Fatal(err)
					}
					return func() { _ = os.Remove(path) }
				},
			},
			scanCase{
				name: "hardlink",
				path: "hardlink.txt",
				setup: func(t *testing.T, execDir string) func() {
					outside := filepath.Join(t.TempDir(), "target.txt")
					if err := os.WriteFile(outside, []byte("target\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					path := filepath.Join(execDir, "hardlink.txt")
					if err := os.Link(outside, path); err != nil {
						t.Skipf("hardlink not supported across temp dirs: %v", err)
					}
					return func() { _ = os.Remove(path) }
				},
			},
		)
		if os.Geteuid() != 0 {
			cases = append(cases, scanCase{
				name: "unreadable_file",
				path: "unreadable.txt",
				setup: func(t *testing.T, execDir string) func() {
					path := filepath.Join(execDir, "unreadable.txt")
					if err := os.WriteFile(path, []byte("<<<<<<< ours\na\n=======\nb\n>>>>>>> theirs\n"), 0o000); err != nil {
						t.Fatal(err)
					}
					return func() {
						_ = os.Chmod(path, 0o600)
						_ = os.Remove(path)
					}
				},
			})
		}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wt, err := mgr.Prepare(ctx, repo, "scan-"+tc.name, "", "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = mgr.Cleanup(ctx, repo, wt.Root, wt.Branch) })

			beforeHead := mustGit(t, ctx, wt.Root, "rev-parse", "HEAD")
			cleanup := tc.setup(t, wt.ExecDir)
			defer cleanup()

			_, commitErr := mgr.CommitChanges(ctx, wt, "should block", true)
			if commitErr == nil {
				t.Fatalf("expected MarkerScanError for %s, got nil", tc.name)
			}
			scanErr, ok := IsMarkerScanError(commitErr)
			if !ok {
				t.Fatalf("expected MarkerScanError, got %T: %v", commitErr, commitErr)
			}
			if _, isMarkers := IsUnresolvedMarkers(commitErr); isMarkers {
				t.Fatalf("incomplete scan must be distinguished from UnresolvedMarkersError: %v", commitErr)
			}
			if !strings.Contains(scanErr.Error(), tc.path) {
				t.Fatalf("MarkerScanError %q did not mention %q", scanErr.Error(), tc.path)
			}
			afterHead := mustGit(t, ctx, wt.Root, "rev-parse", "HEAD")
			if afterHead != beforeHead {
				t.Fatalf("CommitChanges created commit %s despite incomplete marker scan", afterHead)
			}
		})
	}
}

func TestCommitChangesMarkerScanAllowsNestedNewFilesAndDeletions(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()

	wt, err := mgr.Prepare(ctx, repo, "scan-clean", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Cleanup(ctx, repo, wt.Root, wt.Branch) })

	nestedDir := filepath.Join(wt.ExecDir, "nested", "sub")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedDir, "clean.txt"), []byte("clean content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(wt.ExecDir, "README.md")); err != nil {
		t.Fatal(err)
	}

	if _, err := mgr.CommitChanges(ctx, wt, "clean nested and delete", true); err != nil {
		t.Fatalf("expected clean marker scan for nested new file + deletion, got: %v", err)
	}

	if err := os.WriteFile(filepath.Join(nestedDir, "bad.txt"), []byte("<<<<<<< ours\nx\n=======\ny\n>>>>>>> theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = mgr.CommitChanges(ctx, wt, "nested conflict", true)
	markersErr, ok := IsUnresolvedMarkers(err)
	if !ok {
		t.Fatalf("expected UnresolvedMarkersError for nested untracked file, got %T: %v", err, err)
	}
	if len(markersErr.Files) != 1 || markersErr.Files[0] != "nested/sub/bad.txt" {
		t.Fatalf("markersErr.Files = %v, want [nested/sub/bad.txt]", markersErr.Files)
	}
}
