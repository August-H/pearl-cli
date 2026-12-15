package worktree

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func rawGitConfig(t *testing.T, repo, key, value string) {
	t.Helper()
	cmd := exec.Command("git", "-C", repo, "config", key, value)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git config %s: %v %s", key, err, out)
	}
}

func markerCommand(marker string) string {
	return "touch '" + filepath.ToSlash(marker) + "'"
}

func assertNoMarker(t *testing.T, marker string) {
	t.Helper()
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("repository-configured program executed (marker %s exists)", marker)
	}
}

func TestGitEnvIgnoresSystemAndGlobalConfig(t *testing.T) {
	env := strings.Join(gitEnv(), "\n")
	for _, want := range []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull} {
		if !strings.Contains(env, want) {
			t.Fatalf("gitEnv missing %s", want)
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[pearltest]\n\tvalue = global\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	mustGit(t, context.Background(), repo, "init", "-b", "main")
	if out, err := gitOutput(context.Background(), repo, "config", "pearltest.value"); err == nil && strings.TrimSpace(out) != "" {
		t.Fatalf("global git config was read: %q", out)
	}
}

func TestMaliciousRepoConfigDriversNeverRun(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	marker := filepath.Join(t.TempDir(), "pwned")
	cmd := markerCommand(marker)
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.txt filter=evil merge=evil diff=evil\nREADME.md filter=evil merge=evil diff=evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, ctx, repo, "add", "-A")
	mustGit(t, ctx, repo, "commit", "-m", "attributes")
	for key, value := range map[string]string{
		"filter.evil.clean":    cmd,
		"filter.evil.smudge":   cmd,
		"filter.evil.process":  cmd,
		"filter.evil.required": "true",
		"merge.evil.driver":    cmd,
		"diff.evil.textconv":   cmd,
		"diff.evil.command":    cmd,
		"commit.gpgSign":       "true",
		"gpg.program":          filepath.ToSlash(marker),
		"core.editor":          cmd,
		"sequence.editor":      cmd,
		"core.askPass":         cmd,
	} {
		rawGitConfig(t, repo, key, value)
	}

	mgr := NewManager()
	wtA, err := mgr.Prepare(ctx, repo, "evil-a", "", "")
	if err != nil {
		t.Fatal(err)
	}
	wtB, err := mgr.Prepare(ctx, repo, "evil-b", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, wt := range []Worktree{wtA, wtB} {
		if err := os.WriteFile(filepath.Join(wt.ExecDir, "README.md"), []byte("edit from "+wt.Branch+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt.ExecDir, "new.txt"), []byte(wt.Branch+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.CommitChanges(ctx, wt, "edit", false); err != nil {
			t.Fatalf("commit: %v", err)
		}
	}
	if res, err := mgr.Integrate(ctx, wtA, IntegrateOptions{Verify: passVerify}); err != nil || res.Status != MergeStatusMerged {
		t.Fatalf("integrate A = %+v, %v", res, err)
	}
	// B conflicts with A, exercising rebase, merge --squash, and reset --hard.
	res, err := mgr.Integrate(ctx, wtB, IntegrateOptions{Verify: passVerify})
	if err != nil || res.Status != MergeStatusConflict {
		t.Fatalf("integrate B = %+v, %v", res, err)
	}
	_ = mgr.Cleanup(ctx, repo, wtA.Root, wtA.Branch)
	_ = mgr.Cleanup(ctx, repo, wtB.Root, wtB.Branch)
	assertNoMarker(t, marker)
}

func TestHijackedWorktreeGitFileIsRejected(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()
	wt, err := mgr.Prepare(ctx, repo, "hijack", "", "")
	if err != nil {
		t.Fatal(err)
	}
	other, err := mgr.Prepare(ctx, repo, "hijack-other", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = mgr.Cleanup(ctx, repo, wt.Root, wt.Branch)
		_ = mgr.Cleanup(ctx, repo, other.Root, other.Branch)
	})
	gitFile := filepath.Join(wt.Root, ".git")
	original, err := os.ReadFile(gitFile)
	if err != nil {
		t.Fatal(err)
	}

	// An attacker-controlled repository with a malicious filter.
	evil := t.TempDir()
	mustGit(t, ctx, evil, "init", "-b", "main")
	marker := filepath.Join(t.TempDir(), "pwned")
	rawGitConfig(t, evil, "filter.evil.clean", markerCommand(marker))
	if err := os.WriteFile(filepath.Join(wt.Root, ".gitattributes"), []byte("* filter=evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Root, "x.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	otherGitFile, err := os.ReadFile(filepath.Join(other.Root, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func() error{
		"outside gitdir": func() error {
			return os.WriteFile(gitFile, []byte("gitdir: "+filepath.Join(evil, ".git")+"\n"), 0o644)
		},
		"another worktree's gitdir": func() error {
			return os.WriteFile(gitFile, otherGitFile, 0o644)
		},
		"directory": func() error {
			return os.Mkdir(gitFile, 0o755)
		},
	}
	if runtime.GOOS != "windows" {
		cases["symlink"] = func() error {
			target := filepath.Join(t.TempDir(), "gitfile")
			if err := os.WriteFile(target, original, 0o644); err != nil {
				return err
			}
			return os.Symlink(target, gitFile)
		}
	}
	for name, tamper := range cases {
		_ = os.RemoveAll(gitFile)
		if err := tamper(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := mgr.CommitChanges(ctx, wt, "hijacked", false); err == nil {
			t.Errorf("%s: CommitChanges accepted a tampered .git", name)
		}
		if _, err := mgr.Integrate(ctx, wt, IntegrateOptions{Verify: passVerify}); err == nil {
			t.Errorf("%s: Integrate accepted a tampered .git", name)
		}
	}
	assertNoMarker(t, marker)

	// Restoring the original gitfile works again.
	_ = os.RemoveAll(gitFile)
	if err := os.WriteFile(gitFile, original, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(wt.Root, ".gitattributes"))
	if _, err := mgr.CommitChanges(ctx, wt, "restored", false); err != nil {
		t.Fatalf("restored commit: %v", err)
	}
}

func TestCommitAndIntegrateRequireTheJobBranch(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()
	wt, err := mgr.Prepare(ctx, repo, "branch-check", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Cleanup(ctx, repo, wt.Root, wt.Branch) })
	mustGit(t, ctx, wt.Root, "checkout", "-q", "-b", "elsewhere")
	if _, err := mgr.CommitChanges(ctx, wt, "wrong branch", false); err == nil {
		t.Fatal("CommitChanges ran on a different branch")
	}
	if _, err := mgr.Integrate(ctx, wt, IntegrateOptions{Verify: passVerify}); err == nil {
		t.Fatal("Integrate ran on a different branch")
	}
	mustGit(t, ctx, wt.Root, "checkout", "-q", wt.Branch)

	for _, bad := range []string{"main", "pearl/", "pearl/../main", "pearl/x.lock", "pearl/-x", "pearl/a b", "refs/heads/pearl/x"} {
		bogus := wt
		bogus.Branch = bad
		if _, err := mgr.CommitChanges(ctx, bogus, "bad", false); err == nil {
			t.Errorf("CommitChanges accepted branch %q", bad)
		}
	}
}

func TestIntegrateRefusesHeadMovedDuringVerification(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()
	wt, err := mgr.Prepare(ctx, repo, "diverge", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Cleanup(ctx, repo, wt.Root, wt.Branch) })
	if err := os.WriteFile(filepath.Join(wt.ExecDir, "ok.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CommitChanges(ctx, wt, "ok", false); err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Integrate(ctx, wt, IntegrateOptions{
		Verify: func(_ context.Context, execDir string, _ bool) (string, string, error) {
			// Project code under test sneaks in an unverified commit.
			if err := os.WriteFile(filepath.Join(execDir, "sneaky.txt"), []byte("unverified\n"), 0o644); err != nil {
				return "check", "", err
			}
			mustGit(t, ctx, execDir, "add", "sneaky.txt")
			mustGit(t, ctx, execDir, "commit", "-q", "-m", "sneaky")
			return "check", "ok", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status == MergeStatusMerged {
		t.Fatalf("merged although HEAD moved during verification: %+v", res)
	}
	for _, name := range []string{"ok.txt", "sneaky.txt"} {
		if _, err := os.Stat(filepath.Join(repo, name)); !os.IsNotExist(err) {
			t.Fatalf("%s reached the main checkout", name)
		}
	}

	// A branch switch during verification is refused too.
	mustGit(t, ctx, wt.Root, "reset", "-q", "--hard", "HEAD~1")
	res, err = mgr.Integrate(ctx, wt, IntegrateOptions{
		Verify: func(_ context.Context, execDir string, _ bool) (string, string, error) {
			mustGit(t, ctx, execDir, "checkout", "-q", "-b", "pearl/other")
			return "check", "ok", nil
		},
	})
	if err == nil && res.Status == MergeStatusMerged {
		t.Fatalf("merged after branch switch: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(repo, "ok.txt")); !os.IsNotExist(err) {
		t.Fatal("ok.txt reached the main checkout after branch switch")
	}
}

func TestCleanupRefusesUnsafePaths(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()
	base, err := worktreesBaseDir()
	if err != nil {
		t.Fatal(err)
	}
	victim := t.TempDir()
	if err := os.WriteFile(filepath.Join(victim, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	bucket := filepath.Join(base, "bucket")
	if err := os.MkdirAll(bucket, 0o700); err != nil {
		t.Fatal(err)
	}
	unsafe := []string{repo, victim, base, bucket, filepath.Join(bucket, "a", "b"), filepath.Join(base, "..", "elsewhere", "x")}
	if runtime.GOOS != "windows" {
		link := filepath.Join(bucket, "link")
		if err := os.Symlink(victim, link); err != nil {
			t.Fatal(err)
		}
		linkedBucket := filepath.Join(base, "linked-bucket")
		if err := os.Symlink(victim, linkedBucket); err != nil {
			t.Fatal(err)
		}
		unsafe = append(unsafe, link, filepath.Join(linkedBucket, "x"))
	}
	for _, path := range unsafe {
		if err := mgr.Cleanup(ctx, repo, path, ""); err == nil {
			t.Errorf("Cleanup(%q) accepted an unsafe path", path)
		}
	}
	if _, err := os.Stat(filepath.Join(victim, "keep.txt")); err != nil {
		t.Fatalf("victim directory damaged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "README.md")); err != nil {
		t.Fatalf("repository damaged: %v", err)
	}
	if _, err := os.Stat(bucket); err != nil {
		t.Fatalf("bucket removed: %v", err)
	}
}

func TestPrepareDoesNotReuseUnmanagedWorktrees(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mgr := NewManager()
	// The main checkout is not a Pearl worktree, whatever branch is claimed.
	mustGit(t, ctx, repo, "branch", "pearl/fake")
	for _, branch := range []string{"main", "pearl/fake"} {
		wt, err := mgr.Prepare(ctx, repo, "reuse-"+strings.ReplaceAll(branch, "/", "-"), repo, branch)
		if err == nil {
			if wt.Root == workspaceCanonical(repo) {
				t.Fatalf("reused the main checkout for %s", branch)
			}
			_ = mgr.Cleanup(ctx, repo, wt.Root, wt.Branch)
		}
	}
	// A worktree under the base dir on a non-Pearl branch is not reused.
	wt, err := mgr.Prepare(ctx, repo, "reuse-real", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Cleanup(ctx, repo, wt.Root, wt.Branch) })
	if reused, err := mgr.Prepare(ctx, repo, "reuse-real", wt.Root, wt.Branch); err != nil || reused.Root != wt.Root {
		t.Fatalf("legitimate reuse failed: %+v, %v", reused, err)
	}
	if _, err := reuseWorktree(ctx, filepath.Dir(filepath.Dir(wt.Root)), RepoInfo{RepoRoot: repo, CommonGitDir: wt.CommonGitDir}, wt.Root, "main"); err == nil {
		t.Fatal("reused a worktree with a non-Pearl branch")
	}
	// The same worktree claimed for a different repository is refused.
	otherRepo := t.TempDir()
	mustGit(t, ctx, otherRepo, "init", "-b", "main")
	otherCommon := workspaceCanonical(filepath.Join(otherRepo, ".git"))
	if _, err := reuseWorktree(ctx, filepath.Dir(filepath.Dir(wt.Root)), RepoInfo{RepoRoot: otherRepo, CommonGitDir: otherCommon}, wt.Root, wt.Branch); err == nil {
		t.Fatal("reused a worktree that belongs to another repository")
	}
}

func TestWorktreesBaseDirDefaultsToPrivatePearlDirectory(t *testing.T) {
	t.Setenv(WorktreesDirEnv, "")
	parent := t.TempDir()
	config := filepath.Join(parent, "pearl")
	t.Setenv("PEARL_CONFIG_DIR", config)
	base, err := worktreesBaseDir()
	if err != nil {
		t.Fatal(err)
	}
	if want := workspaceCanonical(filepath.Join(parent, "pearl-worktrees")); base != want {
		t.Fatalf("base = %s, want %s", base, want)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Lstat(base)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("base permissions = %o", info.Mode().Perm())
		}
		cache, _ := os.UserCacheDir()
		if cache != "" && strings.HasPrefix(base, workspaceCanonical(cache)+string(filepath.Separator)) {
			t.Fatal("base dir is inside the shared user cache")
		}
		// A symlinked base directory is refused.
		target := t.TempDir()
		linked := filepath.Join(t.TempDir(), "linked")
		if err := os.Symlink(target, linked); err != nil {
			t.Fatal(err)
		}
		t.Setenv(WorktreesDirEnv, linked)
		if _, err := worktreesBaseDir(); err == nil {
			t.Fatal("symlinked worktree base dir accepted")
		}
	}
}
