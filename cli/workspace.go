package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/August-H/pearl-cli/internal/store"
)

func expandWorkspaceHome(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") && !strings.HasPrefix(path, "~"+string(filepath.Separator)) {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory for %q: %w", path, err)
	}
	if path == "~" {
		return home, nil
	}
	return filepath.Join(home, path[2:]), nil
}

func explicitWorkspace(path string) (string, error) {
	expanded, err := expandWorkspaceHome(path)
	if err != nil {
		return "", err
	}
	absolute, err := filepath.Abs(expanded)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(absolute)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("workspace %q does not exist", absolute)
		}
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace %q is not a directory", absolute)
	}
	return resolveWorkspacePath(absolute), nil
}

func currentWorkspace() string {
	directory, err := os.Getwd()
	if err != nil {
		return ""
	}
	return resolveWorkspacePath(directory)
}

func resolveWorkspacePath(path string) string {
	cleaned := filepath.Clean(path)
	absolute, err := filepath.Abs(cleaned)
	if err != nil {
		return cleaned
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return absolute
	}
	return resolved
}

func filterJobsForWorkspace(jobs []store.Job, workspace string) []store.Job {
	if workspace == "" {
		return jobs
	}
	belongs := jobsWorkspaceMatcher(workspace)
	count := 0
	for index := range jobs {
		if belongs(jobs[index].WorkspaceRoot) {
			count++
		}
	}
	if count == len(jobs) {
		return jobs
	}
	scoped := make([]store.Job, 0, count)
	for index := range jobs {
		if belongs(jobs[index].WorkspaceRoot) {
			scoped = append(scoped, jobs[index])
		}
	}
	return scoped
}

func jobsWorkspaceMatcher(workspace string) func(string) bool {
	matches := make(map[string]bool)
	return func(root string) bool {
		if workspace == "" || root == workspace {
			return true
		}
		if match, ok := matches[root]; ok {
			return match
		}
		match := jobBelongsToWorkspace(root, workspace)
		matches[root] = match
		return match
	}
}

func jobBelongsToWorkspace(workspaceRoot, root string) bool {
	return pathContains(resolveWorkspacePath(root), resolveWorkspacePath(workspaceRoot))
}

func pathContains(root, target string) bool {
	if strings.EqualFold(root, target) {
		return true
	}
	attempts := [2][2]string{
		{root, target},
		{strings.ToLower(root), strings.ToLower(target)},
	}
	for _, attempt := range attempts {
		relative, err := filepath.Rel(attempt[0], attempt[1])
		if err != nil || relative == ".." ||
			strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			continue
		}
		return true
	}
	return false
}

const workspaceBoardLabelLimit = 32

func workspaceBoardLabel(directory string) string {
	label := singleLineTableText(displayJobDirectory(directory))
	runes := []rune(label)
	if len(runes) > workspaceBoardLabelLimit {
		return "…" + string(runes[len(runes)-workspaceBoardLabelLimit+1:])
	}
	return label
}
