package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/August-H/pearl-cli/internal/store"
	"github.com/August-H/pearl-cli/internal/verification"
	"golang.org/x/term"
)

// Injected at build time with -ldflags "-X github.com/August-H/pearl-cli/cli.version=..."
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

const usage = `Pearl CLI

Usage:
  pearl --workspace <path> <command>                      Run a command in a workspace
  pearl job "prompt" [-n name] [-d | --workspace path]    Create a pending job
    -f, --folder name                                     Create the job in a folder
  pearl folder [list] [--search text] [--json]             Find folders by name or directory
    create <name> [-d | --workspace path]                   Create a folder for a directory
    edit <name> [--workspace path]                         Change a folder's directory
    remove <name>                                          Remove a folder and keep its jobs
  pearl run [--detach] <job-id>                            Run or retry a job
  pearl auth login chatgpt|claude|antigravity              Sign in; its models appear in pearl model
  pearl auth [status|accounts|use <id>|logout]             Manage sign-ins and CLI connections
  pearl model [--list] [--set <model-id>]                  Browse and set the model
  pearl usage [chatgpt|claude|antigravity]                 Show your plan's usage limits
  pearl accounts                                           Show every signed-in account and its limits
  pearl skills [list | path]                               Open the folder for skill files
  pearl jobs [--all]                                       List jobs for this directory
    view <job-id>                                           Show job details and transcript
  pearl archive [--all]                                    List archived jobs
  pearl dashboard                                          Watch and control active jobs
  pearl attach <job-id>                                    Stream a job's output
  pearl respond [--detach] [job-id]                        Answer a paused job or send a follow-up
  pearl cancel <job-id>                                    Cancel a job
  pearl retry <job-id>                                     Retry a finished job and stream its output
  pearl status                                             Show daemon and queue status
  pearl update [--check]                                   Update Pearl to the latest release
  pearl version                                            Show the Pearl version
  pearl autonomous ["goal"] | --latest | --resume <id>     Start or open an autonomous session
  pearl autonomous --status [--resume <id>] [--json]       Check the latest or a specific session

  pearl daemon                                             Manage the local background process
    run                                                    Run it in the foreground
    start                                                  Start it in the background
    stop                                                   Stop it
    restart                                                Restart it
    status                                                 Show its status
    install                                                Start it automatically at login
    uninstall                                              Remove the login service

  pearl help [command]                                     Show this help or a command's help

Inspection commands support --json: version, status, daemon status, jobs,
jobs view, folder list, and archive. Use <command> --help for command help.`

