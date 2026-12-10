// Package worktree isolates concurrent Pearl jobs in per-job Git worktrees
// and integrates finished branches through a serialized rebase-and-test merge queue.
package worktree

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/August-H/pearl-cli/internal/workspacepath"
)

const (
	// WorktreesDirEnv overrides where Pearl creates Git worktrees.
	WorktreesDirEnv = "PEARL_WORKTREES_DIR"
	branchPrefix    = "pearl/"

	gitCommandTimeout = 30 * time.Second
)

// RepoInfo describes the Git repository containing a workspace directory.
type RepoInfo struct {
	RepoRoot     string
	CommonGitDir string
	Subdir       string
	BaseBranch   string
	HeadCommit   string
}

// Worktree describes an isolated Git worktree checked out for one job.
type Worktree struct {
	RepoRoot     string
	CommonGitDir string
	Root         string
	ExecDir      string
	Branch       string
	BaseBranch   string
	BaseCommit   string
}

// Manager coordinates per-repository Git worktree operations and the serialized
// merge queue so parallel jobs never race on Git metadata or base branch updates.
type Manager struct {
	mu         sync.Mutex
	repoLocks  map[string]*sync.Mutex
	mergeLocks map[string]chan struct{}
}

func NewManager() *Manager {
	return &Manager{
		repoLocks:  make(map[string]*sync.Mutex),
		mergeLocks: make(map[string]chan struct{}),
	}
}

func (m *Manager) repoLock(commonGitDir string) *sync.Mutex {
	key := workspacepath.CanonicalPath(commonGitDir)
	m.mu.Lock()
	defer m.mu.Unlock()
	lock, ok := m.repoLocks[key]
	if !ok {
		lock = &sync.Mutex{}
		m.repoLocks[key] = lock
	}
	return lock
}

func (m *Manager) acquireMergeLock(ctx context.Context, commonGitDir string) (func(), error) {
	key := workspacepath.CanonicalPath(commonGitDir)
	m.mu.Lock()
	sem, ok := m.mergeLocks[key]
	if !ok {
		sem = make(chan struct{}, 1)
		m.mergeLocks[key] = sem
	}
	m.mu.Unlock()

	select {
	case sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-sem })
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// InspectRepo checks whether directory is inside a Git repository with at least
// one commit. Non-Git directories, missing Git binaries, and unborn repositories
// return (RepoInfo{}, false, nil) so callers can fall back to workspace locking.
func InspectRepo(ctx context.Context, directory string) (RepoInfo, bool, error) {
	if strings.TrimSpace(directory) == "" {
		return RepoInfo{}, false, nil
	}
	if _, err := exec.LookPath("git"); err != nil {
		return RepoInfo{}, false, nil
	}
	topOut, err := gitOutput(ctx, directory, "rev-parse", "--show-toplevel")
	if err != nil {
		return RepoInfo{}, false, nil
	}
	repoRoot := workspacepath.CanonicalPath(strings.TrimSpace(topOut))
	if repoRoot == "" {
		return RepoInfo{}, false, nil
	}
	headOut, err := gitOutput(ctx, directory, "rev-parse", "--verify", "HEAD")
	if err != nil {
		// Unborn repository (no commits yet): worktrees cannot be branched from HEAD.
		return RepoInfo{}, false, nil
	}
	headCommit := strings.TrimSpace(headOut)
	commonOut, err := gitOutput(ctx, directory, "rev-parse", "--git-common-dir")
	if err != nil {
		return RepoInfo{}, false, err
	}
	commonDir := strings.TrimSpace(commonOut)
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(directory, commonDir)
	}
	commonDir = workspacepath.CanonicalPath(commonDir)

	prefixOut, err := gitOutput(ctx, directory, "rev-parse", "--show-prefix")
	if err != nil {
		return RepoInfo{}, false, err
	}
	subdir := strings.Trim(strings.TrimSpace(prefixOut), "/")

	branchOut, _ := gitOutput(ctx, directory, "symbolic-ref", "--quiet", "--short", "HEAD")
	return RepoInfo{
		RepoRoot:     repoRoot,
		CommonGitDir: commonDir,
		Subdir:       subdir,
		BaseBranch:   strings.TrimSpace(branchOut),
		HeadCommit:   headCommit,
	}, true, nil
}

