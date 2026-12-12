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
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/August-H/pearl-cli/internal/pearlpaths"
	"github.com/August-H/pearl-cli/internal/workspacepath"
)

const (
	// WorktreesDirEnv overrides where Pearl creates Git worktrees.
	WorktreesDirEnv = "PEARL_WORKTREES_DIR"
	branchPrefix    = "pearl/"

	gitCommandTimeout = 30 * time.Second
	maxGitFileBytes   = 4 << 10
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

	baseDir, err := worktreesBaseDir()
	if err != nil {
		return Worktree{}, err
	}

	// Reuse an existing worktree when resuming from waiting_input or retrying.
	if existingRoot != "" && existingBranch != "" {
		if wt, reuseErr := reuseWorktree(ctx, baseDir, repo, existingRoot, existingBranch); reuseErr == nil {
			return wt, nil
		}
	}

	// Prune stale worktree entries left behind by manual deletion or crashes.
	_, _ = gitOutput(ctx, repo.RepoRoot, "worktree", "prune")

	slug := safeIdentifier(jobID)
	branch := branchPrefix + slug
	if validBranch(existingBranch) {
		branch = existingBranch
	}
	repoBucket := filepath.Join(baseDir, shortHash(repo.CommonGitDir))
	if err := ensurePrivateDir(repoBucket); err != nil {
		return Worktree{}, fmt.Errorf("create worktree parent directory: %w", err)
	}
	wtRoot := filepath.Join(repoBucket, slug)
	// If a stale directory exists at wtRoot that is no longer a registered worktree,
	// clear it before adding a fresh worktree.
	if info, statErr := os.Lstat(wtRoot); statErr == nil {
		if workspacepath.IsLink(info) || !info.IsDir() {
			return Worktree{}, fmt.Errorf("refusing to reuse worktree path %s: not a real directory", wtRoot)
		}
		target, vErr := removableWorktreePath(baseDir, repo.RepoRoot, wtRoot)
		if vErr != nil {
			return Worktree{}, vErr
		}
		_, _ = gitOutput(ctx, repo.RepoRoot, "worktree", "remove", "--force", "--", target)
		if err := removeRealDir(target); err != nil {
			return Worktree{}, fmt.Errorf("clear stale worktree directory: %w", err)
		}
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
		if _, err := gitOutput(ctx, repo.RepoRoot, "worktree", "add", "--", wtRoot, branch); err != nil {
			return Worktree{}, fmt.Errorf("attach worktree for branch %s: %w", branch, err)
		}
	} else {
		if _, err := gitOutput(ctx, repo.RepoRoot, "worktree", "add", "-b", branch, "--", wtRoot, headCommit); err != nil {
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

// reuseWorktree validates that existingRoot is a Pearl-managed worktree of
// repo, checked out on existingBranch, before handing it back to a job.
func reuseWorktree(ctx context.Context, baseDir string, repo RepoInfo, existingRoot, existingBranch string) (Worktree, error) {
	if !validBranch(existingBranch) {
		return Worktree{}, fmt.Errorf("branch %q is not a Pearl worktree branch", existingBranch)
	}
	info, err := os.Lstat(existingRoot)
	if err != nil {
		return Worktree{}, err
	}
	if workspacepath.IsLink(info) || !info.IsDir() {
		return Worktree{}, errors.New("existing worktree is not a real directory")
	}
	root, err := managedWorktreePath(baseDir, existingRoot)
	if err != nil {
		return Worktree{}, err
	}
	candidate := Worktree{
		RepoRoot:     repo.RepoRoot,
		CommonGitDir: repo.CommonGitDir,
		Root:         root,
		Branch:       existingBranch,
	}
	runner, err := worktreeRunner(ctx, candidate)
	if err != nil {
		return Worktree{}, err
	}
	commonOut, err := runner.output(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return Worktree{}, err
	}
	if workspacepath.CanonicalPath(strings.TrimSpace(commonOut)) != workspacepath.CanonicalPath(repo.CommonGitDir) {
		return Worktree{}, errors.New("existing worktree belongs to a different repository")
	}
	execDir := root
	if repo.Subdir != "" {
		execDir = filepath.Join(root, filepath.FromSlash(repo.Subdir))
	}
	candidate.ExecDir = workspacepath.CanonicalPath(execDir)
	candidate.BaseBranch = repo.BaseBranch
	candidate.BaseCommit = repo.HeadCommit
	return candidate, nil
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
		baseDir, err := worktreesBaseDir()
		var target string
		if err == nil {
			target, err = removableWorktreePath(baseDir, repoRoot, wtRoot)
		}
		if err != nil {
			firstErr = fmt.Errorf("refusing to remove worktree %s: %w", wtRoot, err)
		} else {
			if _, err := gitOutput(ctx, repoRoot, "worktree", "remove", "--force", "--", target); err != nil {
				if rmErr := removeRealDir(target); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					firstErr = rmErr
				}
				_, _ = gitOutput(ctx, repoRoot, "worktree", "prune")
			}
			// Remove the repo bucket directory if it is now empty.
			bucket := filepath.Dir(target)
			if info, err := os.Lstat(bucket); err == nil && info.IsDir() && !workspacepath.IsLink(info) {
				_ = os.Remove(bucket)
			}
		}
	}
	if validBranch(branch) {
		_, _ = gitOutput(ctx, repoRoot, "branch", "-D", "--", branch)
	}
	return firstErr
}

// managedWorktreePath returns the canonical form of path when it is exactly
// <baseDir>/<bucket>/<slug> with no links at the bucket or slug level.
func managedWorktreePath(baseDir, path string) (string, error) {
	base := workspacepath.CanonicalPath(baseDir)
	if info, err := os.Lstat(path); err == nil && workspacepath.IsLink(info) {
		return "", errors.New("worktree path is a link")
	}
	if info, err := os.Lstat(filepath.Dir(path)); err == nil && workspacepath.IsLink(info) {
		return "", errors.New("worktree parent is a link")
	}
	target := workspacepath.CanonicalPath(path)
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return "", err
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 2 {
		return "", fmt.Errorf("%s is not a Pearl-managed worktree under %s", path, base)
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("%s is not a Pearl-managed worktree under %s", path, base)
		}
	}
	return target, nil
}