func Run(args []string) int {
	if len(args) >= 1 && args[0] == "--workspace" {
		if len(args) < 2 {
			return printError("Workspace", errors.New("usage: pearl --workspace <path> [command]"))
		}
		original, err := os.Getwd()
		if err != nil {
			return printError("Workspace", err)
		}
		if err := os.Chdir(args[1]); err != nil {
			return printError("Workspace", err)
		}
		defer os.Chdir(original)
		args = args[2:]
	}
	if len(args) >= 2 && args[0] == "--json" && args[1] == "autonomous" {
		return runAutonomous(append([]string{"--json"}, args[2:]...))
	}
	if commandHelp(args) {
		return 0
	}
	if len(args) > 0 && (slices.Contains([]string{"--json", "jobs", "archive", "folder", "folders", "status", "version"}, args[0]) ||
		(len(args) > 1 && args[0] == "daemon" && args[1] == "status")) {
		if jsonOutput, rest := extractJSONFlag(args); jsonOutput {
			return runJSONCommand(rest)
		}
	}
	if len(args) == 0 {
		return runDashboard(nil)
	}
	if args[0] == "help" {
		switch len(args) {
		case 1:
			fmt.Println(usage)
			return 0
		case 2:
			return Run([]string{args[1], "--help"})
		case 3:
			// Only known pairs: a command such as "auth logout" would run.
			if commandHelp([]string{args[1], args[2], "--help"}) {
				return 0
			}
		}
		fmt.Fprintln(os.Stderr, "Usage: pearl help [command]")
		return 2
	}
	if args[0] == "-h" || args[0] == "--help" {
		fmt.Println(usage)
		return 0
	}
	if args[0] == "version" || args[0] == "-v" || args[0] == "--version" {
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "Usage: pearl version")
			return 2
		}
		fmt.Println("pearl version " + version)
		if commit != "none" {
			fmt.Printf("commit %s, built %s\n", commit, date)
		}
		return 0
	}

	switch args[0] {
	case "auth":
		return runAuth(args[1:])
	case "model":
		return runModel(args[1:])
	case "usage":
		return runUsage(args[1:])
	case "accounts":
		return runAccounts(args[1:])
	case "job":
		return createJob(args[1:])
	case "folder", "folders":
		return runFolder(args[1:])
	case "skills", "skill":
		return runSkills(args[1:])
	case "run":
		return runJob(args[1:])
	case "daemon":
		return runDaemonCommand(args[1:])
	case "status":
		return printDaemonStatus()
	case "jobs":
		return runJobs(args[1:])
	case "archive":
		showAll, rest := parseShowAllFlag(args[1:])
		if len(rest) != 0 {
			fmt.Fprintln(os.Stderr, "Usage: pearl archive [--all]")
			return 2
		}
		return listArchivedJobs(showAll)
	case "dashboard":
		return runDashboard(args[1:])
	case "autonomous":
		return runAutonomous(args[1:])
	case "attach":
		if len(args) != 2 {
			fmt.Fprintln(os.Stderr, "Usage: pearl attach <job-id>")
			return 2
		}
		return attachJob(args[1])
	case "respond":
		return runRespond(args[1:])
	case "cancel", "retry":
		if len(args) != 2 {
			fmt.Fprintf(os.Stderr, "Usage: pearl %s <job-id>\n", args[0])
			return 2
		}
		return changeJob(args[1], args[0])
	case "update":
		return runUpdate(args[1:])
	default:
		return printInvalidCommand(args[0])
	}
}

func createJob(args []string) int {
	return createJobWithDirectoryPicker(args, chooseJobDirectory)
}

type trailingJobFlags struct {
	name            string
	chooseDirectory bool
	workspace       string
	folder          string
}

// splitTrailingJobFlags removes flags that follow the prompt, as in
// `pearl job "update the docs" -n docs --directory`. The flag package stops at
// the first non-flag argument, so these would otherwise join the prompt.
func splitTrailingJobFlags(args []string) ([]string, trailingJobFlags) {
	rest := args
	var trailing trailingJobFlags
	for len(rest) > 0 {
		last := rest[len(rest)-1]
		previous := ""
		if len(rest) >= 2 {
			previous = rest[len(rest)-2]
		}
		switch {
		case last == "-d" || last == "--directory":
			trailing.chooseDirectory = true
			rest = rest[:len(rest)-1]
		case strings.HasPrefix(last, "--workspace="):
			trailing.workspace = strings.TrimPrefix(last, "--workspace=")
			rest = rest[:len(rest)-1]
		case strings.HasPrefix(last, "-n="), strings.HasPrefix(last, "--name="):
			_, trailing.name, _ = strings.Cut(last, "=")
			rest = rest[:len(rest)-1]
		case strings.HasPrefix(last, "-f="), strings.HasPrefix(last, "--folder="):
			_, trailing.folder, _ = strings.Cut(last, "=")
			rest = rest[:len(rest)-1]
		case previous == "-f" || previous == "--folder":
			trailing.folder = last
			rest = rest[:len(rest)-2]
		case previous == "--workspace":
			trailing.workspace = last
			rest = rest[:len(rest)-2]
		case previous == "-n" || previous == "--name":
			trailing.name = last
			rest = rest[:len(rest)-2]
		default:
			return rest, trailing
		}
	}
	return rest, trailing
}

