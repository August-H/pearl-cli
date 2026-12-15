package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/August-H/pearl-cli/agent_functions"
	"github.com/August-H/pearl-cli/internal/workspacepath"
)

const (
	MergeStatusMerged      = "merged"
	MergeStatusNoChanges   = "no_changes"
	MergeStatusConflict    = "conflict"
	MergeStatusCheckFailed = "check_failed"
	MergeStatusFailed      = "failed"

	CheckStatusPassed      = "passed"
	CheckStatusFailed      = "failed"
	CheckStatusUnavailable = "unavailable"
	CheckStatusSkipped     = "skipped"

	maxConflictExcerptBytes = 24 << 10
	maxFileExcerptBytes     = 8 << 10
	maxConflictReadBytes    = 1 << 20
	maxMarkerScanBytes      = 2 << 20
	maxHeadAdvanceRetries   = 3
)

// ErrVerificationUnavailable reports that merge verification could not run due
// to missing or invalid configuration, an unavailable sandbox, or another
// environment error that the agent cannot resolve by editing repository files.
var ErrVerificationUnavailable = errors.New("merge verification unavailable")

// ConflictDetails captures the files and conflict markers produced when a
// worktree branch cannot be rebased cleanly onto the base branch.
type ConflictDetails struct {
	Files    []string
	Excerpts string
	Summary  string
}

// MergeResult reports the outcome of a single serialized merge-queue attempt.
type MergeResult struct {
	Status         string
	TargetBranch   string
	TargetCommit   string
	MergedCommit   string
	VerifiedCommit string
	Rebased        bool
	DirtyMain      bool
	Conflict       *ConflictDetails
	CheckStatus    string
	CheckCommand   string
	CheckOutput    string
	Error          string
}

// IntegrateOptions hooks the merge queue into Pearl's daemon lifecycle.
type IntegrateOptions struct {
	// WaitForMainWorkspace waits until no non-worktree job is running in repoRoot.
	WaitForMainWorkspace func(ctx context.Context, repoRoot string) error
	// OnQueued runs before waiting on the per-repository merge queue lock.
	OnQueued func()
	// OnMerging runs once the job holds the merge queue lock and begins rebasing.
	OnMerging func(baseLabel string)
	// Verify runs required pre-merge verification inside execDir before fast-forwarding.
	Verify func(ctx context.Context, execDir string, rebased bool) (command, output string, err error)
}

// UnresolvedMarkersError reports leftover Git conflict markers in modified files.
type UnresolvedMarkersError struct {
	Files []string
}

func (e *UnresolvedMarkersError) Error() string {
	return "unresolved Git conflict markers remain in: " + strings.Join(e.Files, ", ")
}

// MarkerScanIssue describes a modified worktree path that could not be safely
// inspected for leftover Git conflict markers.
type MarkerScanIssue struct {
	Path string
	Err  error
}

// MarkerScanError reports that conflict-marker inspection could not complete
// cleanly, distinguishing an incomplete inspection from a clean scan without
// relaxing safe-read restrictions.
type MarkerScanError struct {
	Issues []MarkerScanIssue
	Err    error
}

func (e *MarkerScanError) Error() string {
	if e.Err != nil {
		return "conflict marker scan failed: " + e.Err.Error()
	}
	parts := make([]string, 0, len(e.Issues))
	for _, issue := range e.Issues {
		parts = append(parts, fmt.Sprintf("%s (%v)", issue.Path, issue.Err))
	}
	return "conflict marker scan incomplete; could not safely inspect: " + strings.Join(parts, ", ")
}

