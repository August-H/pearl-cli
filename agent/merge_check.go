package agent

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/August-H/pearl-cli/internal/verification"
	"github.com/August-H/pearl-cli/internal/workspacepath"
)

const mergeCheckTimeout = 120 * time.Second

var ErrMergeCheckFailed = errors.New("merge check failed")

// ConfiguredMergeCheckCommand returns the user-configured merge queue check
// command from Pearl's durable user settings, if any.
func ConfiguredMergeCheckCommand() ([]string, error) {
	policy, err := loadCommandPolicy()
	if err != nil {
		return nil, err
	}
	if len(policy.MergeCheckCommand) == 0 || strings.TrimSpace(policy.MergeCheckCommand[0]) == "" {
		return nil, nil
	}
	return append([]string(nil), policy.MergeCheckCommand...), nil
}

// RunMergeCheck runs a configured verification command inside execDir using
// Pearl's command sandbox and reduced environment. It never uses a shell.
func RunMergeCheck(
	ctx context.Context,
	execDir, program string,
	args []string,
	events EventSink,
) (output string, err error) {
	program = strings.TrimSpace(program)
	if program == "" {
		return "", errors.New("merge check command cannot be empty")
	}
	if err := workspacepath.CheckJobDirectory(execDir); err != nil {
		return "", err
	}
	policy, err := loadCommandPolicy()
	if err != nil {
		return "", err
	}
	if len(policy.MergeCheckCommand) == 0 || policy.MergeCheckCommand[0] != program || !slices.Equal(policy.MergeCheckCommand[1:], args) {
		return "", errors.New("merge check does not match the configured merge_check_command")
	}
	if !filepath.IsAbs(program) && filepath.Base(program) != program {
		return "", errors.New("merge check command must be an executable name or absolute path")
	}
	executable, err := exec.LookPath(program)
	if err != nil {
		return "", err
	}
	sandbox := newCommandSandbox(execDir, nil, policy.AllowNetwork)
	policy.AllowUnsandboxed = false
	displayCommand := verification.FormatCommand(program, args)
	if events != nil {
		_ = events(AgentEvent{Type: "verification", Data: verification.Event("running", displayCommand)})
	}

	runCtx, cancel := context.WithTimeout(ctx, mergeCheckTimeout)
	defer cancel()
	result, execErr := executePolicyCommand(runCtx, sandbox, executable, args, execDir, policy)
	if execErr != nil {
		if events != nil {
			_ = events(AgentEvent{Type: "verification", Data: verification.Event("failed", displayCommand)})
		}
		return "", execErr
	}
	passed := result.ExitCode == 0 && !result.TimedOut && !result.Cancelled
	if events != nil {
		status := "failed"
		if passed {
			status = "passed"
		}
		_ = events(AgentEvent{Type: "verification", Data: verification.Event(status, displayCommand)})
	}
	if !passed {
		if result.TimedOut {
			return result.Output, fmt.Errorf("%w: %q timed out after %s", ErrMergeCheckFailed, displayCommand, mergeCheckTimeout)
		}
		if result.Cancelled {
			return result.Output, fmt.Errorf("merge check %q was cancelled", displayCommand)
		}
		return result.Output, fmt.Errorf("%w: %q exited with status %d", ErrMergeCheckFailed, displayCommand, result.ExitCode)
	}
	return result.Output, nil
}