func createJobWithDirectoryPicker(
	args []string,
	pickDirectory func(string) (string, error),
) int {
	for _, argument := range args {
		if argument == "--harness" || strings.HasPrefix(argument, "--harness=") {
			return printError("Job", errors.New("the model decides the harness now; choose one with `pearl model`"))
		}
	}
	flags := flag.NewFlagSet("job", flag.ContinueOnError)
	flags.SetOutput(flagOutput(args))
	name := flags.String("n", "", "job ID, up to 20 characters")
	flags.StringVar(name, "name", "", "job ID, up to 20 characters")
	chooseDirectory := flags.Bool("d", false, "choose the job directory")
	workspacePath := flags.String("workspace", "", "workspace directory path (no picker)")
	flags.BoolVar(chooseDirectory, "directory", false, "choose the job directory")
	folder := flags.String("f", "", "folder to create the job in")
	flags.StringVar(folder, "folder", "", "folder to create the job in")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), `Usage: pearl job "prompt" [-n name] [-f folder | -d | --workspace path]`)
		fmt.Fprintln(flags.Output(), "  -n, --name name   Use a custom job ID, up to 20 characters")
		fmt.Fprintln(flags.Output(), "  -f, --folder name Create the job in a folder and use its directory")
		fmt.Fprintln(flags.Output(), "  -d, --directory   Open a directory picker")
		fmt.Fprintln(flags.Output(), "  --workspace path  Use a directory without opening a picker")
	}
	args, trailing := splitTrailingJobFlags(args)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if trailing.name != "" {
		*name = trailing.name
	}
	if trailing.chooseDirectory {
		*chooseDirectory = true
	}
	if trailing.workspace != "" {
		*workspacePath = trailing.workspace
	}
	if trailing.folder != "" {
		*folder = trailing.folder
	}
	prompt := strings.TrimSpace(strings.Join(flags.Args(), " "))
	if prompt == "" {
		flags.Usage()
		return 2
	}
	if err := store.ValidateJobName(*name); err != nil {
		return printError("Job", err)
	}
	if *chooseDirectory && *workspacePath != "" {
		return printError("Job", errors.New("use either --directory or --workspace"))
	}
	if *folder = strings.TrimSpace(*folder); *folder != "" {
		if *chooseDirectory || *workspacePath != "" {
			return printError("Job", errors.New("a folder sets the directory; drop --directory or --workspace"))
		}
		if err := ensureDaemonRunning(); err != nil {
			return printError("Job", err)
		}
		return createPendingJobInFolder(*name, prompt, "", *folder)
	}
	workspace, err := os.Getwd()
	if err != nil {
		return printError("Job", err)
	}
	if *workspacePath != "" {
		workspace, err = explicitWorkspace(*workspacePath)
		if err != nil {
			return printError("Workspace", err)
		}
	}
	if *chooseDirectory {
		workspace, err = pickDirectory(workspace)
		if errors.Is(err, errDirectoryPickerCancelled) {
			fmt.Fprintln(os.Stderr, "Directory selection cancelled")
			return 1
		}
		if err != nil {
			return printError("Directory", err)
		}
	}
	if err := ensureDaemonRunning(); err != nil {
		return printError("Job", err)
	}
	return createPendingJob(*name, prompt, workspace)
}