// removableWorktreePath validates that wtRoot is safe to delete recursively.
func removableWorktreePath(baseDir, repoRoot, wtRoot string) (string, error) {
	target, err := managedWorktreePath(baseDir, wtRoot)
	if err != nil {
		return "", err
	}
	if repoRoot != "" {
		repo := workspacepath.CanonicalPath(repoRoot)
		if workspacepath.ContainsPath(target, repo) || workspacepath.ContainsPath(repo, target) {
			return "", errors.New("worktree path overlaps the repository")
		}
	}
	if info, err := os.Lstat(target); err == nil {
		if workspacepath.IsLink(info) || !info.IsDir() {
			return "", errors.New("worktree path is not a real directory")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := workspacepath.CheckJobDirectory(target); err != nil {
		return "", err
	}
	return target, nil
}

// removeRealDir removes path only if it is still a real directory.
func removeRealDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if workspacepath.IsLink(info) || !info.IsDir() {
		return errors.New("refusing to remove a link or non-directory")
	}
	return os.RemoveAll(path)
}

func ensurePrivateDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if workspacepath.IsLink(info) || !info.IsDir() {
		return fmt.Errorf("%s must be a real directory, not a link", path)
	}
	return os.Chmod(path, 0o700)
}

// worktreesBaseDir returns Pearl's private worktree directory. By default it
// sits next to Pearl's config directory (not inside it, because the config
// directory is denied to agents), outside shared caches and temp folders that
// agent sandboxes may write to.
func worktreesBaseDir() (string, error) {
	var dir string
	if override := strings.TrimSpace(os.Getenv(WorktreesDirEnv)); override != "" {
		abs, err := filepath.Abs(override)
		if err != nil {
			return "", err
		}
		dir = abs
	} else {
		paths, err := pearlpaths.Resolve()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(filepath.Dir(paths.Directory), filepath.Base(paths.Directory)+"-worktrees")
	}
	if err := ensurePrivateDir(dir); err != nil {
		return "", fmt.Errorf("prepare worktree directory: %w", err)
	}
	return workspacepath.CanonicalPath(dir), nil
}

var safeRefPart = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

// validBranch reports whether branch is a Pearl branch with only safe ref characters.
func validBranch(branch string) bool {
	if !strings.HasPrefix(branch, branchPrefix) || len(branch) > 200 {
		return false
	}
	rest := strings.TrimPrefix(branch, branchPrefix)
	if rest == "" {
		return false
	}
	for _, part := range strings.Split(rest, "/") {
		if !safeRefPart.MatchString(part) || strings.Contains(part, "..") || strings.HasSuffix(part, ".lock") || strings.HasSuffix(part, ".") {
			return false
		}
	}
	return true
}

var hexCommit = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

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

