package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	MergeStatusMerged      = "merged"
	MergeStatusNoChanges   = "no_changes"
	MergeStatusConflict    = "conflict"
	MergeStatusCheckFailed = "check_failed"
	MergeStatusFailed      = "failed"

	maxConflictExcerptBytes = 24 << 10
	maxFileExcerptBytes     = 8 << 10
	maxHeadAdvanceRetries   = 3
)

// ConflictDetails captures the files and conflict markers produced when a
// worktree branch cannot be rebased cleanly onto the base branch.
type ConflictDetails struct {
	Files    []string
	Excerpts string
	Summary  string
}

// MergeResult reports the outcome of a single serialized merge-queue attempt.
type MergeResult struct {
	Status       string
	TargetBranch string
	TargetCommit string
	MergedCommit string
	Rebased      bool
	DirtyMain    bool
	Conflict     *ConflictDetails
	CheckCommand string
	CheckOutput  string
	Error        string
}

// IntegrateOptions hooks the merge queue into Pearl's daemon lifecycle.
type IntegrateOptions struct {
	// WaitForMainWorkspace waits until no non-worktree job is running in repoRoot.
	WaitForMainWorkspace func(ctx context.Context, repoRoot string) error
	// OnQueued runs before waiting on the per-repository merge queue lock.
	OnQueued func()
	// OnMerging runs once the job holds the merge queue lock and begins rebasing.
	OnMerging func(baseLabel string)
	// Verify runs post-rebase typechecks/tests inside execDir before fast-forwarding.
	Verify func(ctx context.Context, execDir string, rebased bool) (command, output string, err error)
}

// UnresolvedMarkersError reports leftover Git conflict markers in modified files.
type UnresolvedMarkersError struct {
	Files []string
}

func (e *UnresolvedMarkersError) Error() string {
	return "unresolved Git conflict markers remain in: " + strings.Join(e.Files, ", ")
}

// CommitChanges stages and commits any uncommitted changes in the worktree so
// the branch can be rebased and fast-forward merged cleanly. When checkMarkers
// is true, modified files are scanned for leftover Git conflict markers first.
func (m *Manager) CommitChanges(
	ctx context.Context,
	wt Worktree,
	message string,
	checkMarkers bool,
) (commitSHA string, err error) {
	if checkMarkers {
		if leftover, scanErr := findConflictMarkersInWorktree(ctx, wt.Root); scanErr == nil && len(leftover) > 0 {
			return "", &UnresolvedMarkersError{Files: leftover}
		}
	}
	statusOut, err := gitOutput(ctx, wt.Root, "status", "--porcelain")
	if err != nil {
		return "", fmt.Errorf("check worktree status: %w", err)
	}
	if strings.TrimSpace(statusOut) != "" {
		if _, err := gitOutput(ctx, wt.Root, "add", "-A"); err != nil {
			return "", fmt.Errorf("stage worktree changes: %w", err)
		}
		// Re-check staged diff in case only ignored/empty changes existed.
		if gitRun(ctx, wt.Root, "diff", "--cached", "--quiet") != nil {
			if strings.TrimSpace(message) == "" {
				message = "pearl: " + wt.Branch
			}
			args := commitIdentityArgs(ctx, wt.Root)
			args = append(args, "commit", "--no-verify", "-m", message)
			if _, err := gitOutput(ctx, wt.Root, args...); err != nil {
				return "", fmt.Errorf("commit worktree changes: %w", err)
			}
		}
	}
	headOut, err := gitOutput(ctx, wt.Root, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("read worktree HEAD: %w", err)
	}
	return strings.TrimSpace(headOut), nil
}

