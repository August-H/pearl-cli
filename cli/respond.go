package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
	"golang.org/x/term"
)

func runRespond(args []string) int {
	if len(args) == 1 && args[0] == "help" {
		args = []string{"--help"}
	}
	flags := flag.NewFlagSet("respond", flag.ContinueOnError)
	flags.SetOutput(flagOutput(args))
	detach := flags.Bool("detach", false, "return after the daemon accepts the response")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), `Usage: pearl respond [--detach] [job-id]

Answer a paused job or send a follow-up to a finished job.
Omit the job ID when exactly one job is waiting in this workspace.
Use the editor or pipe a multiline answer on stdin (up to 1 MB).

By default, Pearl streams the job's output. Use --detach to return
as soon as the daemon accepts the response. Use pearl attach <job-id>
to watch the job later.

  pearl respond
  echo "Use blue" | pearl respond --detach design-review`)
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	args = flags.Args()
	if len(args) > 1 {
		flags.Usage()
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
		if !*detach {
			fmt.Fprintf(os.Stdout, "Job: %s\n%s\nAnswer: ", job.ID, responseQuestion(job))
		}
		answer, err = readResponse(os.Stdin)
	}
	if err != nil {
		return printError("Respond", err)
	}
	return respondWithClient(client, job.ID, answer, *detach)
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