// gitRunner runs Git with a fixed working directory and environment. For job
// worktrees the environment pins GIT_DIR and GIT_WORK_TREE so a modified .git
// file in the worktree cannot redirect Git to an attacker-controlled repository.
type gitRunner struct {
	dir string
	env []string
}

func (r gitRunner) output(ctx context.Context, args ...string) (string, error) {
	return gitCommand(ctx, r.dir, r.env, args...)
}

func (r gitRunner) run(ctx context.Context, args ...string) error {
	_, err := r.output(ctx, args...)
	return err
}

// worktreeRunner verifies wt's .git file and branch before returning a runner
// pinned to the worktree's real Git directory.
func worktreeRunner(ctx context.Context, wt Worktree) (gitRunner, error) {
	if !validBranch(wt.Branch) {
		return gitRunner{}, fmt.Errorf("worktree branch %q is not a Pearl branch", wt.Branch)
	}
	env, root, err := worktreeGitEnv(wt)
	if err != nil {
		return gitRunner{}, err
	}
	runner := gitRunner{dir: root, env: env}
	if err := runner.verifyBranch(ctx, wt.Branch); err != nil {
		return gitRunner{}, err
	}
	return runner, nil
}

func (r gitRunner) verifyBranch(ctx context.Context, branch string) error {
	head, err := r.output(ctx, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return fmt.Errorf("worktree HEAD is not on branch %s: %w", branch, err)
	}
	if strings.TrimSpace(head) != "refs/heads/"+branch {
		return fmt.Errorf("worktree HEAD is on %s, not refs/heads/%s", strings.TrimSpace(head), branch)
	}
	return nil
}

// worktreeGitEnv checks that <wt.Root>/.git is an untouched gitfile pointing
// at <CommonGitDir>/worktrees/<name>, whose own back-pointer names this
// worktree, and returns GIT_DIR/GIT_WORK_TREE for it.
func worktreeGitEnv(wt Worktree) ([]string, string, error) {
	if wt.Root == "" || wt.CommonGitDir == "" {
		return nil, "", errors.New("worktree metadata is incomplete")
	}
	root := workspacepath.CanonicalPath(wt.Root)
	gitFile := filepath.Join(root, ".git")
	data, err := readSmallRegularFile(gitFile)
	if err != nil {
		return nil, "", fmt.Errorf("worktree .git file: %w", err)
	}
	line := strings.TrimSpace(data)
	if !strings.HasPrefix(line, "gitdir: ") || strings.ContainsAny(line, "\r\n\x00") {
		return nil, "", errors.New("worktree .git file is not a gitdir pointer")
	}
	gitDir := strings.TrimSpace(strings.TrimPrefix(line, "gitdir: "))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(root, gitDir)
	}
	gitDir = workspacepath.CanonicalPath(gitDir)
	worktreesDir := filepath.Join(workspacepath.CanonicalPath(wt.CommonGitDir), "worktrees")
	rel, err := filepath.Rel(worktreesDir, gitDir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.ContainsRune(rel, filepath.Separator) {
		return nil, "", fmt.Errorf("worktree .git points outside %s", worktreesDir)
	}
	info, err := os.Lstat(gitDir)
	if err != nil {
		return nil, "", err
	}
	if workspacepath.IsLink(info) || !info.IsDir() {
		return nil, "", errors.New("worktree Git directory is not a real directory")
	}
	back, err := readSmallRegularFile(filepath.Join(gitDir, "gitdir"))
	if err != nil {
		return nil, "", fmt.Errorf("worktree Git back-pointer: %w", err)
	}
	backPath := strings.TrimSpace(back)
	if !filepath.IsAbs(backPath) {
		backPath = filepath.Join(gitDir, backPath)
	}
	if workspacepath.CanonicalPath(backPath) != workspacepath.CanonicalPath(gitFile) {
		return nil, "", errors.New("worktree Git directory belongs to a different worktree")
	}
	return []string{"GIT_DIR=" + gitDir, "GIT_WORK_TREE=" + root}, root, nil
}