func runJob(args []string) int {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	flags.SetOutput(flagOutput(args))
	detach := flags.Bool("detach", false, "run without attaching")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: pearl run [--detach] <job-id>")
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	jobID := strings.TrimSpace(strings.Join(flags.Args(), " "))
	if jobID == "" {
		flags.Usage()
		return 2
	}
	if err := ensureDaemonRunning(); err != nil {
		return printError("Run", err)
	}
	client, err := newDaemonClient()
	if err != nil {
		return printError("Run", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	job, eventSequence, err := client.startJob(ctx, jobID)
	cancel()
	if err != nil {
		return printError("Run", err)
	}
	fmt.Println("Job:", job.ID)
	if *detach {
		fmt.Printf("Attach: %s\n", shellJobHint("attach", job.ID))
		return 0
	}
	return attachWithClientAfter(client, job.ID, eventSequence)
}

func ensureDaemonRunning() error {
	client, err := newDaemonClient()
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		_, statusErr := client.status(ctx)
		cancel()
		if statusErr == nil {
			return nil
		}
	}
	if exitCode := startDaemon(); exitCode != 0 {
		return errors.New("Pearl daemon could not be started")
	}
	return nil
}

func createPendingJob(name, prompt, workspace string) int {
	return createPendingJobInFolder(name, prompt, workspace, "")
}

func createPendingJobInFolder(name, prompt, workspace, folder string) int {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		fmt.Fprintln(os.Stderr, "Prompt cannot be empty")
		return 2
	}
	client, err := newDaemonClient()
	if err != nil {
		return printError("Pearl", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	job, err := client.submitJob(ctx, strings.TrimSpace(name), prompt, workspace, folder)
	cancel()
	if err != nil {
		return printError("Pearl", err)
	}
	fmt.Println("Job:", job.ID)
	if job.Folder != "" {
		fmt.Println("Folder:", job.Folder)
	}
	if job.WorkspaceRoot != "" {
		workspace = job.WorkspaceRoot
	}
	fmt.Println("Directory:", displayJobDirectory(workspace))
	if job.Harness != "" {
		fmt.Println("Harness:", harnessLabel(job.Harness))
	}
	return 0
}

func attachJob(jobID string) int {
	client, err := newDaemonClient()
	if err != nil {
		return printError("Attach", err)
	}
	return attachWithClient(client, jobID)
}

func attachWithClient(client *daemonClient, jobID string) int {
	return attachWithClientAfter(client, jobID, 0)
}

func attachWithClientAfter(client *daemonClient, jobID string, after int64) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	color := os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" &&
		term.IsTerminal(int(os.Stdout.Fd()))
	return attachWithClientContext(ctx, client, jobID, after, os.Stdout, os.Stderr, color)
}

type attachStreamPrinter struct {
	out            io.Writer
	errOut         io.Writer
	color          bool
	currentSection string
	live           bool
	models         []string
}

func (p *attachStreamPrinter) paint(code, value string) string {
	return dashboardPaint(p.color, code, value)
}

func (p *attachStreamPrinter) endSection() {
	if p.currentSection != "" {
		fmt.Fprintln(p.out)
		p.currentSection = ""
	}
}

func (p *attachStreamPrinter) handle(event store.Event) error {
	switch event.Type {
	case "run_config":
		var config struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
			Harness  string `json:"harness"`
			Policy   string `json:"policy"`
		}
		if json.Unmarshal([]byte(event.Data), &config) == nil {
			line := fmt.Sprintf("[run] %s · %s · Harness: %s",
				billingLabel(config.Provider), modelLabel(config.Model), harnessLabel(config.Harness))
			if config.Policy != "" {
				line += "\n[policy] " + dashboardText(config.Policy)
			}
			fmt.Fprintf(p.out, "\n%s\n", p.paint(ansiDim, line))
			p.currentSection = ""
		}
	case "verification":
		var check verification.Check
		if json.Unmarshal([]byte(event.Data), &check) == nil && check.Status != "not_run" {
			prefix := p.paint(jobVerificationColor(check.Status), "[tests] "+check.Status)
			fmt.Fprintf(p.out, "\n%s: %s\n", prefix, dashboardText(check.Command))
			p.currentSection = ""
		}
	case "recovery":
		fmt.Fprintf(p.out, "\n%s\n", p.paint(ansiYellow, "[recovery] "+event.Data))
		p.currentSection = ""
	case "worktree":
		p.endSection()
		fmt.Fprintln(p.out, p.paint(ansiCyan, "[worktree] "+event.Data))
	case "merge":
		p.endSection()
		fmt.Fprintln(p.out, p.paint(ansiCyan, "[merge] "+event.Data))
	case "live":
		p.live = true
	case "reasoning":
		if p.currentSection != "reasoning" {
			p.endSection()
			fmt.Fprintln(p.out, p.paint(ansiDim, "[reasoning]"))
			p.currentSection = "reasoning"
		}
		fmt.Fprint(p.out, p.paint(ansiDim, event.Data))
	case "answer":
		if p.currentSection != "answer" {
			p.endSection()
			fmt.Fprintln(p.out, p.paint(ansiBold+ansiCyan, "[answer]"))
			p.currentSection = "answer"
		}
		fmt.Fprint(p.out, event.Data)
	case "tool":
		p.endSection()
		fmt.Fprintln(p.out, p.paint(ansiDim, "[tool] "+event.Data))
	case "tool_cached":
		p.endSection()
		fmt.Fprintln(p.out, p.paint(ansiDim, "[tool cached] "+event.Data))
	case "context":
		p.endSection()
		fmt.Fprintln(p.out, p.paint(ansiDim, "[context] "+event.Data))
	case "review":
		p.endSection()
		fmt.Fprintln(p.out, p.paint(ansiDim, "[review] "+event.Data))
	case "model":
		if model := strings.TrimSpace(event.Data); model != "" && !slices.Contains(p.models, model) {
			p.models = append(p.models, model)
		}
	case "input_required":
		p.endSection()
		fmt.Fprintf(p.out, "%s\n%s\n", p.paint(ansiBold+ansiMagenta, "[input required]"), event.Data)
	case "user_input":
		p.endSection()
		fmt.Fprintf(p.out, "%s\n%s\n", p.paint(ansiBold+ansiBlue, "[user input]"), event.Data)
	case "error":
		if !p.live {
			return nil
		}
		p.endSection()
		fmt.Fprintln(p.errOut, "Agent error:", formatAgentError(event.Data))
		return nil
	}
	return nil
}