func (e *MarkerScanError) Unwrap() error {
	return e.Err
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
	runner, err := worktreeRunner(ctx, wt)
	if err != nil {
		return "", err
	}
	if checkMarkers {
		leftover, scanErr := findConflictMarkersInWorktree(ctx, runner)
		if scanErr != nil {
			return "", scanErr
		}
		if len(leftover) > 0 {
			return "", &UnresolvedMarkersError{Files: leftover}
		}
	}
	statusOut, err := runner.output(ctx, "status", "--porcelain")
	if err != nil {
		return "", fmt.Errorf("check worktree status: %w", err)
	}
	if strings.TrimSpace(statusOut) != "" {
		if _, err := runner.output(ctx, "add", "-A"); err != nil {
			return "", fmt.Errorf("stage worktree changes: %w", err)
		}
		// Re-check staged diff in case only ignored/empty changes existed.
		if runner.run(ctx, "diff", "--no-ext-diff", "--no-textconv", "--cached", "--quiet") != nil {
			if strings.TrimSpace(message) == "" {
				message = "pearl: " + wt.Branch
			}
			args := commitIdentityArgs(ctx, runner)
			args = append(args, "commit", "--no-verify", "--no-gpg-sign", "-m", message)
			if _, err := runner.output(ctx, args...); err != nil {
				return "", fmt.Errorf("commit worktree changes: %w", err)
			}
		}
	}
	headOut, err := runner.output(ctx, "rev-parse", "--verify", "HEAD")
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
		runner, err := worktreeRunner(ctx, wt)
		if err != nil {
			return MergeResult{}, err
		}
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

		ahead, err := commitsAhead(ctx, runner, targetCommit)
		if err != nil {
			return MergeResult{}, err
		}
		if ahead == 0 {
			return MergeResult{
				Status:       MergeStatusNoChanges,
				TargetBranch: targetBranch,
				TargetCommit: targetCommit,
				CheckStatus:  CheckStatusSkipped,
			}, nil
		}

		rebased := false
		if runner.run(ctx, "merge-base", "--is-ancestor", targetCommit, "HEAD") != nil {
			jobCommitOut, err := runner.output(ctx, "rev-parse", "--verify", "HEAD")
			if err != nil {
				return MergeResult{}, fmt.Errorf("read branch commit before rebase: %w", err)
			}
			jobCommit := strings.TrimSpace(jobCommitOut)

			if _, rebaseErr := runner.output(ctx, "rebase", "--no-gpg-sign", targetCommit); rebaseErr != nil {
				conflict := prepareConflictWorktree(ctx, runner, targetCommit, jobCommit, rebaseErr)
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

		// Pin the exact commit that verification runs against; only this commit
		// may be merged, even if the worktree's HEAD or branch changes later.
		verifiedOut, err := runner.output(ctx, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return MergeResult{}, fmt.Errorf("read branch commit before verification: %w", err)
		}
		verifiedCommit := strings.TrimSpace(verifiedOut)
		if !hexCommit.MatchString(verifiedCommit) {
			return MergeResult{}, fmt.Errorf("unexpected commit id %q", verifiedCommit)
		}

		if opts.Verify == nil {
			return MergeResult{
				Status:       MergeStatusFailed,
				TargetBranch: targetBranch,
				TargetCommit: targetCommit,
				Rebased:      rebased,
				CheckStatus:  CheckStatusUnavailable,
				Error:        "merge verification is required before fast-forwarding, but no verifier is configured",
			}, nil
		}

		cmd, output, verifyErr := opts.Verify(ctx, wt.ExecDir, rebased)
		trimmedCmd := strings.TrimSpace(cmd)
		if verifyErr != nil {
			if ctx.Err() != nil {
				return MergeResult{}, verifyErr
			}
			if errors.Is(verifyErr, ErrVerificationUnavailable) {
				return MergeResult{
					Status:       MergeStatusFailed,
					TargetBranch: targetBranch,
					TargetCommit: targetCommit,
					Rebased:      rebased,
					CheckStatus:  CheckStatusUnavailable,
					CheckCommand: trimmedCmd,
					CheckOutput:  output,
					Error:        verifyErr.Error(),
				}, nil
			}
			return MergeResult{
				Status:       MergeStatusCheckFailed,
				TargetBranch: targetBranch,
				TargetCommit: targetCommit,
				Rebased:      rebased,
				CheckStatus:  CheckStatusFailed,
				CheckCommand: trimmedCmd,
				CheckOutput:  output,
				Error:        verifyErr.Error(),
			}, nil
		}
		if trimmedCmd == "" {
			return MergeResult{
				Status:       MergeStatusFailed,
				TargetBranch: targetBranch,
				TargetCommit: targetCommit,
				Rebased:      rebased,
				CheckStatus:  CheckStatusSkipped,
				Error:        "merge verification check did not run; refusing to fast-forward unverified commit",
			}, nil
		}
		// Verification runs project code; re-check that it did not move HEAD,
		// switch branches, or tamper with the worktree's .git file.
		after, err := worktreeRunner(ctx, wt)
		if err != nil {
			return MergeResult{}, fmt.Errorf("worktree changed during verification: %w", err)
		}
		headOut, err := after.output(ctx, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return MergeResult{}, fmt.Errorf("read branch commit after verification: %w", err)
		}
		if strings.TrimSpace(headOut) != verifiedCommit {
			return MergeResult{
				Status:       MergeStatusFailed,
				TargetBranch: targetBranch,
				TargetCommit: targetCommit,
				Rebased:      rebased,
				CheckStatus:  CheckStatusFailed,
				CheckCommand: trimmedCmd,
				CheckOutput:  output,
				Error:        fmt.Sprintf("branch %s moved from %s to %s during verification; refusing to merge unverified commits", wt.Branch, shortSHA(verifiedCommit), shortSHA(strings.TrimSpace(headOut))),
			}, nil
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
		_, ffErr := gitOutput(ctx, wt.RepoRoot, "merge", "--ff-only", "--no-gpg-sign", verifiedCommit)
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
				Status:         MergeStatusFailed,
				TargetBranch:   targetBranch,
				TargetCommit:   targetCommit,
				VerifiedCommit: verifiedCommit,
				Rebased:        rebased,
				DirtyMain:      true,
				CheckStatus:    CheckStatusPassed,
				CheckCommand:   trimmedCmd,
				CheckOutput:    output,
				Error:          fmt.Sprintf("cannot fast-forward %s into %s: %v", wt.Branch, baseLabel, ffErr),
			}, nil
		}

		return MergeResult{
			Status:         MergeStatusMerged,
			TargetBranch:   targetBranch,
			TargetCommit:   targetCommit,
			MergedCommit:   mergedCommit,
			VerifiedCommit: verifiedCommit,
			Rebased:        rebased,
			CheckStatus:    CheckStatusPassed,
			CheckCommand:   trimmedCmd,
			CheckOutput:    output,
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
	runner gitRunner,
	targetCommit, jobCommit string,
	rebaseErr error,
) *ConflictDetails {
	rebaseFiles := conflictedFiles(ctx, runner)
	_, _ = runner.output(ctx, "rebase", "--abort")

	_, _ = runner.output(ctx, "reset", "--hard", targetCommit)
	_, squashErr := runner.output(ctx, "merge", "--squash", "--no-gpg-sign", jobCommit)
	files := conflictedFiles(ctx, runner)
	if len(files) == 0 {
		files = rebaseFiles
	}
	statusSummary, _ := runner.output(ctx, "status", "--short")
	// Clear unmerged index entries while keeping the working tree (and conflict markers) intact.
	_, _ = runner.output(ctx, "reset")

	excerpts := readConflictExcerpts(runner.dir, files)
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

func conflictedFiles(ctx context.Context, runner gitRunner) []string {
	out, err := runner.output(ctx, "diff", "--no-ext-diff", "--no-textconv", "-z", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil
	}
	var files []string
	seen := map[string]bool{}
	for _, name := range strings.Split(out, "\x00") {
		if name != "" && !seen[name] {
			seen[name] = true
			files = append(files, name)
		}
	}
	return files
}

// readWorktreeFile reads a worktree file through os.Root after confirming it
// is a regular, unlinked file at a path free of links and protected names.
func readWorktreeFile(root *os.Root, wtRoot, name string, maxBytes int64) (string, error) {
	native := filepath.FromSlash(name)
	if _, err := workspacepath.Resolve(wtRoot, native); err != nil {
		return "", err
	}
	info, err := root.Lstat(native)
	if err != nil {
		return "", err
	}
	if workspacepath.IsLink(info) || !info.Mode().IsRegular() || workspacepath.LinkCount(info) > 1 {
		return "", errors.New("not a regular file")
	}
	if info.Size() > maxBytes {
		return "", agent_functions.ErrFileTooLarge
	}
	return agent_functions.ReadFileIn(root, native, maxBytes)
}

func readConflictExcerpts(wtRoot string, files []string) string {
	root, err := os.OpenRoot(wtRoot)
	if err != nil {
		return ""
	}
	defer root.Close()
	var b strings.Builder
	remaining := maxConflictExcerptBytes
	for _, name := range files {
		if remaining <= 0 {
			b.WriteString("\n[additional conflicted files omitted]\n")
			break
		}
		content, err := readWorktreeFile(root, wtRoot, name, maxConflictReadBytes)
		if errors.Is(err, agent_functions.ErrFileTooLarge) {
			content = "[file too large to excerpt]\n"
		} else if err != nil {
			continue
		}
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

func findConflictMarkersInWorktree(ctx context.Context, runner gitRunner) ([]string, error) {
	out, err := runner.output(ctx, "status", "--porcelain", "-z", "-uall")
	if err != nil {
		return nil, &MarkerScanError{Err: fmt.Errorf("list modified worktree files: %w", err)}
	}
	root, err := os.OpenRoot(runner.dir)
	if err != nil {
		return nil, &MarkerScanError{Err: fmt.Errorf("open worktree root: %w", err)}
	}
	defer root.Close()
	var leftover []string
	var issues []MarkerScanIssue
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
		if code == "D " || code[1] == 'D' {
			continue
		}
		content, readErr := readWorktreeFile(root, runner.dir, path, maxMarkerScanBytes)
		if readErr != nil {
			issues = append(issues, MarkerScanIssue{Path: path, Err: readErr})
			continue
		}
		if hasConflictMarkers(content) {
			leftover = append(leftover, path)
		}
	}
	if len(issues) > 0 {
		return leftover, &MarkerScanError{Issues: issues}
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

func commitsAhead(ctx context.Context, runner gitRunner, targetCommit string) (int, error) {
	out, err := runner.output(ctx, "rev-list", "--count", targetCommit+"..HEAD")
	if err != nil {
		return 0, fmt.Errorf("count commits ahead of base: %w", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return 0, fmt.Errorf("parse commit count %q: %w", strings.TrimSpace(out), err)
	}
	return n, nil
}

func commitIdentityArgs(ctx context.Context, runner gitRunner) []string {
	var args []string
	if name, err := runner.output(ctx, "config", "user.name"); err != nil || strings.TrimSpace(name) == "" {
		args = append(args, "-c", "user.name=Pearl")
	}
	if email, err := runner.output(ctx, "config", "user.email"); err != nil || strings.TrimSpace(email) == "" {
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

// FormatCheckFailurePrompt formats a pre-merge verification failure for the
// agent so it can fix the failure on its branch and re-queue.
func FormatCheckFailurePrompt(wt Worktree, baseLabel, command, output string, errText string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The pre-merge verification check for branch %s (targeting %s) failed before merge.\n", wt.Branch, baseLabel)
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
	b.WriteString("\nYour worktree is up to date with the target base commit. Please fix the failure, re-run the checks to confirm they pass, and summarize the fix. Pearl will automatically commit and re-queue your branch for merge.")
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

// IsMarkerScanError reports whether err indicates an incomplete or failed
// conflict-marker scan.
func IsMarkerScanError(err error) (*MarkerScanError, bool) {
	var target *MarkerScanError
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}