func readSmallRegularFile(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if workspacepath.IsLink(info) || !info.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	if workspacepath.LinkCount(info) > 1 {
		return "", errors.New("file has multiple hard links")
	}
	if info.Size() > maxGitFileBytes {
		return "", errors.New("file is too large")
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return "", errors.New("file changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxGitFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxGitFileBytes {
		return "", errors.New("file is too large")
	}
	return string(data), nil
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
	return append(env,
		"LC_ALL=C",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
	)
}

// safeGitArgs disable every configurable program Git could run on Pearl's
// behalf that a repository's own config might point at.
func safeGitArgs() []string {
	return []string{
		"--no-optional-locks",
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "protocol.ext.allow=never",
		"-c", "core.sshCommand=false",
		"-c", "core.gitProxy=false",
		"-c", "core.editor=false",
		"-c", "sequence.editor=false",
		"-c", "diff.external=",
		"-c", "core.pager=cat",
		"-c", "credential.helper=",
		"-c", "commit.gpgSign=false",
		"-c", "tag.gpgSign=false",
		"-c", "gpg.program=false",
		"-c", "gpg.ssh.program=false",
		"-c", "gpg.x509.program=false",
		"-c", "filter.lfs.smudge=",
		"-c", "filter.lfs.clean=",
		"-c", "filter.lfs.process=",
		"-c", "filter.lfs.required=false",
	}
}

// executableConfigPattern matches repository config keys that name programs
// Git would run. Section and key names are lowercase in git config output.
const executableConfigPattern = `^(filter\..+\.(smudge|clean|process)|merge\..+\.driver|diff\..+\.(command|textconv)|difftool\..+\.cmd|mergetool\..+\.cmd|core\.(askpass|alternaterefscommand)|credential\..+\.helper|interactive\.difffilter|uploadpack\.packobjectshook)$`

var executableConfigRegexp = regexp.MustCompile(executableConfigPattern)

// needsConfigNeutralization reports whether a Git subcommand may run
// repository-configured programs (filters, merge drivers, diff drivers).
func needsConfigNeutralization(args []string) bool {
	var sub, next string
	for i := 0; i < len(args); i++ {
		if args[i] == "-c" {
			i++
			continue
		}
		if strings.HasPrefix(args[i], "-") {
			continue
		}
		sub = args[i]
		if i+1 < len(args) {
			next = args[i+1]
		}
		break
	}
	switch sub {
	case "rev-parse", "symbolic-ref", "show-ref", "rev-list", "merge-base", "config", "branch":
		return false
	case "worktree":
		return next != "prune"
	}
	return true
}

// neutralizingOverrides lists every executable driver configured for the
// repository at dir and returns -c arguments that blank each one.
func neutralizingOverrides(ctx context.Context, dir string, extraEnv []string) ([]string, error) {
	out, err := runGit(ctx, dir, extraEnv, append(safeGitArgs(), "config", "--includes", "--name-only", "--get-regexp", executableConfigPattern))
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.TrimSpace(out) == "" {
			return nil, nil // no matching keys
		}
		return nil, fmt.Errorf("inspect repository git config: %w", err)
	}
	var overrides []string
	seen := map[string]bool{}
	for _, key := range strings.Split(out, "\n") {
		key = strings.TrimSpace(key)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		if strings.ContainsAny(key, "= \t\r\x00") {
			return nil, fmt.Errorf("refusing repository with unsafe git config key %q", key)
		}
		if !executableConfigRegexp.MatchString(strings.ToLower(key)) {
			continue
		}
		overrides = append(overrides, "-c", key+"=")
		if strings.HasPrefix(strings.ToLower(key), "filter.") {
			name := key[:strings.LastIndex(key, ".")]
			if !seen[name+".required"] {
				seen[name+".required"] = true
				overrides = append(overrides, "-c", name+".required=false")
			}
		}
	}
	return overrides, nil
}

type gitError struct {
	message string
	err     error
}

func (e *gitError) Error() string { return e.message }
func (e *gitError) Unwrap() error { return e.err }

func runGit(parent context.Context, dir string, extraEnv []string, fullArgs []string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, gitCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir
	cmd.Env = append(gitEnv(), extraEnv...)
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return stdout.String(), err
	}
	return stdout.String(), nil
}

func gitCommand(parent context.Context, dir string, extraEnv []string, args ...string) (string, error) {
	fullArgs := safeGitArgs()
	if needsConfigNeutralization(args) {
		overrides, err := neutralizingOverrides(parent, dir, extraEnv)
		if err != nil {
			return "", err
		}
		fullArgs = append(fullArgs, overrides...)
	}
	fullArgs = append(fullArgs, args...)

	ctx, cancel := context.WithTimeout(parent, gitCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir
	cmd.Env = append(gitEnv(), extraEnv...)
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
			return stdout.String(), &gitError{message: fmt.Sprintf("git %s: %s", strings.Join(args, " "), detail), err: err}
		}
		return stdout.String(), fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

func gitOutput(parent context.Context, dir string, args ...string) (string, error) {
	return gitCommand(parent, dir, nil, args...)
}

func gitRun(parent context.Context, dir string, args ...string) error {
	_, err := gitOutput(parent, dir, args...)
	return err
}