// Prepare creates or reuses an isolated Git worktree and branch for jobID.
func (m *Manager) Prepare(
	ctx context.Context,
	workspaceRoot, jobID, existingRoot, existingBranch string,
) (Worktree, error) {
	repo, ok, err := InspectRepo(ctx, workspaceRoot)
	if err != nil {
		return Worktree{}, err
	}
	if !ok {
		return Worktree{}, errors.New("workspace is not a Git repository with commits")
	}

	lock := m.repoLock(repo.CommonGitDir)
	lock.Lock()
	defer lock.Unlock()

	// Reuse an existing worktree when resuming from waiting_input or retrying.
	if existingRoot != "" && existingBranch != "" {
		if info, statErr := os.Stat(existingRoot); statErr == nil && info.IsDir() {
			if branch, bErr := gitOutput(ctx, existingRoot, "symbolic-ref", "--quiet", "--short", "HEAD"); bErr == nil &&
				strings.TrimSpace(branch) == existingBranch {
				execDir := existingRoot
				if repo.Subdir != "" {
					execDir = filepath.Join(existingRoot, filepath.FromSlash(repo.Subdir))
				}
				return Worktree{
					RepoRoot:     repo.RepoRoot,
					CommonGitDir: repo.CommonGitDir,
					Root:         workspacepath.CanonicalPath(existingRoot),
					ExecDir:      workspacepath.CanonicalPath(execDir),
					Branch:       existingBranch,
					BaseBranch:   repo.BaseBranch,
					BaseCommit:   repo.HeadCommit,
				}, nil
			}
		}
	}

	// Prune stale worktree entries left behind by manual deletion or crashes.
	_, _ = gitOutput(ctx, repo.RepoRoot, "worktree", "prune")

	baseDir, err := worktreesBaseDir()
	if err != nil {
		return Worktree{}, err
	}
	slug := safeIdentifier(jobID)
	branch := branchPrefix + slug
	if existingBranch != "" && strings.HasPrefix(existingBranch, branchPrefix) {
		branch = existingBranch
	}
	repoBucket := shortHash(repo.CommonGitDir)
	wtRoot := filepath.Join(baseDir, repoBucket, slug)
	if err := os.MkdirAll(filepath.Dir(wtRoot), 0o700); err != nil {
		return Worktree{}, fmt.Errorf("create worktree parent directory: %w", err)
	}
	// If a stale directory exists at wtRoot that is no longer a registered worktree,
	// clear it before adding a fresh worktree.
	if _, statErr := os.Stat(wtRoot); statErr == nil {
		_, _ = gitOutput(ctx, repo.RepoRoot, "worktree", "remove", "--force", wtRoot)
		_ = os.RemoveAll(wtRoot)
		_, _ = gitOutput(ctx, repo.RepoRoot, "worktree", "prune")
	}

	// Re-read HEAD inside the repo lock so the branch starts from the latest commit.
	headOut, err := gitOutput(ctx, repo.RepoRoot, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return Worktree{}, fmt.Errorf("read repository HEAD: %w", err)
	}
	headCommit := strings.TrimSpace(headOut)
	branchOut, _ := gitOutput(ctx, repo.RepoRoot, "symbolic-ref", "--quiet", "--short", "HEAD")
	baseBranch := strings.TrimSpace(branchOut)

	branchExists := gitRun(ctx, repo.RepoRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch) == nil
	if branchExists {
		if _, err := gitOutput(ctx, repo.RepoRoot, "worktree", "add", wtRoot, branch); err != nil {
			return Worktree{}, fmt.Errorf("attach worktree for branch %s: %w", branch, err)
		}
	} else {
		if _, err := gitOutput(ctx, repo.RepoRoot, "worktree", "add", "-b", branch, wtRoot, headCommit); err != nil {
			return Worktree{}, fmt.Errorf("create worktree on branch %s: %w", branch, err)
		}
	}

	wtRoot = workspacepath.CanonicalPath(wtRoot)
	execDir := wtRoot
	if repo.Subdir != "" {
		execDir = filepath.Join(wtRoot, filepath.FromSlash(repo.Subdir))
		if _, err := os.Stat(execDir); err != nil {
			_ = m.cleanupLocked(ctx, repo.RepoRoot, wtRoot, branch)
			return Worktree{}, fmt.Errorf("worktree subdirectory %q is missing: %w", repo.Subdir, err)
		}
	}
	return Worktree{
		RepoRoot:     repo.RepoRoot,
		CommonGitDir: repo.CommonGitDir,
		Root:         wtRoot,
		ExecDir:      workspacepath.CanonicalPath(execDir),
		Branch:       branch,
		BaseBranch:   baseBranch,
		BaseCommit:   headCommit,
	}, nil
}