// Integrate sends wt's branch through the repository's serialized merge queue:
// rebase onto the current base branch, run post-rebase verification checks, and
// fast-forward merge into the base checkout. The caller is responsible for
// running Cleanup after final change capture once integration succeeds.
func (m *Manager) Integrate(
	ctx context.Context,
	wt Worktree,
	opts IntegrateOptions,
) (MergeResult, error) {
	if opts.OnQueued != nil {
		opts.OnQueued()
	}
	release, err := m.acquireMergeLock(ctx, wt.CommonGitDir)
	if err != nil {
		return MergeResult{}, err
	}
	defer release()

	for attempt := 0; attempt < maxHeadAdvanceRetries; attempt++ {
		targetCommit, targetBranch, err := readRepoHead(ctx, wt.RepoRoot)
		if err != nil {
			return MergeResult{}, err
		}
		baseLabel := targetBranch
		if baseLabel == "" {
			baseLabel = shortSHA(targetCommit)
		}
		if opts.OnMerging != nil {
			opts.OnMerging(baseLabel)
		}

		ahead, err := commitsAhead(ctx, wt.Root, targetCommit)
		if err != nil {
			return MergeResult{}, err
		}
		if ahead == 0 {
			return MergeResult{
				Status:       MergeStatusNoChanges,
				TargetBranch: targetBranch,
				TargetCommit: targetCommit,
			}, nil
		}

		rebased := false
		if gitRun(ctx, wt.Root, "merge-base", "--is-ancestor", targetCommit, "HEAD") != nil {
			jobCommitOut, err := gitOutput(ctx, wt.Root, "rev-parse", "HEAD")
			if err != nil {
				return MergeResult{}, fmt.Errorf("read branch commit before rebase: %w", err)
			}
			jobCommit := strings.TrimSpace(jobCommitOut)

			if _, rebaseErr := gitOutput(ctx, wt.Root, "rebase", targetCommit); rebaseErr != nil {
				conflict := prepareConflictWorktree(ctx, wt.Root, targetCommit, jobCommit, rebaseErr)
				return MergeResult{
					Status:       MergeStatusConflict,
					TargetBranch: targetBranch,
					TargetCommit: targetCommit,
					Conflict:     conflict,
					Error:        conflict.Summary,
				}, nil
			}
			rebased = true
		}

		if opts.Verify != nil {
			cmd, output, verifyErr := opts.Verify(ctx, wt.ExecDir, rebased)
			if verifyErr != nil {
				return MergeResult{
					Status:       MergeStatusCheckFailed,
					TargetBranch: targetBranch,
					TargetCommit: targetCommit,
					Rebased:      rebased,
					CheckCommand: cmd,
					CheckOutput:  output,
					Error:        verifyErr.Error(),
				}, nil
			}
		}

		if opts.WaitForMainWorkspace != nil {
			if err := opts.WaitForMainWorkspace(ctx, wt.RepoRoot); err != nil {
				return MergeResult{}, err
			}
		}

		// Re-check HEAD in case an external commit landed while verification ran.
		latestCommit, _, err := readRepoHead(ctx, wt.RepoRoot)
		if err != nil {
			return MergeResult{}, err
		}
		if latestCommit != targetCommit {
			continue
		}

		// Fast-forward merge into the base checkout. Git itself refuses to overwrite
		// conflicting uncommitted edits in the main working tree.
		repoLock := m.repoLock(wt.CommonGitDir)
		repoLock.Lock()
		_, ffErr := gitOutput(ctx, wt.RepoRoot, "merge", "--ff-only", wt.Branch)
		var mergedCommit string
		if ffErr == nil {
			mergedOut, headErr := gitOutput(ctx, wt.RepoRoot, "rev-parse", "HEAD")
			if headErr == nil {
				mergedCommit = strings.TrimSpace(mergedOut)
			}
		}
		repoLock.Unlock()

		if ffErr != nil {
			// Distinguish an external HEAD advance from a dirty working tree.
			if afterCommit, _, rErr := readRepoHead(ctx, wt.RepoRoot); rErr == nil && afterCommit != targetCommit {
				continue
			}
			return MergeResult{
				Status:       MergeStatusFailed,
				TargetBranch: targetBranch,
				TargetCommit: targetCommit,
				Rebased:      rebased,
				DirtyMain:    true,
				Error:        fmt.Sprintf("cannot fast-forward %s into %s: %v", wt.Branch, baseLabel, ffErr),
			}, nil
		}

		return MergeResult{
			Status:       MergeStatusMerged,
			TargetBranch: targetBranch,
			TargetCommit: targetCommit,
			MergedCommit: mergedCommit,
			Rebased:      rebased,
		}, nil
	}

	return MergeResult{
		Status: MergeStatusFailed,
		Error:  "base branch moved repeatedly during integration; retry the job to integrate",
	}, nil
}

