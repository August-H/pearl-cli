package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"text/tabwriter"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/daemon"
	"github.com/August-H/pearl-cli/internal/pearlpaths"
	"github.com/August-H/pearl-cli/internal/store"
)

type retryOutputRunner struct {
	mu       sync.Mutex
	attempts int
}

type preflightFailureRunner struct{}

func (preflightFailureRunner) Run(
	context.Context,
	store.Job,
	agent.EventSink,
	agent.CheckpointStore,
) (string, error) {
	return "", errors.New("agent could not start")
}

type answerRunner struct{}

type jobDetailsRunner struct{}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (run roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return run(request)
}

func (answerRunner) Run(
	_ context.Context,
	_ store.Job,
	events agent.EventSink,
	_ agent.CheckpointStore,
) (string, error) {
	if err := events(agent.AgentEvent{Type: "answer", Data: "job finished"}); err != nil {
		return "", err
	}
	return "job finished", nil
}

func (jobDetailsRunner) Run(
	ctx context.Context,
	job store.Job,
	_ agent.EventSink,
	state agent.CheckpointStore,
) (string, error) {
	if err := os.MkdirAll(filepath.Join(job.WorkspaceRoot, "docs"), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(job.WorkspaceRoot, "docs", "readme.md"), []byte("updated\n"), 0o644); err != nil {
		return "", err
	}
	transcript := []byte(`[
  {"role":"user","content":"update the docs"},
  {"role":"assistant","reasoning":"I should update the requested file.","tool_calls":[{"id":"call-create","type":"function","function":{"name":"create_file","arguments":"{\"relative_path\":\"docs/readme.md\"}"}}]},
  {"role":"tool","name":"create_file","tool_call_id":"call-create","content":"{\"success\":true,\"result\":\"Successfully created file at: docs/readme.md\"}"},
  {"role":"assistant","content":"Updated the docs."}
]`)
	if err := state.SaveTranscript(ctx, job.ID, transcript); err != nil {
		return "", err
	}
	if err := state.SaveToolResult(
		ctx,
		job.ID,
		"call-create",
		"create_file",
		`{"relative_path":"docs/readme.md"}`,
		[]byte(`{"success":true,"result":"Successfully created file at: docs/readme.md"}`),
	); err != nil {
		return "", err
	}
	if err := state.SaveToolResult(
		ctx,
		job.ID,
		"call-write",
		"write_to_file",
		`{"relative_path":"docs/readme.md","content":"updated"}`,
		[]byte(`{"success":true,"result":"Successfully wrote file at: docs/readme.md"}`),
	); err != nil {
		return "", err
	}
	return "Updated the docs.", nil
}

type userInputRunner struct {
	mu       sync.Mutex
	attempts int
}

func (r *userInputRunner) Run(
	ctx context.Context,
	job store.Job,
	events agent.EventSink,
	state agent.CheckpointStore,
) (string, error) {
	r.mu.Lock()
	r.attempts++
	attempt := r.attempts
	r.mu.Unlock()
	if attempt == 1 {
		return "", &agent.UserInputRequiredError{
			ToolCallID: "call-input",
			Question:   "Which color should I use?",
		}
	}
	response, found, err := state.LoadUserInputResponse(ctx, job.ID, "call-input")
	if err != nil {
		return "", err
	}
	if !found {
		return "", errors.New("resumed job did not receive the user response")
	}
	answer := "continued with " + response
	if err := events(agent.AgentEvent{Type: "answer", Data: answer}); err != nil {
		return "", err
	}
	return answer, nil
}

func (r *retryOutputRunner) Run(
	_ context.Context,
	_ store.Job,
	events agent.EventSink,
	_ agent.CheckpointStore,
) (string, error) {
	r.mu.Lock()
	r.attempts++
	attempt := r.attempts
	r.mu.Unlock()

	if attempt == 1 {
		if err := events(agent.AgentEvent{Type: "answer", Data: "old attempt output"}); err != nil {
			return "", err
		}
		return "", errors.New("first attempt failed")
	}
	if err := events(agent.AgentEvent{Type: "answer", Data: "retried output"}); err != nil {
		return "", err
	}
	return "retried output", nil
}

