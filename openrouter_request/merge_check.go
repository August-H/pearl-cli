package openrouter_request

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/August-H/pearl-cli/internal/verification"
	"github.com/August-H/pearl-cli/internal/workspacepath"
)

const mergeCheckTimeout = 120 * time.Second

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

// RunMergeCheck runs a post-rebase verification command inside execDir using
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
	if !filepath.IsAbs(program) && filepath.Base(program) != program {
		return "", errors.New("merge check command must be an executable name or absolute path")
	}
	executable, err := exec.LookPath(program)
	if err != nil {
		return "", err
	}
	wrappedProgram, wrappedArgs := executable, args
	sandbox := newCommandSandbox(execDir, nil, policy.AllowNetwork)
	if wrapped, wrappedArguments, wrapErr := sandbox.wrap(executable, args, execDir); wrapErr == nil {
		wrappedProgram, wrappedArgs = wrapped, wrappedArguments
	} else if !errors.Is(wrapErr, errNoSandbox) || !policy.AllowUnsandboxed {
		return "", wrapErr
	}

	displayCommand := strings.TrimSpace(strings.Join(append([]string{program}, args...), " "))
	if events != nil {
		_ = events(AgentEvent{Type: "verification", Data: verification.Event("running", displayCommand)})
	}

	runCtx, cancel := context.WithTimeout(ctx, mergeCheckTimeout)
	defer cancel()
	result, execErr := executeWorkspaceCommand(runCtx, wrappedProgram, wrappedArgs, execDir, policy.AllowedEnv)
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
			return result.Output, fmt.Errorf("merge check %q timed out after %s", displayCommand, mergeCheckTimeout)
		}
		if result.Cancelled {
			return result.Output, fmt.Errorf("merge check %q was cancelled", displayCommand)
		}
		return result.Output, fmt.Errorf("merge check %q exited with status %d", displayCommand, result.ExitCode)
	}
	return result.Output, nil
}