func attachWithClientContext(
	ctx context.Context,
	client *daemonClient,
	jobID string,
	after int64,
	out, errOut io.Writer,
	color bool,
) int {
	printer := &attachStreamPrinter{out: out, errOut: errOut, color: color}
	err := client.streamEvents(ctx, jobID, after, printer.handle)
	printer.endSection()
	if len(printer.models) > 0 {
		fmt.Fprintln(out)
		fmt.Fprintln(out, dashboardPaint(color, ansiBlue, attachModelLine(printer.models)))
	}
	detached := errors.Is(err, context.Canceled)
	if err != nil && !detached {
		fmt.Fprintf(errOut, "Attach error: %v\n", err)
		return 1
	}
	job, err := client.job(context.Background(), jobID)
	if err != nil {
		fmt.Fprintf(errOut, "Job error: %v\n", err)
		return 1
	}
	if detached && (job.Status == store.JobRunning || job.Status == store.JobQueued) {
		fmt.Fprintf(out,
			"Detached. Job %s is still %s in the background.\n  Reattach: %s\n  Cancel:   %s\n",
			job.ID, job.Status, shellJobHint("attach", job.ID), shellJobHint("cancel", job.ID),
		)
		return 0
	}
	if job.Status == store.JobCompleted {
		fmt.Fprintf(out, "Tests: %s\n", dashboardPaint(color, jobVerificationColor(job.Verification), jobVerificationLabel(job)))
		return 0
	}
	if job.Status == store.JobWaitingInput {
		fmt.Fprintf(out, "Job is paused. Open the answer editor with:\n  %s\n", shellJobHint("respond", job.ID))
		return 0
	}
	if job.Error != "" {
		fmt.Fprintln(errOut, "Job", job.Status+":", formatAgentError(job.Error))
	} else {
		fmt.Fprintln(errOut, "Job status:", job.Status)
	}
	return 1
}

func attachModelLine(models []string) string {
	label := "[model]"
	if len(models) > 1 {
		label = "[models]"
	}
	labels := make([]string, 0, len(models))
	for _, model := range models {
		labels = append(labels, modelLabel(model))
	}
	return label + " " + strings.Join(labels, ", ")
}