// prepareConflictWorktree aborts the failed rebase, resets the worktree cleanly
// onto targetCommit, and applies jobCommit via `git merge --squash` followed by
// `git reset` so the agent sees:
//   - HEAD at the latest base commit (no stuck REBASE_HEAD/MERGE_HEAD),
//   - all non-conflicting changes from both sides applied, and
//   - standard Git conflict markers directly in the conflicted working tree files.
func prepareConflictWorktree(
	ctx context.Context,
	wtRoot, targetCommit, jobCommit string,
	rebaseErr error,
) *ConflictDetails {
	rebaseFiles := conflictedFiles(ctx, wtRoot)
	_, _ = gitOutput(ctx, wtRoot, "rebase", "--abort")

	_, _ = gitOutput(ctx, wtRoot, "reset", "--hard", targetCommit)
	_, squashErr := gitOutput(ctx, wtRoot, "merge", "--squash", jobCommit)
	files := conflictedFiles(ctx, wtRoot)
	if len(files) == 0 {
		files = rebaseFiles
	}
	statusSummary, _ := gitOutput(ctx, wtRoot, "status", "--short")
	// Clear unmerged index entries while keeping the working tree (and conflict markers) intact.
	_, _ = gitOutput(ctx, wtRoot, "reset")

	excerpts := readConflictExcerpts(wtRoot, files)
	summary := "Git rebase conflict"
	if len(files) > 0 {
		summary = "Git merge conflict in " + strings.Join(files, ", ")
	} else if squashErr != nil {
		summary = "Git rebase conflict: " + squashErr.Error()
	} else if rebaseErr != nil {
		summary = "Git rebase conflict: " + rebaseErr.Error()
	}
	if strings.TrimSpace(statusSummary) != "" && excerpts == "" {
		excerpts = "git status:\n" + strings.TrimSpace(statusSummary)
	}
	return &ConflictDetails{
		Files:    files,
		Excerpts: excerpts,
		Summary:  summary,
	}
}

func conflictedFiles(ctx context.Context, wtRoot string) []string {
	out, err := gitOutput(ctx, wtRoot, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil
	}
	var files []string
	for _, line := range strings.Split(out, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			files = append(files, trimmed)
		}
	}
	return files
}

func readConflictExcerpts(wtRoot string, files []string) string {
	var b strings.Builder
	remaining := maxConflictExcerptBytes
	for _, name := range files {
		if remaining <= 0 {
			b.WriteString("\n[additional conflicted files omitted]\n")
			break
		}
		data, err := os.ReadFile(filepath.Join(wtRoot, filepath.FromSlash(name)))
		if err != nil {
			continue
		}
		content := string(data)
		limit := min(maxFileExcerptBytes, remaining)
		if len(content) > limit {
			content = content[:limit] + "\n[... truncated ...]\n"
		}
		header := fmt.Sprintf("=== %s ===\n", name)
		b.WriteString(header)
		b.WriteString(content)
		if !strings.HasSuffix(content, "\n") {
			b.WriteByte('\n')
		}
		remaining -= len(header) + len(content)
	}
	return strings.TrimSpace(b.String())
}

func findConflictMarkersInWorktree(ctx context.Context, wtRoot string) ([]string, error) {
	out, err := gitOutput(ctx, wtRoot, "status", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var leftover []string
	entries := strings.Split(out, "\x00")
	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		if len(entry) < 4 {
			continue
		}
		code := entry[:2]
		path := entry[3:]
		// Renames/copies carry an extra NUL-terminated source path.
		if strings.ContainsAny(code, "RC") && i+1 < len(entries) {
			i++
		}
		if code == " D" || code == "D " {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(wtRoot, filepath.FromSlash(path)))
		if readErr != nil || len(data) > 2<<20 {
			continue
		}
		if hasConflictMarkers(string(data)) {
			leftover = append(leftover, path)
		}
	}
	return leftover, nil
}