func TestRetryStreamsOnlyRetriedAttemptOutput(t *testing.T) {
	client := startTestDaemon(t, &retryOutputRunner{})
	job, err := client.submit(context.Background(), "retry me", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.startJob(context.Background(), job.ID); err != nil {
		t.Fatal(err)
	}
	waitForTestJobStatus(t, client, job.ID, store.JobFailed)

	output, exitCode := captureTestStdout(t, func() int {
		return changeJob(job.ID, "retry")
	})
	if exitCode != 0 {
		t.Fatalf("retry exit code = %d, output = %q", exitCode, output)
	}
	if !strings.Contains(output, "retried output") {
		t.Fatalf("retry output = %q, want retried answer", output)
	}
	if strings.Contains(output, "old attempt output") {
		t.Fatalf("retry replayed old attempt output: %q", output)
	}
}

func TestRunCommandRetriesFailedJob(t *testing.T) {
	client := startTestDaemon(t, &retryOutputRunner{})
	job, err := client.submit(context.Background(), "retry through run", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.startJob(context.Background(), job.ID); err != nil {
		t.Fatal(err)
	}
	waitForTestJobStatus(t, client, job.ID, store.JobFailed)

	output, exitCode := captureTestStdout(t, func() int {
		return Run([]string{"run", job.ID})
	})
	if exitCode != 0 || !strings.Contains(output, "retried output") {
		t.Fatalf("run retry exit=%d output=%q", exitCode, output)
	}
	if strings.Contains(output, "old attempt output") {
		t.Fatalf("run replayed the failed attempt: %q", output)
	}
}

func TestJobWithoutAgentOutputBecomesFailed(t *testing.T) {
	client := startTestDaemon(t, preflightFailureRunner{})
	directory := t.TempDir()
	t.Chdir(directory)
	job, err := client.submit(context.Background(), "wait to run", directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.startJob(context.Background(), job.ID); err != nil {
		t.Fatal(err)
	}
	waitForTestJobStatus(t, client, job.ID, store.JobFailed)

	boardOutput, exitCode := captureTestStdout(t, func() int { return listJobs(false) })
	if exitCode != 0 || !strings.Contains(boardOutput, store.JobFailed) ||
		strings.Contains(boardOutput, store.JobPending) {
		t.Fatalf("job board exit=%d output=%q", exitCode, boardOutput)
	}
}

func TestDaemonClientArchivesAJob(t *testing.T) {
	client := startTestDaemon(t, answerRunner{})
	job, err := client.submitNamed(
		context.Background(), "archive-me", "temporary job", t.TempDir(),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.archiveJob(context.Background(), job.ID); err != nil {
		t.Fatal(err)
	}
	archived, err := client.archivedJobs(context.Background())
	if err != nil || len(archived) != 1 || archived[0].ID != job.ID ||
		archived[0].ArchivedAt == nil {
		t.Fatalf("archived jobs = %#v, err=%v", archived, err)
	}
	jobs, err := client.jobs(context.Background())
	if err != nil || len(jobs) != 0 {
		t.Fatalf("regular jobs after archive = %#v, err=%v", jobs, err)
	}
	output, exitCode := captureTestStdout(t, func() int {
		return listArchivedJobs(true)
	})
	if exitCode != 0 || !strings.Contains(output, job.ID) ||
		!strings.Contains(output, store.JobPending) {
		t.Fatalf("archive list exit=%d output=%q", exitCode, output)
	}
	details, err := client.jobDetails(context.Background(), job.ID)
	if err != nil || details.Job.ID != job.ID {
		t.Fatalf("archived job details = %#v, err=%v", details, err)
	}
	sections, err := buildJobViewSections(details)
	if err != nil || len(sections) == 0 ||
		!strings.Contains(strings.Join(sections[0].Lines, "\n"), "Archived:") {
		t.Fatalf("archived job overview = %#v, err=%v", sections, err)
	}
}

func TestDaemonClientListsMoreThanFiveHundredJobs(t *testing.T) {
	client := startTestDaemon(t, answerRunner{})
	workspace := t.TempDir()
	for index := 0; index < 501; index++ {
		name := fmt.Sprintf("page-%03d", index)
		if _, err := client.submitNamed(
			context.Background(), name, "pending pagination test", workspace,
		); err != nil {
			t.Fatalf("submit %s: %v", name, err)
		}
	}

	jobs, err := client.jobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 501 {
		t.Fatalf("listed %d jobs, want 501", len(jobs))
	}
	foundOldest := false
	for _, job := range jobs {
		if job.ID == "page-000" {
			foundOldest = true
			break
		}
	}
	if !foundOldest {
		t.Fatal("paginated job list omitted page-000")
	}
}

func TestDaemonClientStopsWhenOldDaemonRepeatsFirstPage(t *testing.T) {
	page := make([]store.Job, 500)
	for index := range page {
		page[index].ID = fmt.Sprintf("job-%03d", index)
	}
	body, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	client := &daemonClient{http: &http.Client{Transport: roundTripFunc(
		func(*http.Request) (*http.Response, error) {
			requests++
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		},
	)}}
	_, err = client.jobs(context.Background())
	if err == nil || !strings.Contains(err.Error(), "pearl daemon restart") {
		t.Fatalf("old daemon pagination error = %v", err)
	}
	if requests != 2 {
		t.Fatalf("old daemon received %d page requests, want 2", requests)
	}
}

func TestHelpListsEveryCommandWithoutAdvancedTopic(t *testing.T) {
	output, exitCode := captureTestStdout(t, func() int {
		return Run([]string{"help"})
	})
	if exitCode != 0 {
		t.Fatalf("help exit code = %d", exitCode)
	}
	for _, command := range []string{
		"pearl run", "<job-id>", "pearl job", "pearl auth login", "pearl model", "pearl jobs", "view <job-id>", "pearl archive", "pearl dashboard",
		"pearl attach", "pearl respond", "pearl cancel", "pearl retry",
		"pearl status", "pearl daemon", "run", "start", "stop", "restart",
		"status", "install", "uninstall", "pearl help",
	} {
		if !strings.Contains(output, command) {
			t.Fatalf("help output is missing %q:\n%s", command, output)
		}
	}
	if strings.Contains(output, "help advanced") {
		t.Fatalf("help output still references help advanced:\n%s", output)
	}
	if strings.Contains(output, "pearl goal") || strings.Contains(output, "saved goal") {
		t.Fatalf("help output still contains the goal command:\n%s", output)
	}
	if strings.Contains(output, "pearl schedule") {
		t.Fatalf("help output still contains the schedule command:\n%s", output)
	}
	if count := strings.Count(output, "pearl daemon"); count != 1 {
		t.Fatalf("pearl daemon appears %d times, want one grouped header:\n%s", count, output)
	}
}

func TestVersionCommandPrintsTheVersion(t *testing.T) {
	for _, arguments := range [][]string{
		{"version"}, {"-v"}, {"--version"},
	} {
		output, exitCode := captureTestStdout(t, func() int {
			return Run(arguments)
		})
		if exitCode != 0 || output != "pearl version "+version+"\n" {
			t.Fatalf("%v exit=%d output=%q", arguments, exitCode, output)
		}
	}
}

func TestBarePearlDefaultsToDashboard(t *testing.T) {
	output, exitCode := captureTestStderr(t, func() int {
		return Run(nil)
	})
	if exitCode != 1 || !strings.Contains(output, "Dashboard error: requires an interactive terminal") {
		t.Fatalf("bare pearl exit=%d output=%q", exitCode, output)
	}
	if strings.Contains(output, "Pearl CLI") {
		t.Fatalf("bare pearl printed help instead of opening the dashboard: %q", output)
	}
}

func TestInvalidCommandsShowShortHelpHint(t *testing.T) {
	tests := []struct {
		arguments []string
		command   string
	}{
		{arguments: []string{"frobnicate"}, command: "frobnicate"},
		{arguments: []string{"daemon", "frobnicate"}, command: "daemon frobnicate"},
		{arguments: []string{"schedule"}, command: "schedule"},
		{arguments: []string{"jobs", "frobnicate"}, command: "jobs frobnicate"},
	}
	for _, test := range tests {
		output, exitCode := captureTestStderr(t, func() int {
			return Run(test.arguments)
		})
		if exitCode != 2 {
			t.Fatalf("%q exit code = %d, want 2", test.command, exitCode)
		}
		want := fmt.Sprintf(
			"Invalid command %q. Use \"pearl help\" for more information.\n",
			test.command,
		)
		if output != want {
			t.Fatalf("%q output = %q, want %q", test.command, output, want)
		}
		if strings.Contains(output, "Pearl CLI") || strings.Contains(output, "Usage:") {
			t.Fatalf("%q printed the full help text: %q", test.command, output)
		}
	}
}

func TestJobsViewShowsTranscriptAndChangedFiles(t *testing.T) {
	client := startTestDaemon(t, jobDetailsRunner{})
	job, err := client.submitNamed(
		context.Background(), "docs-job", "update the docs", t.TempDir(),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.startJob(context.Background(), job.ID); err != nil {
		t.Fatal(err)
	}
	waitForTestJobStatus(t, client, job.ID, store.JobCompleted)
	details, err := client.jobDetails(context.Background(), job.ID)
	if err != nil || len(details.ChangeRuns) != 1 || len(details.ChangeRuns[0].Report.Changes) != 1 {
		t.Fatalf("captured changes = %+v, err = %v", details.ChangeRuns, err)
	}

	output, exitCode := captureTestStdout(t, func() int {
		return Run([]string{"jobs", "view", job.ID})
	})
	if exitCode != 0 {
		t.Fatalf("jobs view exit=%d output=%q", exitCode, output)
	}
	for _, expected := range []string{
		"Job: docs-job",
		"Status: completed",
		"Directory:",
		"Changed files",
		"created",
		"docs/readme.md",
		"Diffs",
		"+updated",
		"Tool activity",
		"create_file docs/readme.md  ok",
		"write_to_file docs/readme.md  ok",
		"Transcript",
		"[user]",
		"update the docs",
		"[assistant reasoning]",
		"[assistant]",
		"Updated the docs.",
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("jobs view output is missing %q:\n%s", expected, output)
		}
	}
}

func TestJobCommandCreatesNamedDetachedJob(t *testing.T) {
	client := startTestDaemon(t, &userInputRunner{})
	output, exitCode := captureTestStdout(t, func() int {
		return Run([]string{"job", "-n", "release prep", "ship", "it"})
	})
	if exitCode != 0 {
		t.Fatalf("job exit code = %d, output = %q", exitCode, output)
	}
	if !strings.Contains(output, "Job: release prep") || strings.Contains(output, "Name:") {
		t.Fatalf("job output = %q", output)
	}

	jobs, err := client.jobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ID != "release prep" || jobs[0].Prompt != "ship it" ||
		jobs[0].Status != store.JobPending {
		t.Fatalf("created jobs = %#v", jobs)
	}
	loaded, err := client.job(context.Background(), "release prep")
	if err != nil || loaded.ID != "release prep" {
		t.Fatalf("load custom job ID = %#v, err=%v", loaded, err)
	}
	boardOutput, exitCode := captureTestStdout(t, func() int { return listJobs(false) })
	if exitCode != 0 || !strings.Contains(boardOutput, "release prep") {
		t.Fatalf("job board exit=%d output=%q", exitCode, boardOutput)
	}
	header, _, _ := strings.Cut(boardOutput, "\n")
	if strings.Contains(header, "NAME") {
		t.Fatalf("job board still has a separate name column: %q", header)
	}
	if strings.Contains(header, "WORKSPACE") {
		t.Fatalf("job board still has a workspace column: %q", header)
	}
	if strings.Contains(header, "QUESTION") {
		t.Fatalf("job board still has a question column: %q", header)
	}
}

func TestFlagLikeJobNamesAreRejectedAndViewKeepsExistingIDs(t *testing.T) {
	output, exitCode := captureTestStderr(t, func() int {
		return Run([]string{"job", "-n=-a", "dash identifier"})
	})
	if exitCode != 1 || !strings.Contains(output, "cannot begin with a hyphen") {
		t.Fatalf("flag-like job name exit=%d output=%q", exitCode, output)
	}

	showAll, rest := parseJobsArguments([]string{"view", "-a"})
	if showAll || len(rest) != 2 || rest[0] != "view" || rest[1] != "-a" {
		t.Fatalf("jobs view -a parsed as showAll=%v rest=%q", showAll, rest)
	}
	showAll, rest = parseJobsArguments([]string{"--all", "view", "alpha"})
	if !showAll || len(rest) != 2 || rest[0] != "view" || rest[1] != "alpha" {
		t.Fatalf("jobs --all view alpha parsed as showAll=%v rest=%q", showAll, rest)
	}
}

func TestRunCommandRunsPendingAndCompletedJobByID(t *testing.T) {
	startTestDaemon(t, answerRunner{})
	if output, exitCode := captureTestStdout(t, func() int {
		return Run([]string{"job", "-n", "release prep", "ship", "it"})
	}); exitCode != 0 || !strings.Contains(output, "Job: release prep") {
		t.Fatalf("job exit=%d output=%q", exitCode, output)
	}

	output, exitCode := captureTestStdout(t, func() int {
		return Run([]string{"run", "release prep"})
	})
	if exitCode != 0 || !strings.Contains(output, "Job: release prep") ||
		!strings.Contains(output, "job finished") {
		t.Fatalf("run exit=%d output=%q", exitCode, output)
	}

	rerunOutput, rerunExitCode := captureTestStdout(t, func() int {
		return Run([]string{"run", "release prep"})
	})
	if rerunExitCode != 0 || !strings.Contains(rerunOutput, "job finished") {
		t.Fatalf("rerun exit=%d output=%q", rerunExitCode, rerunOutput)
	}
}

func TestRestartDaemonWaitsForShutdownBeforeStarting(t *testing.T) {
	client := startTestDaemon(t, answerRunner{})
	started := false
	output, exitCode := captureTestStdout(t, func() int {
		return restartDaemonWithStart(func() int {
			started = true
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			_, err := client.status(ctx)
			cancel()
			if err == nil {
				t.Error("replacement started while the old daemon was still reachable")
			}
			return 0
		})
	})
	if exitCode != 0 || !started || !strings.Contains(output, "Pearl daemon is stopping") {
		t.Fatalf("restart exit=%d started=%v output=%q", exitCode, started, output)
	}
}

func TestJobBoardStatusUsesStateColors(t *testing.T) {
	tests := []struct {
		status string
		color  string
	}{
		{status: store.JobRunning, color: ansiGreen},
		{status: store.JobQueued, color: ansiYellow},
		{status: store.JobPending, color: ansiYellow},
		{status: store.JobWaitingInput, color: ansiMagenta},
		{status: store.JobFailed, color: ansiRed},
	}
	for _, test := range tests {
		colored := jobBoardStatus(test.status, true)
		if !strings.Contains(colored, test.color) || !strings.Contains(colored, test.status) {
			t.Fatalf("colored status %q = %q", test.status, colored)
		}
		plain := jobBoardStatus(test.status, false)
		if plain != test.status || strings.Contains(plain, "\x1b[") {
			t.Fatalf("plain status %q = %q", test.status, plain)
		}
	}
}

func TestJobBoardColorMarkersDoNotLeakIntoOutput(t *testing.T) {
	var output bytes.Buffer
	writer := tabwriter.NewWriter(&output, 0, 4, 2, ' ', tabwriter.StripEscape)
	fmt.Fprintf(writer, "ID\t%s\njob_1\t%s\n",
		jobBoardPaint(true, ansiBold+ansiCyan, "STATUS"),
		jobBoardStatus(store.JobCompleted, true),
	)
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "ÿ") || bytes.Contains(output.Bytes(), []byte{tabwriter.Escape}) {
		t.Fatalf("job table leaked tabwriter escape markers: %q", output.String())
	}
	if !strings.Contains(output.String(), ansiGreen+store.JobCompleted) {
		t.Fatalf("job table lost status color: %q", output.String())
	}
}

func TestFormatJobCreatedAtUsesReadableLocalTimeWithoutSeconds(t *testing.T) {
	createdAt := time.Date(2026, time.August, 19, 13, 5, 47, 0, time.Local)
	if got, want := formatJobCreatedAt(createdAt), "August 19 1:05pm"; got != want {
		t.Fatalf("formatJobCreatedAt() = %q, want %q", got, want)
	}
}

func TestWaitingJobAppearsOnBoardAndRespondStreamsContinuation(t *testing.T) {
	client := startTestDaemon(t, &userInputRunner{})
	directory := t.TempDir()
	t.Chdir(directory)
	job, err := client.submit(context.Background(), "pick a color", directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.startJob(context.Background(), job.ID); err != nil {
		t.Fatal(err)
	}
	waitForTestJobStatus(t, client, job.ID, store.JobWaitingInput)

	attachOutput, exitCode := captureTestStdout(t, func() int {
		return attachWithClient(client, job.ID)
	})
	if exitCode != 0 || !strings.Contains(attachOutput, "Which color should I use?") ||
		!strings.Contains(attachOutput, "pearl respond "+shellEscapeArgument(job.ID)) {
		t.Fatalf("waiting attach exit=%d output=%q", exitCode, attachOutput)
	}

	boardOutput, exitCode := captureTestStdout(t, func() int { return listJobs(false) })
	if exitCode != 0 || !strings.Contains(boardOutput, store.JobWaitingInput) ||
		strings.Contains(boardOutput, "Which color should I use?") {
		t.Fatalf("job board exit=%d output=%q", exitCode, boardOutput)
	}

	responseOutput, exitCode := captureTestStdout(t, func() int {
		return respondToJob(job.ID, "Blue")
	})
	if exitCode != 0 || !strings.Contains(responseOutput, "continued with Blue") {
		t.Fatalf("respond exit=%d output=%q", exitCode, responseOutput)
	}
	waitForTestJobStatus(t, client, job.ID, store.JobCompleted)
}

func TestJobsBoardScopesToCurrentWorkspaceByDefault(t *testing.T) {
	client := startTestDaemon(t, answerRunner{})
	local := t.TempDir()
	other := t.TempDir()
	t.Chdir(local)
	ctx := context.Background()
	localJob, err := client.submitNamed(ctx, "local job", "here", local)
	if err != nil {
		t.Fatal(err)
	}
	farJob, err := client.submitNamed(ctx, "far job", "away", other)
	if err != nil {
		t.Fatal(err)
	}
	for _, jobID := range []string{localJob.ID, farJob.ID} {
		if _, _, err := client.startJob(ctx, jobID); err != nil {
			t.Fatal(err)
		}
	}
	waitForTestJobStatus(t, client, localJob.ID, store.JobCompleted)
	waitForTestJobStatus(t, client, farJob.ID, store.JobCompleted)

	boardOutput, exitCode := captureTestStdout(t, func() int {
		return Run([]string{"jobs"})
	})
	if exitCode != 0 || !strings.Contains(boardOutput, "local job") {
		t.Fatalf("scoped board exit=%d output=%q", exitCode, boardOutput)
	}
	if strings.Contains(boardOutput, "far job") || strings.Contains(boardOutput, "WORKSPACE") {
		t.Fatalf("scoped board leaked other workspaces: %q", boardOutput)
	}

	allOutput, exitCode := captureTestStdout(t, func() int {
		return Run([]string{"jobs", "--all"})
	})
	if exitCode != 0 || !strings.Contains(allOutput, "local job") ||
		!strings.Contains(allOutput, "far job") ||
		!strings.Contains(allOutput, "WORKSPACE") {
		t.Fatalf("--all board exit=%d output=%q", exitCode, allOutput)
	}

	if err := client.archiveJob(ctx, farJob.ID); err != nil {
		t.Fatal(err)
	}
	archiveOutput, exitCode := captureTestStdout(t, func() int {
		return Run([]string{"archive"})
	})
	if exitCode != 0 || strings.Contains(archiveOutput, "far job") {
		t.Fatalf("scoped archive exit=%d output=%q", exitCode, archiveOutput)
	}
	archiveAllOutput, exitCode := captureTestStdout(t, func() int {
		return Run([]string{"archive", "--all"})
	})
	if exitCode != 0 || !strings.Contains(archiveAllOutput, "far job") {
		t.Fatalf("--all archive exit=%d output=%q", exitCode, archiveAllOutput)
	}
}

func TestStopDaemonIsIdempotentWhenAlreadyStopped(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	output, exitCode := captureTestStdout(t, stopDaemon)
	if exitCode != 0 || output != "Pearl daemon is already stopped\n" {
		t.Fatalf("stop stopped daemon exit=%d output=%q", exitCode, output)
	}
}

func TestStatusListsWaitingJobsFromEveryWorkspace(t *testing.T) {
	client := startTestDaemon(t, &userInputRunner{})
	other := t.TempDir()
	job, err := client.submit(context.Background(), "pick a color", other)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.startJob(context.Background(), job.ID); err != nil {
		t.Fatal(err)
	}
	waitForTestJobStatus(t, client, job.ID, store.JobWaitingInput)

	output, exitCode := captureTestStdout(t, func() int {
		return Run([]string{"status"})
	})
	if exitCode != 0 {
		t.Fatalf("status exit code = %d", exitCode)
	}
	if !strings.Contains(output, "Waiting for input:") ||
		!strings.Contains(output, job.ID) {
		t.Fatalf("status output is missing the waiting job ID:\n%s", output)
	}
}

func startTestDaemon(t *testing.T, runner daemon.AgentRunner) *daemonClient {
	t.Helper()
	configDirectory := socketTempDir(t, "pearl-cli-test-")
	t.Setenv("PEARL_CONFIG_DIR", configDirectory)
	paths, err := pearlpaths.Resolve()
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	daemonResult := make(chan error, 1)
	go func() {
		daemonResult <- daemon.Run(ctx, paths, runner)
	}()
	t.Cleanup(func() {
		cancel()
		// Run allows ten seconds for HTTP shutdown, including unfinished requests.
		// Give it time to finish that grace period before reporting a stuck daemon.
		select {
		case err := <-daemonResult:
			if err != nil {
				t.Errorf("stop daemon: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Error("daemon did not stop")
		}
	})

	return waitForTestDaemon(t)
}

func waitForTestDaemon(t *testing.T) *daemonClient {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		client, err := newDaemonClient()
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			_, statusErr := client.status(ctx)
			cancel()
			if statusErr == nil {
				return client
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("daemon did not start")
	return nil
}

func waitForTestJobStatus(t *testing.T, client *daemonClient, jobID, status string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		job, err := client.job(context.Background(), jobID)
		if err == nil && job.Status == status {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %s did not reach status %s", jobID, status)
}

func captureTestStdout(t *testing.T, run func() int) (string, int) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stdout
	os.Stdout = writer
	exitCode := run()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdout = original
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	return string(output), exitCode
}

func captureTestStderr(t *testing.T, run func() int) (string, int) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stderr
	os.Stderr = writer
	exitCode := run()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stderr = original
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	return string(output), exitCode
}

// socketTempDir makes a temp folder for a daemon socket. Unix socket paths are
// limited to about 104 bytes, and macOS's default temp folder is too long.
func socketTempDir(t *testing.T, prefix string) string {
	t.Helper()
	parent := "/tmp"
	if runtime.GOOS == "windows" {
		parent = ""
	}
	directory, err := os.MkdirTemp(parent, prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return directory
}

func TestHelpTopicsPrintToStdout(t *testing.T) {
	for _, topic := range [][]string{
		{"help", "run"}, {"run", "--help"},
		{"help", "job"}, {"job", "--help"},
		{"help", "update"}, {"help", "autonomous"},
		{"help", "attach"}, {"help", "daemon", "start"},
	} {
		var output string
		var exitCode int
		errorOutput, _ := captureTestStderr(t, func() int {
			output, exitCode = captureTestStdout(t, func() int { return Run(topic) })
			return exitCode
		})
		if exitCode != 0 {
			t.Errorf("%v exit code = %d", topic, exitCode)
		}
		if !strings.Contains(output, "pearl") {
			t.Errorf("%v stdout = %q", topic, output)
		}
		if errorOutput != "" {
			t.Errorf("%v stderr = %q", topic, errorOutput)
		}
	}
}

func TestHelpNeverRunsASubcommand(t *testing.T) {
	for _, topic := range [][]string{
		{"help", "auth", "logout"}, {"help", "folder", "create"}, {"help", "a", "b", "c"},
	} {
		errorOutput, exitCode := captureTestStderr(t, func() int { return Run(topic) })
		if exitCode != 2 || !strings.Contains(errorOutput, "Usage: pearl help") {
			t.Errorf("%v exit code = %d, stderr = %q", topic, exitCode, errorOutput)
		}
	}
}

func TestAttachStreamPrinterResetsSectionBeforeToolCached(t *testing.T) {
	var out, errOut bytes.Buffer
	printer := &attachStreamPrinter{out: &out, errOut: &errOut, color: false}
	for _, event := range []store.Event{
		{Type: "reasoning", Data: "thinking..."},
		{Type: "tool_cached", Data: "read_file main.go"},
		{Type: "reasoning", Data: "continuing"},
	} {
		if err := printer.handle(event); err != nil {
			t.Fatal(err)
		}
	}
	printer.endSection()

	want := "[reasoning]\nthinking...\n[tool cached] read_file main.go\n[reasoning]\ncontinuing\n"
	if out.String() != want {
		t.Fatalf("stream output = %q, want %q", out.String(), want)
	}
}

func TestAttachStreamPrinterStylesTTYSectionsAndStaysPlainWhenColorDisabled(t *testing.T) {
	events := []store.Event{
		{Type: "run_config", Data: `{"provider":"claude","model":"claude-opus-4-5","harness":"claude","policy":"workspace only"}`},
		{Type: "reasoning", Data: "checking tests"},
		{Type: "tool", Data: "read_file main.go"},
		{Type: "tool_cached", Data: "read_file go.mod"},
		{Type: "context", Data: "compacted 12 messages"},
		{Type: "recovery", Data: "retrying after transient error"},
		{Type: "verification", Data: `{"status":"passed","command":"go test ./..."}`},
		{Type: "verification", Data: `{"status":"failed","command":"go test ./cli"}`},
		{Type: "input_required", Data: "Which target should I build?"},
		{Type: "answer", Data: "All done."},
	}

	var coloredOut, coloredErr bytes.Buffer
	colored := &attachStreamPrinter{out: &coloredOut, errOut: &coloredErr, color: true}
	for _, event := range events {
		if err := colored.handle(event); err != nil {
			t.Fatal(err)
		}
	}
	colored.endSection()

	gotColor := coloredOut.String()
	for _, want := range []string{
		"[policy] workspace only",
		ansiDim + "[reasoning]" + ansiReset,
		ansiDim + "checking tests" + ansiReset,
		ansiDim + "[tool] read_file main.go" + ansiReset,
		ansiDim + "[tool cached] read_file go.mod" + ansiReset,
		ansiDim + "[context] compacted 12 messages" + ansiReset,
		ansiYellow + "[recovery] retrying after transient error" + ansiReset,
		ansiGreen + "[tests] passed" + ansiReset + ": go test ./...",
		ansiRed + "[tests] failed" + ansiReset + ": go test ./cli",
		ansiBold + ansiMagenta + "[input required]" + ansiReset + "\nWhich target should I build?",
		ansiBold + ansiCyan + "[answer]" + ansiReset + "\nAll done.",
	} {
		if !strings.Contains(gotColor, want) {
			t.Fatalf("colored stream output missing %q:\n%q", want, gotColor)
		}
	}

	var plainOut, plainErr bytes.Buffer
	plain := &attachStreamPrinter{out: &plainOut, errOut: &plainErr, color: false}
	for _, event := range events {
		if err := plain.handle(event); err != nil {
			t.Fatal(err)
		}
	}
	plain.endSection()

	if strings.Contains(plainOut.String(), "\x1b[") {
		t.Fatalf("plain stream output leaked ANSI escapes:\n%q", plainOut.String())
	}
	for _, want := range []string{
		"[reasoning]\nchecking tests\n",
		"[tool] read_file main.go\n",
		"[tool cached] read_file go.mod\n",
		"[context] compacted 12 messages\n",
		"[recovery] retrying after transient error\n",
		"[tests] passed: go test ./...\n",
		"[tests] failed: go test ./cli\n",
		"[input required]\nWhich target should I build?\n",
		"[answer]\nAll done.\n",
	} {
		if !strings.Contains(plainOut.String(), want) {
			t.Fatalf("plain stream output missing %q:\n%q", want, plainOut.String())
		}
	}
}

type blockingAttachRunner struct {
	started chan struct{}
	release chan struct{}
}

func (r *blockingAttachRunner) Run(
	ctx context.Context,
	_ store.Job,
	events agent.EventSink,
	_ agent.CheckpointStore,
) (string, error) {
	_ = events(agent.AgentEvent{Type: "answer", Data: "working..."})
	select {
	case <-r.started:
	default:
		close(r.started)
	}
	select {
	case <-r.release:
		return "done", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestAttachContextCancelDetachesCleanlyWhileRunningOrQueued(t *testing.T) {
	runner := &blockingAttachRunner{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	t.Cleanup(func() { close(runner.release) })

	client := startTestDaemon(t, runner)
	job, err := client.submitNamed(context.Background(), "long-job", "work hard", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.startJob(context.Background(), job.ID); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	waitForTestJobStatus(t, client, job.ID, store.JobRunning)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out, errOut bytes.Buffer
	exitCode := attachWithClientContext(ctx, client, job.ID, 0, &out, &errOut, false)
	if exitCode != 0 {
		t.Fatalf("detached running job exit = %d, want 0; out=%q err=%q", exitCode, out.String(), errOut.String())
	}
	if errOut.String() != "" {
		t.Fatalf("detached running job wrote stderr: %q", errOut.String())
	}
	wantRunning := fmt.Sprintf("Detached. Job long-job is still running in the background.\n  Reattach: pearl attach %[1]s\n  Cancel:   pearl cancel %[1]s\n", shellEscapeArgument("long-job"))
	if !strings.Contains(out.String(), wantRunning) {
		t.Fatalf("detached running output = %q, want %q", out.String(), wantRunning)
	}

	// Verify queued status and escaped job IDs with spaces.
	queuedJobBody, err := json.Marshal(store.Job{ID: "release prep", Status: store.JobQueued})
	if err != nil {
		t.Fatal(err)
	}
	mockClient := &daemonClient{http: &http.Client{Transport: roundTripFunc(
		func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/events") {
				return nil, context.Canceled
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(queuedJobBody)),
				Header:     make(http.Header),
			}, nil
		},
	)}}
	out.Reset()
	errOut.Reset()
	exitCode = attachWithClientContext(context.Background(), mockClient, "release prep", 0, &out, &errOut, false)
	if exitCode != 0 || errOut.String() != "" {
		t.Fatalf("detached queued job exit=%d out=%q err=%q", exitCode, out.String(), errOut.String())
	}
	wantQueued := fmt.Sprintf("Detached. Job release prep is still queued in the background.\n  Reattach: pearl attach %[1]s\n  Cancel:   pearl cancel %[1]s\n", shellEscapeArgument("release prep"))
	if out.String() != wantQueued {
		t.Fatalf("detached queued output = %q, want %q", out.String(), wantQueued)
	}
}

func TestRetryEnsuresDaemonRunning(t *testing.T) {
	ensured := 0
	stderr, exitCode := captureTestStderr(t, func() int {
		return changeJobWithEnsureDaemon("job-1", "retry", func() error {
			ensured++
			return errors.New("daemon start failed")
		})
	})
	if ensured != 1 || exitCode != 1 || !strings.Contains(stderr, "Job error: daemon start failed") {
		t.Fatalf("retry ensure=%d exit=%d stderr=%q", ensured, exitCode, stderr)
	}

	cancelEnsured := false
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	_, _ = captureTestStderr(t, func() int {
		return changeJobWithEnsureDaemon("job-1", "cancel", func() error {
			cancelEnsured = true
			return nil
		})
	})
	if cancelEnsured {
		t.Fatal("cancel unexpectedly attempted to start the daemon")
	}
}

func TestRunDetachPrintsAttachHint(t *testing.T) {
	startTestDaemon(t, answerRunner{})
	for _, id := range []string{"quick-job", "release prep", "ship; draft & review"} {
		want := "Attach: pearl attach '" + id + "'"
		if runtime.GOOS == "windows" {
			want = `Attach: pearl attach "` + id + `"`
		}
		if output, exitCode := captureTestStdout(t, func() int {
			return Run([]string{"job", "-n", id, "ship", "it"})
		}); exitCode != 0 || !strings.Contains(output, "Job: "+id) {
			t.Fatalf("job %q exit=%d output=%q", id, exitCode, output)
		}
		output, exitCode := captureTestStdout(t, func() int {
			return Run([]string{"run", "--detach", id})
		})
		if exitCode != 0 || !strings.Contains(output, "Job: "+id) || !strings.Contains(output, want) {
			t.Fatalf("run --detach %q exit=%d output=%q, want %q", id, exitCode, output, want)
		}
	}
}