func listJobs(showAll bool) int {
	if err := ensureDaemonRunning(); err != nil {
		return printError("Jobs", err)
	}
	client, err := newDaemonClient()
	if err != nil {
		return printError("Jobs", err)
	}
	jobs, err := client.jobs(context.Background())
	if err != nil {
		return printError("Jobs", err)
	}
	if term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) {
		refresh := func() ([]store.Job, []store.Folder, error) {
			requestContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			refreshed, refreshErr := client.jobs(requestContext)
			if refreshErr != nil {
				return nil, nil, refreshErr
			}
			folders, _ := client.folders(requestContext)
			return refreshed, folders, nil
		}
		mode := jobsListMode{
			title: "Pearl", allowActions: true, workspace: currentWorkspace(),
			archiveJob: func(jobID string) error {
				requestContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				return client.archiveJob(requestContext, jobID)
			},
			refreshJobs: refresh,
			moveFolder: func(name, directory string) (store.Folder, error) {
				requestContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				return client.setFolderWorkspace(requestContext, name, directory)
			},
			pickDirectory: chooseJobDirectory,
		}
		if showAll {
			mode.title, mode.showWorkspace, mode.workspace = "Pearl · all workspaces", true, ""
		}
		requestContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		mode.folders, _ = client.folders(requestContext)
		cancel()
		state := newJobsListState(jobs, mode)
		for {
			selection, err := runJobsListTUIWithState(os.Stdin, os.Stdout, state)
			if err != nil {
				return printError("Jobs", err)
			}
			if selection.Preload != "" {
				if err := preloadTerminalInput(os.Stdin, "pearl "+selection.Preload); err != nil {
					return printError("Preload", err)
				}
				return 0
			}
			if selection.JobID == "" {
				return 0
			}
			if err := viewJobInteractiveWithClient(client, selection.JobID, "Esc back"); err != nil {
				state.notice = "View failed: " + dashboardText(err.Error())
			} else {
				state.notice = ""
			}
			if refreshed, folders, refreshErr := refresh(); refreshErr == nil {
				state.setJobs(refreshed, folders)
			}
		}
	}
	if !showAll {
		jobs = filterJobsForWorkspace(jobs, currentWorkspace())
	}
	color := os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" &&
		term.IsTerminal(int(os.Stdout.Fd()))
	writer := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', tabwriter.StripEscape)
	header := "ID\t%s\tCREATED\t"
	if showAll {
		header += "WORKSPACE\t"
	}
	fmt.Fprintf(writer, header+"PROMPT\n",
		jobBoardPaint(color, ansiBold+ansiCyan, "STATUS"))
	for _, job := range jobs {
		prompt := jobBoardText(job.Prompt)
		if job.Folder != "" {
			prompt = "[" + singleLineTableText(job.Folder) + "] " + prompt
		}
		row := fmt.Sprintf("%s\t%s\t%s\t", job.ID,
			jobBoardStatus(job.Status, color),
			formatJobCreatedAt(job.CreatedAt))
		if showAll {
			row += workspaceBoardLabel(job.WorkspaceRoot) + "\t"
		}
		fmt.Fprintf(writer, row+"%s\n", prompt)
	}
	_ = writer.Flush()
	return 0
}

func listArchivedJobs(showAll bool) int {
	if err := ensureDaemonRunning(); err != nil {
		return printError("Archive", err)
	}
	client, err := newDaemonClient()
	if err != nil {
		return printError("Archive", err)
	}
	jobs, err := client.archivedJobs(context.Background())
	if err != nil {
		return printError("Archive", err)
	}
	if term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) {
		refresh := func() ([]store.Job, []store.Folder, error) {
			requestContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			refreshed, refreshErr := client.archivedJobs(requestContext)
			if refreshErr != nil {
				return nil, nil, refreshErr
			}
			return refreshed, nil, nil
		}
		mode := jobsListMode{
			title:       "Pearl archive",
			workspace:   currentWorkspace(),
			refreshJobs: refresh,
		}
		if showAll {
			mode.title, mode.showWorkspace, mode.workspace = "Pearl archive · all workspaces", true, ""
		}
		state := newJobsListState(jobs, mode)
		for {
			selection, err := runJobsListTUIWithState(os.Stdin, os.Stdout, state)
			if err != nil {
				return printError("Archive", err)
			}
			if selection.JobID == "" {
				return 0
			}
			if err := viewJobInteractiveWithClient(client, selection.JobID, "Esc back"); err != nil {
				state.notice = "View failed: " + dashboardText(err.Error())
			} else {
				state.notice = ""
			}
			if refreshed, _, refreshErr := refresh(); refreshErr == nil {
				state.setJobs(refreshed, nil)
			}
		}
	}
	if !showAll {
		jobs = filterJobsForWorkspace(jobs, currentWorkspace())
	}
	color := os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" &&
		term.IsTerminal(int(os.Stdout.Fd()))
	writer := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', tabwriter.StripEscape)
	header := "ID\t%s\tCREATED\t"
	if showAll {
		header += "WORKSPACE\t"
	}
	fmt.Fprintf(writer, header+"PROMPT\n",
		jobBoardPaint(color, ansiBold+ansiCyan, "STATUS"))
	for _, job := range jobs {
		row := fmt.Sprintf("%s\t%s\t%s\t", job.ID,
			jobBoardStatus(job.Status, color),
			formatJobCreatedAt(job.CreatedAt))
		if showAll {
			row += workspaceBoardLabel(job.WorkspaceRoot) + "\t"
		}
		fmt.Fprintf(writer, row+"%s\n", jobBoardText(job.Prompt))
	}
	_ = writer.Flush()
	return 0
}