func hasConflictMarkers(content string) bool {
	hasStart, hasMid, hasEnd := false, false, false
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "<<<<<<< "):
			hasStart = true
		case line == "=======":
			if hasStart {
				hasMid = true
			}
		case strings.HasPrefix(line, ">>>>>>> "):
			if hasStart && hasMid {
				hasEnd = true
			}
		}
	}
	return hasStart && hasMid && hasEnd
}

func readRepoHead(ctx context.Context, repoRoot string) (commit, branch string, err error) {
	commitOut, err := gitOutput(ctx, repoRoot, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", "", fmt.Errorf("read base HEAD: %w", err)
	}
	branchOut, _ := gitOutput(ctx, repoRoot, "symbolic-ref", "--quiet", "--short", "HEAD")
	return strings.TrimSpace(commitOut), strings.TrimSpace(branchOut), nil
}

func commitsAhead(ctx context.Context, wtRoot, targetCommit string) (int, error) {
	out, err := gitOutput(ctx, wtRoot, "rev-list", "--count", targetCommit+"..HEAD")
	if err != nil {
		return 0, fmt.Errorf("count commits ahead of base: %w", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return 0, fmt.Errorf("parse commit count %q: %w", strings.TrimSpace(out), err)
	}
	return n, nil
}

func commitIdentityArgs(ctx context.Context, dir string) []string {
	var args []string
	if name, err := gitOutput(ctx, dir, "config", "user.name"); err != nil || strings.TrimSpace(name) == "" {
		args = append(args, "-c", "user.name=Pearl")
	}
	if email, err := gitOutput(ctx, dir, "config", "user.email"); err != nil || strings.TrimSpace(email) == "" {
		args = append(args, "-c", "user.email=pearl@local")
	}
	return args
}

func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// FormatConflictResolutionPrompt formats conflict details for the agent so it
// can resolve conflict markers on its branch and re-queue into the merge queue.
func FormatConflictResolutionPrompt(wt Worktree, baseLabel string, conflict *ConflictDetails) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Your branch %s could not be rebased cleanly onto %s due to a Git merge conflict.\n", wt.Branch, baseLabel)
	b.WriteString("Pearl has updated your worktree to the latest base commit and applied your changes with standard Git conflict markers (<<<<<<<, =======, >>>>>>>) in the conflicted files.\n")
	if conflict != nil && len(conflict.Files) > 0 {
		b.WriteString("\nConflicted files:\n")
		for _, file := range conflict.Files {
			b.WriteString("- " + file + "\n")
		}
	}
	if conflict != nil && strings.TrimSpace(conflict.Excerpts) != "" {
		b.WriteString("\nConflict excerpts:\n")
		b.WriteString(conflict.Excerpts)
		b.WriteString("\n")
	}
	b.WriteString("\nPlease resolve every conflict in the worktree so both the base branch changes and your task's changes work together, remove all conflict markers, run the relevant tests to verify, and summarize the resolution. Pearl will automatically commit and re-queue your branch for merge.")
	return b.String()
}

// FormatCheckFailurePrompt formats a post-rebase typecheck/test failure for the
// agent so it can fix the regression on its rebased branch and re-queue.
func FormatCheckFailurePrompt(wt Worktree, baseLabel, command, output string, errText string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Your branch %s was rebased onto %s, but the post-rebase verification check failed before merge.\n", wt.Branch, baseLabel)
	if command != "" {
		fmt.Fprintf(&b, "Command: %s\n", command)
	}
	if errText != "" {
		fmt.Fprintf(&b, "Error: %s\n", errText)
	}
	if trimmed := strings.TrimSpace(output); trimmed != "" {
		if len(trimmed) > maxConflictExcerptBytes {
			trimmed = trimmed[len(trimmed)-maxConflictExcerptBytes:]
		}
		b.WriteString("\nCommand output:\n")
		b.WriteString(trimmed)
		b.WriteString("\n")
	}
	b.WriteString("\nYour worktree already contains the rebased code. Please fix the failure, re-run the tests to confirm they pass, and summarize the fix. Pearl will automatically commit and re-queue your branch for merge.")
	return b.String()
}

// IsUnresolvedMarkers reports whether err indicates leftover conflict markers.
func IsUnresolvedMarkers(err error) (*UnresolvedMarkersError, bool) {
	var target *UnresolvedMarkersError
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}
