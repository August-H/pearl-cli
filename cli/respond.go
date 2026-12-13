package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
	"golang.org/x/term"
)

func runRespond(args []string) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Println("Usage: pearl respond [job-id]")
		fmt.Println()
		fmt.Println("  Open the answer editor for a waiting or finished job.")
		fmt.Println("  With no job ID, opens the waiting job in this workspace if there is one.")
		return 0
	}
	if len(args) > 1 {
		fmt.Fprintln(os.Stderr, "Usage: pearl respond [job-id]")
		return 2
	}

	var (
		client *daemonClient
		job    store.Job
		err    error
	)
	if len(args) == 0 {
		// Check an already-running daemon without auto-starting one.
		client, err = newDaemonClient()
		if err != nil {
			return printError("Respond", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		jobs, listErr := client.jobs(ctx)
		cancel()
		if listErr != nil {
			fmt.Fprintln(os.Stderr, `No running daemon found (no jobs are waiting for input). Run "pearl respond <job-id>" to follow up on a finished job.`)
			return 2
		}
		selected, ok := selectWaitingRespondJob(jobs, currentWorkspace(), os.Stderr)
		if !ok {
			return 1
		}
		job = selected
	} else {
		if err := ensureDaemonRunning(); err != nil {
			return printError("Respond", err)
		}
		client, err = newDaemonClient()
		if err != nil {
			return printError("Respond", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		job, err = client.job(ctx, args[0])
		cancel()
		if err != nil {
			return printError("Respond", err)
		}
	}
	if err := validateRespondJob(job); err != nil {
		return printError("Respond", err)
	}
	var answer string
	if term.IsTerminal(int(os.Stdin.Fd())) {
		var submitted bool
		answer, submitted, err = runResponseEditor(os.Stdin, os.Stdout, job)
		if err == nil && !submitted {
			fmt.Println("Response canceled.")
			return 0
		}
	} else {
		// Piped input supports scripts and preserves multiline answers.
		fmt.Fprintf(os.Stdout, "Job: %s\n%s\nAnswer: ", job.ID, responseQuestion(job))
		answer, err = readResponse(os.Stdin)
	}
	if err != nil {
		return printError("Respond", err)
	}
	return respondWithClient(client, job.ID, answer)
}

func selectWaitingRespondJob(jobs []store.Job, workspace string, errOut io.Writer) (store.Job, bool) {
	scoped := filterJobsForWorkspace(jobs, workspace)
	var waiting []store.Job
	for _, job := range scoped {
		if job.Status == store.JobWaitingInput && job.ArchivedAt == nil {
			waiting = append(waiting, job)
		}
	}
	if len(waiting) == 1 {
		return waiting[0], true
	}
	if len(waiting) > 1 {
		fmt.Fprintln(errOut, `Multiple jobs are waiting for input. Run "pearl respond <job-id>":`)
		idWidth := 0
		for _, job := range waiting {
			idWidth = max(idWidth, len([]rune(job.ID)))
		}
		for _, job := range waiting {
			question := jobBoardText(strings.TrimSpace(job.Question))
			if question != "" {
				fmt.Fprintf(errOut, "  %-*s  %s\n", idWidth, job.ID, question)
			} else {
				fmt.Fprintf(errOut, "  %s\n", job.ID)
			}
		}
		return store.Job{}, false
	}

	otherWaiting := 0
	for _, job := range jobs {
		if job.Status == store.JobWaitingInput && job.ArchivedAt == nil {
			otherWaiting++
		}
	}
	if otherWaiting > 0 {
		fmt.Fprintf(errOut, "No jobs are waiting for input in this workspace (%d waiting in other workspaces; run \"pearl jobs --all\" or \"pearl respond <job-id>\").\n", otherWaiting)
	} else {
		fmt.Fprintln(errOut, `No jobs are waiting for input. Specify a job ID to follow up on a finished job: pearl respond <job-id>`)
	}
	return store.Job{}, false
}

func validateRespondJob(job store.Job) error {
	if job.ArchivedAt != nil {
		return fmt.Errorf("job %q is archived", job.ID)
	}
	switch job.Status {
	case store.JobWaitingInput, store.JobCompleted, store.JobFailed, store.JobCancelled, store.JobInterrupted:
		return nil
	default:
		return fmt.Errorf("job %q is %s; wait until it needs input or finishes", job.ID, job.Status)
	}
}

func responseQuestion(job store.Job) string {
	if job.Status == store.JobWaitingInput {
		return job.Question
	}
	header := "Follow up on this job:\n" + job.Prompt
	if result := strings.TrimSpace(job.Result); result != "" {
		return header + "\n\n" + job.Result
	}
	if jobErr := strings.TrimSpace(job.Error); jobErr != "" {
		return header + "\n\nError: " + formatAgentError(jobErr)
	}
	return header
}

func readResponse(input io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(input, dashboardDraftLimit+1))
	if err != nil {
		return "", fmt.Errorf("read answer: %w", err)
	}
	if len(data) > dashboardDraftLimit {
		return "", errors.New("answer exceeds 1 MB")
	}
	answer := strings.TrimSpace(string(data))
	if answer == "" {
		return "", errors.New("answer cannot be empty")
	}
	return answer, nil
}