func appendJobCreatedAt(dst []byte, createdAt time.Time) []byte {
	return createdAt.Local().AppendFormat(dst, "January 2 3:04pm")
}

func formatJobCreatedAt(createdAt time.Time) string {
	var buf [32]byte
	return string(appendJobCreatedAt(buf[:0], createdAt))
}

func jobBoardStatus(status string, color bool) string {
	return jobBoardPaint(color, jobStatusColor(status), status)
}

func jobStatusColor(status string) string {
	switch status {
	case store.JobRunning, store.JobCompleted:
		return ansiGreen
	case store.JobQueued:
		return ansiYellow
	case store.JobPending:
		return ansiYellow
	case store.JobWaitingInput:
		return ansiMagenta
	case store.JobFailed, store.JobCancelled, store.JobInterrupted:
		return ansiRed
	default:
		return ansiDim
	}
}

func jobBoardPaint(enabled bool, code, value string) string {
	if !enabled {
		return value
	}
	escape := string([]byte{tabwriter.Escape})
	return escape + code + escape + value + escape + ansiReset + escape
}

func jobBoardText(value string) string {
	value = singleLineTableText(value)
	runes := []rune(value)
	if len(runes) > 60 {
		return string(runes[:57]) + "..."
	}
	return value
}

func singleLineTableText(value string) string {
	return strings.Map(func(character rune) rune {
		if unicode.IsControl(character) {
			return ' '
		}
		return character
	}, value)
}

func respondToJob(jobID, response string) int {
	if err := ensureDaemonRunning(); err != nil {
		return printError("Respond", err)
	}
	client, err := newDaemonClient()
	if err != nil {
		return printError("Respond", err)
	}
	return respondWithClient(client, jobID, response, false)
}

func respondWithClient(client *daemonClient, jobID, response string, detach bool) int {
	job, eventSequence, err := client.respondToJob(
		context.Background(), jobID, response,
	)
	if err != nil {
		return printError("Respond", err)
	}
	fmt.Printf("%s: %s\n", job.ID, job.Status)
	if detach {
		fmt.Printf("Attach: %s\n", shellJobHint("attach", job.ID))
		return 0
	}
	return attachWithClientAfter(client, job.ID, eventSequence)
}

func changeJob(jobID, action string) int {
	return changeJobWithEnsureDaemon(jobID, action, ensureDaemonRunning)
}

func changeJobWithEnsureDaemon(jobID, action string, ensureDaemon func() error) int {
	if action == "retry" {
		if err := ensureDaemon(); err != nil {
			return printError("Job", err)
		}
	}
	client, err := newDaemonClient()
	if err != nil {
		return printError("Job", err)
	}
	if action == "retry" {
		job, eventSequence, err := client.retryJob(context.Background(), jobID)
		if err != nil {
			return printError("Job", err)
		}
		fmt.Printf("%s: %s\n", job.ID, job.Status)
		return attachWithClientAfter(client, job.ID, eventSequence)
	}
	job, err := client.jobAction(context.Background(), jobID, action)
	if err != nil {
		return printError("Job", err)
	}
	fmt.Printf("%s: %s\n", job.ID, job.Status)
	return 0
}

func printInvalidCommand(command string) int {
	fmt.Fprintln(os.Stderr, invalidCommandMessage(command))
	return 2
}

func invalidCommandMessage(command string) string {
	return fmt.Sprintf(
		"Invalid command %q. Use \"pearl help\" for more information.",
		strings.TrimSpace(command),
	)
}

func printError(prefix string, err error) int {
	fmt.Fprintf(os.Stderr, "%s error: %v\n", prefix, err)
	return 1
}
