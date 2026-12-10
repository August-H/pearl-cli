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
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "Usage: pearl respond <job-id>")
		return 2
	}
	if err := ensureDaemonRunning(); err != nil {
		return printError("Respond", err)
	}
	client, err := newDaemonClient()
	if err != nil {
		return printError("Respond", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	job, err := client.job(ctx, args[0])
	cancel()
	if err != nil {
		return printError("Respond", err)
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
	return "Follow up on this job:\n" + job.Prompt + "\n\n" + job.Result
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