// Cleanup removes the worktree directory and deletes its temporary Pearl branch.
func (m *Manager) Cleanup(ctx context.Context, workspaceRoot, wtRoot, branch string) error {
	if wtRoot == "" && branch == "" {
		return nil
	}
	repoRoot := workspaceRoot
	commonDir := workspaceRoot
	if repo, ok, err := InspectRepo(ctx, workspaceRoot); err == nil && ok {
		repoRoot = repo.RepoRoot
		commonDir = repo.CommonGitDir
	}
	lock := m.repoLock(commonDir)
	lock.Lock()
	defer lock.Unlock()
	return m.cleanupLocked(ctx, repoRoot, wtRoot, branch)
}

func (m *Manager) cleanupLocked(ctx context.Context, repoRoot, wtRoot, branch string) error {
	var firstErr error
	if wtRoot != "" {
		if _, err := gitOutput(ctx, repoRoot, "worktree", "remove", "--force", wtRoot); err != nil {
			if rmErr := os.RemoveAll(wtRoot); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				firstErr = rmErr
			}
			_, _ = gitOutput(ctx, repoRoot, "worktree", "prune")
		}
		// Remove the repo bucket directory if it is now empty.
		_ = os.Remove(filepath.Dir(wtRoot))
	}
	if strings.HasPrefix(branch, branchPrefix) {
		_, _ = gitOutput(ctx, repoRoot, "branch", "-D", branch)
	}
	return firstErr
}

func worktreesBaseDir() (string, error) {
	if override := strings.TrimSpace(os.Getenv(WorktreesDirEnv)); override != "" {
		abs, err := filepath.Abs(override)
		if err != nil {
			return "", err
		}
		return abs, nil
	}
	if cache, err := os.UserCacheDir(); err == nil && strings.TrimSpace(cache) != "" {
		return filepath.Join(cache, "pearl", "worktrees"), nil
	}
	return filepath.Join(os.TempDir(), "pearl-worktrees"), nil
}

func safeIdentifier(raw string) string {
	raw = strings.TrimSpace(raw)
	var b strings.Builder
	changed := false
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
			changed = true
		}
	}
	cleaned := strings.Trim(b.String(), "-_")
	if cleaned == "" {
		cleaned = "job"
		changed = true
	}
	if len(cleaned) > 48 {
		cleaned = cleaned[:48]
		changed = true
	}
	if changed {
		cleaned += "-" + shortHash(raw)[:8]
	}
	return cleaned
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:6])
}

func gitEnv() []string {
	var env []string
	for _, entry := range os.Environ() {
		upper := strings.ToUpper(entry)
		if strings.HasPrefix(upper, "GIT_") {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "LC_ALL=C", "GIT_TERMINAL_PROMPT=0")
}

func gitOutput(parent context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, gitCommandTimeout)
	defer cancel()
	fullArgs := append([]string{
		"--no-optional-locks",
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "protocol.ext.allow=never",
		"-c", "core.sshCommand=false",
		"-c", "diff.external=",
		"-c", "core.pager=cat",
		"-c", "filter.lfs.smudge=",
		"-c", "filter.lfs.clean=",
		"-c", "filter.lfs.process=",
	}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return stdout.String(), fmt.Errorf("git %s: %s", strings.Join(args, " "), detail)
		}
		return stdout.String(), fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

func gitRun(parent context.Context, dir string, args ...string) error {
	_, err := gitOutput(parent, dir, args...)
	return err
}
