package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/daemon"
	"github.com/August-H/pearl-cli/internal/store"
	"golang.org/x/term"
)

const (
	ansiReset   = "\x1b[0m"
	ansiBold    = "\x1b[1m"
	ansiDim     = "\x1b[2m"
	ansiRed     = "\x1b[31m"
	ansiGreen   = "\x1b[32m"
	ansiYellow  = "\x1b[33m"
	ansiBlue    = "\x1b[34m"
	ansiMagenta = "\x1b[35m"
	ansiCyan    = "\x1b[36m"
)

const (
	dashboardSuggestionLimit     = 12
	dashboardCommandOutputLimit  = 100
	dashboardCommandBufferLimit  = 64 * 1024
	dashboardCommandEntriesLimit = 50
	dashboardTitle               = "Pearl"
	dashboardThinkingMessage     = "Thinking..."
)

type dashboardCommandSuggestion struct {
	usage       string
	completion  string
	description string
}

type dashboardNoticeLevel int

const (
	noticeError dashboardNoticeLevel = iota
	noticeSuccess
	noticeInfo
)

type dashboardNotice struct {
	text  string
	level dashboardNoticeLevel
}

func errorNotice(text string) dashboardNotice {
	return dashboardNotice{text: text, level: noticeError}
}

func successNotice(text string) dashboardNotice {
	return dashboardNotice{text: text, level: noticeSuccess}
}

func infoNotice(text string) dashboardNotice {
	return dashboardNotice{text: text, level: noticeInfo}
}

func dashboardNoticeColor(level dashboardNoticeLevel) string {
	switch level {
	case noticeSuccess:
		return ansiGreen
	case noticeInfo:
		return ansiCyan
	default:
		return ansiRed
	}
}

type dashboardCommandEntry struct {
	command  string
	output   string
	running  bool
	exitCode int
}

type dashboardCommandView struct {
	commandMode   bool
	inputCursor   *int
	mouseScroll   bool
	entries       []dashboardCommandEntry
	command       string
	output        string
	running       bool
	exitCode      int
	recalling     bool
	model         string
	harness       string
	provider      string
	workspace     string
	folders       []store.Folder
	noticeLevel   dashboardNoticeLevel
	subscriptions []subscriptionWarning
}

func (view dashboardCommandView) hasOutput() bool {
	return view.command != "" || len(view.entries) > 0
}

func (view *dashboardCommandView) start(command, initialOutput string) {
	if view.command != "" {
		entry := dashboardCommandEntry{
			command:  view.command,
			output:   view.output,
			running:  view.running,
			exitCode: view.exitCode,
		}
		if len(view.entries) >= dashboardCommandEntriesLimit {
			next := make([]dashboardCommandEntry, dashboardCommandEntriesLimit)
			copy(next, view.entries[len(view.entries)-dashboardCommandEntriesLimit+1:])
			next[dashboardCommandEntriesLimit-1] = entry
			view.entries = next
		} else {
			view.entries = append(view.entries[:len(view.entries):len(view.entries)], entry)
		}
	}
	view.command = command
	view.output = initialOutput
	view.running = true
	view.exitCode = 0
	view.commandMode = false
}

func (view *dashboardCommandView) discardCurrent() {
	view.command = ""
	view.output = ""
	view.running = false
	view.exitCode = 0
}

func (view *dashboardCommandView) clearOutput() {
	view.entries = nil
	view.discardCurrent()
}

const dashboardHistoryLimit = 100

// dashboardHistory recalls sent commands with ↑/↓, newest first.
type dashboardHistory struct {
	entries  []string
	index    int
	browsing bool
	draft    string
}

func (history *dashboardHistory) reset() {
	history.browsing = false
	history.draft = ""
}

func (history *dashboardHistory) add(command string) {
	history.reset()
	command = strings.TrimSpace(command)
	if command == "" || len(history.entries) > 0 && history.entries[len(history.entries)-1] == command {
		return
	}
	if len(history.entries) == dashboardHistoryLimit {
		copy(history.entries, history.entries[1:])
		history.entries = history.entries[:dashboardHistoryLimit-1]
	}
	history.entries = append(history.entries, command)
}

// previousFrom returns the next older command, saving draft when entering history.
func (history *dashboardHistory) previousFrom(draft string) (string, bool) {
	if len(history.entries) == 0 {
		return "", false
	}
	if !history.browsing {
		history.browsing, history.index, history.draft = true, len(history.entries)-1, draft
	} else if history.index > 0 {
		history.index--
	}
	return history.entries[history.index], true
}

// previous returns the next older command, staying on the oldest.
func (history *dashboardHistory) previous() (string, bool) {
	return history.previousFrom("")
}

// next returns the next newer command, or the saved draft past the newest.
func (history *dashboardHistory) next() (string, bool) {
	if !history.browsing {
		return "", false
	}
	if history.index < len(history.entries)-1 {
		history.index++
		return history.entries[history.index], true
	}
	draft := history.draft
	history.reset()
	return draft, true
}

// cancel exits history browsing and restores the saved draft.
func (history *dashboardHistory) cancel() (string, bool) {
	if !history.browsing {
		return "", false
	}
	draft := history.draft
	history.reset()
	return draft, true
}

func dashboardApplyComposerAction(
	action string,
	width int,
	input *composerBuffer,
	history *dashboardHistory,
	bodyScroll *dashboardBodyScroll,
	selectedSuggestion *int,
	notice *dashboardNotice,
	suggestionJobs []store.Job,
	suggestionFolders ...store.Folder,
) {
	switch {
	case (action == "previous" || action == "next") && history.browsing:
		var recalled string
		var ok bool
		if action == "previous" {
			recalled, ok = history.previousFrom(input.text)
		} else {
			recalled, ok = history.next()
		}
		if ok {
			input.set(recalled)
			*selectedSuggestion = 0
		}
	case input.move(action, width):
		history.reset()
		if action == "delete" || action == "delete_word_backward" {
			*notice = dashboardNotice{}
			*selectedSuggestion = 0
		}
	case bodyScroll.apply(action):
	case (action == "previous" || action == "next") &&
		(input.text == "" || len(dashboardCommandSuggestionsWithContext(input.text, suggestionJobs, suggestionFolders)) == 0):
		if action == "previous" {
			if recalled, ok := history.previousFrom(input.text); ok {
				input.set(recalled)
				*selectedSuggestion = 0
			}
		}
	case action == "previous" || action == "next":
		direction := 1
		if action == "previous" {
			direction = -1
		}
		*selectedSuggestion = dashboardMoveSuggestionWithContext(
			input.text, *selectedSuggestion, direction, suggestionJobs, suggestionFolders,
		)
	}
}

func dashboardHandleEscape(
	input *composerBuffer,
	history *dashboardHistory,
	commandView *dashboardCommandView,
	selectedSuggestion *int,
	notice *dashboardNotice,
) {
	*notice = dashboardNotice{}
	if draft, ok := history.cancel(); ok {
		input.set(draft)
		*selectedSuggestion = 0
		return
	}
	commandView.commandMode = false
	if input.text != "" {
		input.set("")
		*selectedSuggestion = 0
		return
	}
	if commandView.hasOutput() && !commandView.running {
		commandView.clearOutput()
	}
}

func dashboardValidateCommand(text string, running bool) (parsed []string, notice dashboardNotice, clearInput, accepted bool) {
	if running {
		return nil, errorNotice("Wait for the running command or press Ctrl-C to cancel it."), false, false
	}
	parsed, parseErr := parseDashboardCommand(text)
	if parseErr != nil {
		return nil, errorNotice(parseErr.Error()), false, false
	}
	if len(parsed) == 0 {
		return nil, dashboardNotice{}, false, false
	}
	parsed = stripDashboardSlashPrefix(parsed)
	parsed = stripDashboardPearlPrefix(parsed)
	if len(parsed) == 0 {
		return nil, infoNotice("The dashboard is already open."), true, false
	}
	switch parsed[0] {
	case "exit", "quit":
		return parsed, dashboardNotice{}, false, true
	case "clear":
		if len(parsed) != 1 {
			return nil, errorNotice("Usage: clear"), false, false
		}
	case "dashboard":
		return nil, infoNotice("The dashboard is already open."), true, false
	case "respond":
		if len(parsed) != 2 {
			return nil, errorNotice("Usage: respond <job-id>"), false, false
		}
	case "autonomous":
		if _, commandErr := parseDashboardAutonomousCommand(parsed[1:]); commandErr != nil {
			return nil, errorNotice(commandErr.Error()), false, false
		}
	case "archive":
		if _, rest := parseShowAllFlag(parsed[1:]); len(rest) != 0 {
			return nil, errorNotice("Usage: archive [--all]"), false, false
		}
	case "jobs":
		valid := len(parsed) == 1 ||
			(len(parsed) == 2 && (parsed[1] == "--all" || parsed[1] == "-a")) ||
			(len(parsed) == 3 && parsed[1] == "view")
		if !valid {
			return nil, errorNotice(dashboardInvalidCommandNotice(strings.Join(parsed, " "))), false, false
		}
	case "model":
	default:
		if _, known := dashboardCommandDescriptions[parsed[0]]; !known {
			return nil, errorNotice(dashboardInvalidCommandNotice(strings.Join(parsed, " "))), false, false
		}
	}
	return parsed, dashboardNotice{}, false, true
}

type dashboardJobsView struct {
	open           bool
	archived       bool
	showAll        bool
	folder         string
	entries        []jobsListEntry
	selected       int
	scroll         int
	bodyHeight     int
	confirmArchive bool
	notice         string
	wheel          listWheelNavigation
}

type dashboardJobDetailsView struct {
	job             store.Job
	sections        []jobViewSection
	selected        int
	scroll          int
	bodyHeight      int
	totalLines      int
	headerPositions []int
	returnToJobs    bool
	keepSelected    bool
}

type dashboardAutonomousView struct {
	sessionID string
	screen    autonomousScreen
}

type dashboardAutonomousCommand struct {
	goal     string
	resumeID string
	latest   bool
}

type dashboardCommandWriter struct {
	write func(string)
}

func (writer dashboardCommandWriter) Write(value []byte) (int, error) {
	writer.write(string(value))
	return len(value), nil
}

var dashboardCommandOptions = []dashboardCommandSuggestion{
	{usage: "run <job-id>", completion: "run ", description: "Run or retry a job"},
	{usage: "run --detach <job-id>", completion: "run --detach ", description: "Run without attaching"},
	{usage: "model", completion: "model", description: "Browse and set the model"},
	{usage: "model --list", completion: "model --list", description: "List available models"},
	{usage: "jobs", completion: "jobs", description: "List the job board"},
	{usage: "jobs view <job-id>", completion: "jobs view ", description: "Show job details and transcript"},
	{usage: "jobs --all", completion: "jobs --all", description: "List jobs across all workspaces"},
	{usage: "archive", completion: "archive", description: "List archived jobs"},
	{usage: "archive --all", completion: "archive --all", description: "List archived jobs across all workspaces"},
	{usage: "autonomous", completion: "autonomous", description: "Start an autonomous session"},
	{usage: "autonomous --latest", completion: "autonomous --latest", description: "Open the latest autonomous session"},
	{usage: "autonomous --resume <session-id>", completion: "autonomous --resume ", description: "Open an autonomous session"},
	{usage: "job <prompt>", completion: "job ", description: "Create a job in the current directory"},
	{usage: "job <prompt> -n <name>", completion: "job ", description: "Give the job a custom ID"},
	{usage: "job <prompt> [-n name] --directory", completion: "job ", description: "Choose the job directory"},
	{usage: "job <prompt> --folder <name>", completion: "job ", description: "Create a job in a folder"},
	{usage: "usage", completion: "usage", description: "Show the selected plan's usage limits"},
	{usage: "usage chatgpt", completion: "usage chatgpt", description: "Show ChatGPT usage limits"},
	{usage: "usage claude", completion: "usage claude", description: "Show Claude usage limits"},
	{usage: "usage antigravity", completion: "usage antigravity", description: "Show Gemini usage limits"},
	{usage: "accounts", completion: "accounts", description: "Show every signed-in account and its limits"},
	{usage: "folder", completion: "folder", description: "List job folders"},
	{usage: "folder create <name>", completion: "folder create ", description: "Create a folder for this directory"},
	{usage: "folder edit <name>", completion: "folder edit ", description: "Change a folder's directory"},
	{usage: "folder remove <name>", completion: "folder remove ", description: "Remove a folder and keep its jobs"},
	{usage: "skills", completion: "skills", description: "Open the skills folder"},
	{usage: "skills list", completion: "skills list", description: "List saved skills"},
	{usage: "status", completion: "status", description: "Show daemon and queue status"},
	{usage: "update", completion: "update", description: "Update Pearl to the latest release"},
	{usage: "attach <job-id>", completion: "attach ", description: "Stream a job's output"},
	{usage: "respond <job-id>", completion: "respond ", description: "Open the answer editor for a paused or finished job"},
	{usage: "cancel <job-id>", completion: "cancel ", description: "Cancel a job"},
	{usage: "retry <job-id>", completion: "retry ", description: "Retry a finished job"},
	{usage: "daemon status", completion: "daemon status", description: "Show daemon status"},
	{usage: "daemon start", completion: "daemon start", description: "Start the daemon"},
	{usage: "daemon stop", completion: "daemon stop", description: "Stop the daemon"},
	{usage: "daemon restart", completion: "daemon restart", description: "Restart the daemon"},
	{usage: "daemon install", completion: "daemon install", description: "Start Pearl at login"},
	{usage: "daemon uninstall", completion: "daemon uninstall", description: "Remove the login service"},
	{usage: "auth login", completion: "auth login ", description: "Sign in to a provider"},
	{usage: "auth status", completion: "auth status", description: "Show sign-in status"},
	{usage: "auth status codex", completion: "auth status codex", description: "Check the Codex CLI connection"},
	{usage: "auth status claude", completion: "auth status claude", description: "Check the Claude Code connection"},
	{usage: "auth status antigravity", completion: "auth status antigravity", description: "Check the Antigravity connection"},
	{usage: "auth accounts", completion: "auth accounts", description: "List ChatGPT accounts"},
	{usage: "auth logout", completion: "auth logout ", description: "Sign out of a provider"},
	{usage: "clear", completion: "clear", description: "Clear command output"},
	{usage: "help", completion: "help", description: "Show command help"},
	{usage: "exit", completion: "exit", description: "Close the dashboard"},
}

var dashboardAuthLoginOptions = []dashboardCommandSuggestion{
	{usage: "chatgpt", completion: "auth login chatgpt", description: "Link your ChatGPT plan"},
	{usage: "claude", completion: "auth login claude", description: "Add Claude models from Claude Code"},
	{usage: "antigravity", completion: "auth login antigravity", description: "Add Google models from Antigravity"},
}

var dashboardAuthLogoutOptions = []dashboardCommandSuggestion{
	{usage: "chatgpt", completion: "auth logout chatgpt", description: "Sign out of ChatGPT"},
	{usage: "claude", completion: "auth logout claude", description: "Sign out of Claude Code"},
	{usage: "antigravity", completion: "auth logout antigravity", description: "Remove Pearl's Antigravity sign-in"},
}

var dashboardCommandDescriptions = map[string]string{
	"auth":       "Sign in and manage your accounts",
	"run":        "Run or retry a job",
	"model":      "Browse and set the model",
	"usage":      "Show your plan's usage limits",
	"accounts":   "Show every signed-in account and its limits",
	"jobs":       "List the job board",
	"archive":    "List archived jobs",
	"autonomous": "Open or start autonomous mode",
	"job":        "Create a job",
	"folder":     "Manage job folders",
	"skills":     "Open the skills folder",
	"status":     "Show daemon and queue status",
	"update":     "Update Pearl to the latest release",
	"attach":     "Stream a job's output",
	"respond":    "Open the answer editor for a paused or finished job",
	"cancel":     "Cancel a job",
	"retry":      "Retry a finished job",
	"daemon":     "Manage the background process",
	"clear":      "Clear command output",
	"help":       "Show command help",
	"exit":       "Close the dashboard",
}

func runDashboard(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "Usage: pearl dashboard")
		return 2
	}
	if !term.IsTerminal(int(os.Stdout.Fd())) || !term.IsTerminal(int(os.Stdin.Fd())) {
		return printError("Dashboard", fmt.Errorf("requires an interactive terminal"))
	}
	restoreOutput, err := enableDashboardOutput(os.Stdout)
	if err != nil {
		return printError("Dashboard", err)
	}
	defer restoreOutput()

	if handled, code := runStartupUpdate(); handled {
		return code
	}
	if err := ensureDaemonRunning(); err != nil {
		return printError("Dashboard", err)
	}
	client, err := newDaemonClient()
	if err != nil {
		return printError("Dashboard", err)
	}

	color := os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	exit, err := dashboardLoop(
		ctx,
		os.Stdin,
		os.Stdout,
		client,
		func() int { return dashboardWidth(os.Stdout) },
		color,
		time.Second,
	)
	canceled := ctx.Err() != nil
	stop()
	if canceled || exit {
		return 0
	}
	if err != nil {
		return printError("Dashboard", err)
	}
	return 0
}

func dashboardLoop(
	ctx context.Context,
	input *os.File,
	output io.Writer,
	client *daemonClient,
	readWidth func() int,
	color bool,
	refresh time.Duration,
) (bool, error) {
	terminalState, err := term.MakeRaw(int(input.Fd()))
	if err != nil {
		return false, fmt.Errorf("enable command input: %w", err)
	}
	defer term.Restore(int(input.Fd()), terminalState)

	fmt.Fprint(output, "\x1b[?1049h\x1b[?25l\x1b[?2004h", dashboardKeyboardEnable, jobsListMouseDisable)
	defer fmt.Fprint(output, dashboardKeyboardDisable, jobsListMouseDisable, "\x1b[?2004l\x1b[?25h\x1b[?1049l")

	sessionContext, cancelSession := context.WithCancel(ctx)
	defer cancelSession()
	var inputLock sync.Mutex
	var renderLock sync.Mutex
	var bodyScroll dashboardBodyScroll
	var inbox dashboardInbox
	var inboxSelection string
	var inboxNavigation dashboardJobsView
	var frameRenderer dashboardFrameRenderer
	mouseEnabled := false
	commandInput := composerBuffer{}
	mouseScroll := false
	editorOpen := false
	notice := dashboardNotice{}
	var subscriptionWarnings []subscriptionWarning
	selectedSuggestion := 0
	var history dashboardHistory
	checkModelCatalogsIfOld()
	currentModel := currentModelID()
	currentHarness := daemon.DefaultHarness()
	currentBillingProvider := currentProvider()
	commandView := dashboardCommandView{}
	var commandCancel context.CancelFunc
	var commandWait sync.WaitGroup
	jobsView := dashboardJobsView{}
	var jobDetailsView *dashboardJobDetailsView
	var autonomousView *dashboardAutonomousView
	var autonomousFormView *autonomousForm
	var modelView *modelPickerState
	var responseView *responseEditor
	dashboardWorkspace := currentWorkspace()
	var jobs []store.Job
	var workspaceJobs []store.Job
	var archivedJobs []store.Job
	var loadErr error
	var folders []store.Folder
	findFolder := func(name string) (store.Folder, bool) {
		inputLock.Lock()
		defer inputLock.Unlock()
		for _, folder := range folders {
			if folder.Name == name {
				return folder, true
			}
		}
		return store.Folder{}, false
	}
	listEntries := func() []jobsListEntry {
		if jobsView.entries != nil {
			return jobsView.entries
		}
		workspace := dashboardWorkspace
		if jobsView.showAll {
			workspace = ""
		}
		if jobsView.archived {
			jobsView.entries = buildJobsListEntries(archivedJobs, nil, workspace, "")
		} else {
			jobsView.entries = buildJobsListEntries(jobs, folders, workspace, jobsView.folder)
		}
		return jobsView.entries
	}
	draw := func(refreshJobs bool) {
		renderLock.Lock()
		defer renderLock.Unlock()
		inputLock.Lock()
		if editorOpen {
			inputLock.Unlock()
			return
		}
		archiveOpen := jobsView.open && jobsView.archived
		autonomousID := ""
		if autonomousView != nil {
			autonomousID = autonomousView.sessionID
		}
		inputLock.Unlock()
		if refreshJobs {
			model := currentModelID()
			harness := daemon.DefaultHarness()
			provider := currentProvider()
			inputLock.Lock()
			currentModel = model
			currentHarness = harness
			currentBillingProvider = provider
			inputLock.Unlock()
			requestContext, cancel := context.WithTimeout(sessionContext, 2*time.Second)
			if autonomousID != "" {
				loaded, loadedErr := client.autonomousDetails(requestContext, autonomousID)
				cancel()
				inputLock.Lock()
				if autonomousView != nil && autonomousView.sessionID == autonomousID {
					autonomousView.screen.loadErr = loadedErr
					if loadedErr == nil {
						autonomousView.screen.details = loaded
					}
				}
				inputLock.Unlock()
			} else {
				var loadedJobs []store.Job
				var loadedFolders []store.Folder
				var loadedErr, foldersErr error
				if archiveOpen {
					loadedJobs, loadedErr = client.archivedJobs(requestContext)
				} else {
					loadedJobs, loadedErr = client.jobs(requestContext)
					loadedFolders, foldersErr = client.folders(requestContext)
				}
				cancel()
				var scoped []store.Job
				if !archiveOpen && loadedErr == nil {
					scoped = filterJobsForWorkspace(loadedJobs, dashboardWorkspace)
				}
				inputLock.Lock()
				jobsView.entries = nil
				if !archiveOpen && foldersErr == nil {
					folders = loadedFolders
				}
				if archiveOpen {
					if loadedErr == nil {
						archivedJobs = loadedJobs
					}
				} else {
					if loadedErr == nil {
						jobs = loadedJobs
						workspaceJobs = scoped
					}
					inbox = newDashboardInbox(scoped, inboxSelection)
					if len(inbox.jobs) == 0 || inbox.jobs[inbox.selected].ID != inboxSelection {
						inboxSelection = ""
					}
					inboxNavigation.selected = inbox.selected
					loadErr = loadedErr
				}
				inputLock.Unlock()
			}
		}
		width := readWidth()
		height := dashboardHeight(input)
		inputLock.Lock()
		if !jobsView.open {
			jobsView.entries = nil
			archivedJobs = nil
		}
		wantMouse := modelView != nil || autonomousFormView != nil || jobsView.open ||
			autonomousView != nil && autonomousView.screen.showReasoning ||
			jobDetailsView == nil && autonomousView == nil && mouseScroll
		if wantMouse != mouseEnabled {
			if wantMouse {
				fmt.Fprint(output, jobsListMouseEnable)
			} else {
				fmt.Fprint(output, jobsListMouseDisable)
			}
			mouseEnabled = wantMouse
		}
		if autonomousFormView != nil {
			frame := autonomousFormView.render(width, height, color)
			inputLock.Unlock()
			frameRenderer.writeTo(output, frame, width, height)
			return
		}
		if responseView != nil {
			frame := responseView.render(width, height, color)
			inputLock.Unlock()
			frameRenderer.writeTo(output, frame, width, height)
			return
		}
		if modelView != nil {
			screen := modelView.screen(width, height, color)
			inputLock.Unlock()
			frameRenderer.writeTo(output, screen.Frame, width, height)
			return
		}
		if autonomousView != nil {
			frame := autonomousView.screen.frame("Esc back", width, height, color, time.Now())
			inputLock.Unlock()
			frameRenderer.writeTo(output, frame, width, height)
			return
		}
		if jobDetailsView != nil {
			view := *jobDetailsView
			screen := renderJobViewScreenWithQuitLabel(
				view.job, view.sections, width, height,
				view.selected, view.scroll, color, "Esc back",
			)
			if view.keepSelected && view.selected >= 0 &&
				view.selected < len(screen.HeaderPositions) {
				header := screen.HeaderPositions[view.selected]
				prevScroll := view.scroll
				if view.bodyHeight == 0 || header < view.scroll {
					view.scroll = header
				} else if header >= view.scroll+screen.BodyHeight {
					view.scroll = header - screen.BodyHeight + 1
				}
				if view.scroll != prevScroll {
					screen = renderJobViewScreenWithQuitLabel(
						view.job, view.sections, width, height,
						view.selected, view.scroll, color, "Esc back",
					)
				}
			}
			view.scroll = min(
				max(0, view.scroll), max(0, screen.TotalLines-screen.BodyHeight),
			)
			view.bodyHeight = screen.BodyHeight
			view.totalLines = screen.TotalLines
			view.headerPositions = screen.HeaderPositions
			view.keepSelected = false
			*jobDetailsView = view
			inputLock.Unlock()
			frameRenderer.writeTo(output, screen.Frame, width, height)
			return
		}
		if jobsView.open {
			visibleEntries := listEntries()
			jobsShowAll := jobsView.showAll
			openFolder := jobsView.folder
			bodyHeight := max(3, height-5)
			if len(visibleEntries) == 0 {
				jobsView.selected, jobsView.scroll = 0, 0
			} else {
				jobsView.selected = min(max(0, jobsView.selected), len(visibleEntries)-1)
				if jobsView.selected < jobsView.scroll {
					jobsView.scroll = jobsView.selected
				} else if jobsView.selected >= jobsView.scroll+bodyHeight {
					jobsView.scroll = jobsView.selected - bodyHeight + 1
				}
				jobsView.scroll = min(
					max(0, jobsView.scroll), max(0, len(visibleEntries)-bodyHeight),
				)
			}
			footer := jobsListEntriesFooter(
				visibleEntries, jobsView.selected, "Esc back", !jobsView.archived, openFolder,
			)
			if jobsView.confirmArchive && len(visibleEntries) > 0 && !visibleEntries[jobsView.selected].isFolder() {
				footer = fmt.Sprintf(
					"Archive %s? y confirm · n cancel",
					jobViewText(visibleEntries[jobsView.selected].job.ID),
				)
			} else if jobsView.notice != "" {
				footer = jobsView.notice + " · " + footer
			}
			title := "Pearl"
			if jobsView.archived {
				title = "Pearl archive"
			}
			if jobsShowAll {
				title += " · all workspaces"
			}
			empty := ""
			if openFolder != "" {
				title += " · " + openFolder
				empty = "No jobs in this folder yet. Press n to create one."
			}
			screen := renderJobsListEntriesScreen(
				visibleEntries, width, height, jobsView.selected, jobsView.scroll, color,
				jobsListView{title: title, footer: footer, empty: empty, showWorkspace: jobsShowAll},
			)
			jobsView.bodyHeight = screen.BodyHeight
			inputLock.Unlock()
			frameRenderer.writeTo(output, screen.Frame, width, height)
			return
		}
		boardJobs, visibleLoadErr := workspaceJobs, loadErr
		visibleCommand := commandInput.text
		visibleCursor := commandInput.cursor
		visibleNotice := notice
		visibleSuggestion := selectedSuggestion
		visibleCommandView := commandView
		visibleCommandView.inputCursor = &visibleCursor
		visibleCommandView.mouseScroll = mouseScroll
		visibleCommandView.recalling = history.browsing
		visibleCommandView.model = displayCurrentModel(currentModel)
		visibleCommandView.provider = currentBillingProvider
		visibleCommandView.harness = currentHarness
		visibleCommandView.workspace = dashboardWorkspace
		visibleCommandView.folders = folders
		visibleCommandView.noticeLevel = visibleNotice.level
		visibleCommandView.subscriptions = subscriptionWarnings
		if visibleLoadErr != nil {
			boardJobs = nil
		}
		visibleInbox := inbox
		inputLock.Unlock()
		body, composer := visibleInbox.panels(
			boardJobs, time.Now(), width, height, color, visibleLoadErr, visibleCommand, visibleNotice.text,
			visibleSuggestion, visibleCommandView,
		)
		var rows *dashboardRows
		if visibleCommandView.hasOutput() {
			rows = dashboardCommandRows(body, visibleCommandView, width, height, color)
		}
		inputLock.Lock()
		inboxNavigation.bodyHeight = max(2, visibleInbox.visibleRows)
		var frame string
		if rows != nil {
			frame = bodyScroll.fitRows(rows.total, rows.window, composer, width, height, color)
		} else {
			frame = bodyScroll.fit(body, composer, width, height, color)
		}
		inputLock.Unlock()
		frameRenderer.writeTo(output, frame, width, height)
	}
	draw(true)
	subscriptions := newSubscriptionMonitor(sessionContext, checkSubscriptions)
	defer subscriptions.close()
	subscriptions.refresh()

	startCommand := func(arguments []string) {
		inputLock.Lock()
		commandContext, cancel := context.WithCancel(sessionContext)
		commandCancel = cancel
		commandView.start(strings.Join(arguments, " "), "")
		bodyScroll.toBottom()
		commandInput.set("")
		selectedSuggestion = 0
		inputLock.Unlock()
		draw(false)
		commandWait.Add(1)
		go func(arguments []string) {
			defer commandWait.Done()
			defer cancel()
			exitCode := executeDashboardCommand(
				commandContext,
				arguments,
				func(value string) {
					inputLock.Lock()
					commandView.output = dashboardAppendCommandOutput(
						commandView.output, value,
					)
					inputLock.Unlock()
					draw(false)
				},
			)
			inputLock.Lock()
			commandView.running = false
			commandView.exitCode = exitCode
			commandCancel = nil
			inputLock.Unlock()
			if exitCode == 0 && subscriptionCommand(arguments) {
				subscriptions.refresh()
			}
			if sessionContext.Err() == nil {
				draw(true)
			}
		}(append([]string(nil), arguments...))
	}

	ticker := time.NewTicker(refresh)
	defer ticker.Stop()
	resize, stopResize := watchDashboardResize()
	defer stopResize()
	var refreshWait sync.WaitGroup
	refreshWait.Add(1)
	go func() {
		defer refreshWait.Done()
		for {
			select {
			case <-sessionContext.Done():
				return
			case <-ticker.C:
				draw(true)
			case <-resize:
				draw(false)
			case update := <-subscriptions.updates:
				if update.revision == subscriptions.revision.Load() {
					inputLock.Lock()
					subscriptionWarnings = update.warnings
					inputLock.Unlock()
					draw(false)
				}
			}
		}
	}()
	defer func() {
		cancelSession()
		commandWait.Wait()
		refreshWait.Wait()
	}()

	type readResult struct {
		character rune
		err       error
	}
	reader := bufio.NewReader(input)
	escapeSequence := ""
	for {
		resultReady := make(chan readResult, 1)
		go func() {
			character, err := readTerminalKey(reader)
			resultReady <- readResult{character: character, err: err}
		}()
		var result readResult
		select {
		case <-sessionContext.Done():
			return true, nil
		case result = <-resultReady:
		}
		if result.err != nil {
			return false, result.err
		}
		character := result.character
		if escapeSequence != "" {
			escapeSequence += string(character)
			if isComposerEscapePrefix(escapeSequence) {
				continue
			}
			if escapeSequence == "\x1b[200~" {
				escapeSequence = ""
				pasted, pasteErr := readComposerPaste(reader)
				inputLock.Lock()
				if pasteErr != nil {
					if responseView != nil {
						responseView.notice = pasteErr.Error()
					} else {
						notice = errorNotice(pasteErr.Error())
					}
				} else if responseView != nil {
					responseView.addText(pasted)
				} else if autonomousFormView != nil {
					autonomousFormView.addText(pasted)
				} else if len(commandInput.text)+len(pasted) > dashboardDraftLimit {
					notice = errorNotice("Draft exceeds 1 MB; paste was not added.")
				} else {
					commandInput.insert(pasted)
					history.reset()
					notice = dashboardNotice{}
					selectedSuggestion = 0
				}
				inputLock.Unlock()
				draw(false)
				continue
			}
			key, keyReport := composerKeyFromSequence(escapeSequence)
			if keyReport {
				escapeSequence = ""
				character = key
			}
		}
		if escapeSequence != "" {
			action, complete := dashboardEscapeAction(escapeSequence)
			if !complete {
				continue
			}
			escapeSequence = ""
			inputLock.Lock()
			switch {
			case responseView != nil:
				responseView.applyAction(action, readWidth())
			case autonomousFormView != nil:
				if !autonomousFormView.applyAction(action) {
					inputLock.Unlock()
					continue
				}
			case modelView != nil:
				if !modelView.applyAction(action) {
					inputLock.Unlock()
					continue
				}
			case autonomousView != nil:
				if !autonomousView.screen.applyAction(action) {
					inputLock.Unlock()
					continue
				}
			case jobDetailsView != nil:
				dashboardApplyJobDetailsAction(jobDetailsView, action)
			case jobsView.open:
				if !dashboardApplyJobsViewAction(&jobsView, action, len(listEntries())) {
					inputLock.Unlock()
					continue
				}
			case action == "mouse_toggle":
				mouseScroll = !mouseScroll
			case inbox.focused(commandView, commandInput.text) && !history.browsing:
				if dashboardApplyJobsViewAction(&inboxNavigation, action, len(inbox.jobs)) {
					inbox.selected = inboxNavigation.selected
					inboxSelection = inbox.jobs[inbox.selected].ID
					notice = dashboardNotice{}
				}
			default:
				dashboardApplyComposerAction(
					action, max(1, readWidth()-7),
					&commandInput, &history, &bodyScroll, &selectedSuggestion, &notice, workspaceJobs, folders...,
				)
			}
			inputLock.Unlock()
			draw(false)
			continue
		}
		if character == '\x1b' {
			escapeSequence = "\x1b"
			continue
		}
		if character == '\r' {
			inputLock.Lock()
			composing := responseView == nil && autonomousFormView == nil && modelView == nil && autonomousView == nil && jobDetailsView == nil &&
				!jobsView.open
			continued := false
			if composing {
				if prefix, ok := composerContinueLine(commandInput.text[:commandInput.cursor]); ok {
					commandInput.text = prefix + commandInput.text[commandInput.cursor:]
					continued = true
				}
			}
			if continued {
				history.reset()
				selectedSuggestion = 0
			}
			inputLock.Unlock()
			if continued {
				draw(false)
				continue
			}
		}
		// Ctrl+J sends a bare line feed, while Enter sends a carriage return.
		if character == composerNewlineKey || character == '\n' {
			inputLock.Lock()
			if responseView != nil && character == composerNewlineKey {
				responseView.addText("\n")
				inputLock.Unlock()
				draw(false)
				continue
			}
			if autonomousFormView != nil && autonomousFormView.picker == nil && autonomousFormView.focus == autonomousFieldGoal {
				autonomousFormView.addText("\n")
				inputLock.Unlock()
				draw(false)
				continue
			}
			composing := responseView == nil && autonomousFormView == nil && modelView == nil && autonomousView == nil && jobDetailsView == nil &&
				!jobsView.open
			if composing && len(commandInput.text) < dashboardDraftLimit {
				commandInput.insert("\n")
				history.reset()
				selectedSuggestion = 0
			}
			inputLock.Unlock()
			if composing {
				draw(false)
				continue
			}
			character = '\r'
		}

		inputLock.Lock()
		if responseView != nil {
			editor := responseView
			submit, canceled := editor.handleKey(character)
			if canceled {
				responseView = nil
				notice = infoNotice("Response canceled.")
			}
			inputLock.Unlock()
			if submit {
				requestContext, cancel := context.WithTimeout(sessionContext, 5*time.Second)
				_, _, err := client.respondToJob(requestContext, editor.job.ID, editor.answer.text)
				cancel()
				inputLock.Lock()
				if err != nil {
					editor.notice = dashboardText(err.Error())
				} else {
					responseView = nil
					notice = successNotice("Response sent to " + editor.job.ID + ".")
				}
				inputLock.Unlock()
				if err == nil {
					startCommand([]string{"attach", editor.job.ID})
				}
			}
			draw(submit)
			continue
		}
		if autonomousFormView != nil {
			form := autonomousFormView
			switch form.handleKey(character) {
			case autonomousFormCancelled:
				autonomousFormView = nil
				inputLock.Unlock()
			case autonomousFormOpenLatest:
				inputLock.Unlock()
				requestContext, cancel := context.WithTimeout(sessionContext, 5*time.Second)
				session, err := client.latestAutonomousSession(requestContext)
				cancel()
				inputLock.Lock()
				if err != nil {
					form.notice = dashboardText(err.Error())
				} else {
					autonomousFormView = nil
					autonomousView = newDashboardAutonomousView(session.ID)
				}
				inputLock.Unlock()
			case autonomousFormBrowse:
				start := form.browseStart()
				inputLock.Unlock()
				// The picker is its own window, and waits for the user.
				path, browseErr := chooseAutonomousRepository(start)
				inputLock.Lock()
				form.finishBrowse(path, browseErr)
				inputLock.Unlock()
			case autonomousFormSubmitted:
				config, err := form.config()
				if err != nil {
					form.notice = err.Error()
					inputLock.Unlock()
					break
				}
				inputLock.Unlock()
				requestContext, cancel := context.WithTimeout(sessionContext, 5*time.Second)
				session, err := client.createAutonomousSession(requestContext, config)
				cancel()
				inputLock.Lock()
				if err != nil {
					form.notice = dashboardText(err.Error())
				} else {
					autonomousFormView = nil
					autonomousView = newDashboardAutonomousView(session.ID)
				}
				inputLock.Unlock()
			default:
				inputLock.Unlock()
			}
			draw(true)
			continue
		}
		if modelView != nil {
			chosen, done := modelView.handleKey(character)
			if done && chosen == "" {
				notice = infoNotice("Model unchanged: " + displayCurrentModel(modelView.currentID))
				modelView = nil
			}
			var choices []modelRow
			if modelView != nil {
				choices = modelView.rows
			}
			inputLock.Unlock()
			if chosen != "" {
				_, saveErr := saveModelChoice(choices, chosen)
				provider, harness := currentProvider(), daemon.DefaultHarness()
				inputLock.Lock()
				if saveErr != nil {
					modelView.notice = "Model: " + dashboardText(saveErr.Error())
				} else {
					modelView = nil
					currentModel = chosen
					currentBillingProvider, currentHarness = provider, harness
					notice = successNotice("Model: " + modelLabel(chosen))
				}
				inputLock.Unlock()
			}
			draw(false)
			continue
		}
		if autonomousView != nil {
			refreshView := true
			stopID := ""
			switch autonomousView.screen.handleKey(character) {
			case autonomousScreenLeave:
				autonomousView = nil
			case autonomousScreenStop:
				stopID = autonomousView.sessionID
			case autonomousScreenStay:
				refreshView = false
			}
			inputLock.Unlock()
			if stopID != "" {
				requestContext, cancel := context.WithTimeout(sessionContext, 5*time.Second)
				stopErr := client.stopAutonomousSession(requestContext, stopID)
				cancel()
				if stopErr != nil {
					inputLock.Lock()
					if autonomousView != nil {
						autonomousView.screen.loadErr = stopErr
					}
					inputLock.Unlock()
				}
			}
			if refreshView {
				draw(true)
			}
			continue
		}
		if jobDetailsView != nil {
			back := false
			action := ""
			switch character {
			case 3, 4, escapeKey:
				back = true
			case '\r', '\n', ' ':
				action = "toggle"
			case '\t':
				action = "next"
			case 'j':
				action = "scroll_down"
			case 'k':
				action = "scroll_up"
			case 'a', 'A':
				action = "expand_all"
			case 'c', 'C':
				action = "collapse_all"
			case 'g':
				action = "home"
			case 'G':
				action = "end"
			}
			if back {
				returnToJobs := jobDetailsView.returnToJobs
				jobDetailsView = nil
				if !returnToJobs {
					jobsView.open = false
				}
			} else {
				dashboardApplyJobDetailsAction(jobDetailsView, action)
			}
			inputLock.Unlock()
			draw(false)
			continue
		}
		if jobsView.open {
			navigationEntries := listEntries()
			if jobsView.confirmArchive {
				archiveJobID := ""
				switch character {
				case '\r', '\n', 'y', 'Y':
					if len(navigationEntries) > 0 {
						jobsView.selected = min(max(0, jobsView.selected), len(navigationEntries)-1)
						if entry := navigationEntries[jobsView.selected]; !entry.isFolder() {
							archiveJobID = entry.job.ID
						}
					}
					jobsView.confirmArchive = false
				case 3, 4, 'n', 'N', escapeKey:
					jobsView.confirmArchive = false
					jobsView.notice = ""
				}
				inputLock.Unlock()
				refreshJobs := false
				if archiveJobID != "" {
					requestContext, cancel := context.WithTimeout(sessionContext, 5*time.Second)
					archiveErr := client.archiveJob(requestContext, archiveJobID)
					cancel()
					inputLock.Lock()
					jobsView.confirmArchive = false
					if archiveErr != nil {
						jobsView.notice = "Archive failed: " + dashboardText(archiveErr.Error())
					} else {
						jobsView.notice = "Archived " + jobViewText(archiveJobID)
						refreshJobs = true
					}
					inputLock.Unlock()
				}
				draw(refreshJobs)
				continue
			}
			openJobID := ""
			refreshAfterToggle := false
			editFolder := ""
			var selectedEntry *jobsListEntry
			if len(navigationEntries) > 0 {
				jobsView.selected = min(max(0, jobsView.selected), len(navigationEntries)-1)
				selectedEntry = &navigationEntries[jobsView.selected]
			}
			preload := func(command string) {
				commandInput.set(command)
				selectedSuggestion, notice = 0, dashboardNotice{}
				jobsView.open, jobsView.folder = false, ""
			}
			switch character {
			case escapeKey:
				if jobsView.folder == "" {
					jobsView.open = false
					break
				}
				closed := jobsView.folder
				jobsView.folder, jobsView.notice = "", ""
				jobsView.selected, jobsView.scroll = 0, 0
				jobsView.entries = nil
				for index, entry := range listEntries() {
					if entry.isFolder() && entry.folder.Name == closed {
						jobsView.selected = index
					}
				}
			case 3, 4:
				jobsView.open, jobsView.folder = false, ""
			case 'a', 'A':
				jobsView.showAll = !jobsView.showAll
				jobsView.entries = nil
				jobsView.selected, jobsView.scroll = 0, 0
				jobsView.notice = ""
				refreshAfterToggle = true
			case 'd', 'D':
				if !jobsView.archived && selectedEntry != nil && !selectedEntry.isFolder() {
					jobsView.confirmArchive = true
					jobsView.notice = ""
				}
			case ' ':
				if jobsView.archived || selectedEntry == nil {
					break
				}
				if selectedEntry.isFolder() {
					preload(jobsListFolderJobCommand(selectedEntry.folder.Name))
				} else if command := jobsListPreloadCommand(*selectedEntry.job); command != "" {
					preload(command)
				}
			case 'n':
				if !jobsView.archived && jobsView.folder != "" {
					preload(jobsListFolderJobCommand(jobsView.folder))
				}
			case 'f':
				if !jobsView.archived && jobsView.folder == "" {
					preload("folder create ")
				}
			case 'e', 'E':
				if jobsView.archived {
					break
				}
				editFolder = jobsView.folder
				if editFolder == "" && selectedEntry != nil && selectedEntry.isFolder() {
					editFolder = selectedEntry.folder.Name
				}
				if editFolder == "" {
					jobsView.notice = "Select a folder to change its directory"
				} else {
					jobsView.notice = "Choose a new directory for " + editFolder + " in the picker"
				}
			case '\r', '\n':
				if selectedEntry == nil {
					break
				}
				if selectedEntry.isFolder() {
					jobsView.folder = selectedEntry.folder.Name
					jobsView.entries = nil
					jobsView.selected, jobsView.scroll, jobsView.notice = 0, 0, ""
				} else {
					openJobID = selectedEntry.job.ID
				}
			case '\t', 'j':
				dashboardApplyJobsViewAction(&jobsView, "next", len(navigationEntries))
			case 'k':
				dashboardApplyJobsViewAction(&jobsView, "previous", len(navigationEntries))
			case 'g':
				dashboardApplyJobsViewAction(&jobsView, "home", len(navigationEntries))
			case 'G':
				dashboardApplyJobsViewAction(&jobsView, "end", len(navigationEntries))
			}
			inputLock.Unlock()
			if editFolder != "" {
				folder, found := findFolder(editFolder)
				draw(false)
				var moveErr error
				if !found {
					moveErr = fmt.Errorf("folder %q not found", editFolder)
				}
				directory := ""
				if moveErr == nil {
					directory, moveErr = chooseFolderDirectory(folder.WorkspaceRoot)
				}
				if moveErr == nil {
					requestContext, cancel := context.WithTimeout(sessionContext, 5*time.Second)
					folder, moveErr = client.setFolderWorkspace(requestContext, folder.Name, directory)
					cancel()
				}
				inputLock.Lock()
				switch {
				case errors.Is(moveErr, errDirectoryPickerCancelled):
					jobsView.notice = "Directory unchanged"
				case moveErr != nil:
					jobsView.notice = "Folder failed: " + dashboardText(moveErr.Error())
				default:
					jobsView.notice = "Moved " + folder.Name + " to " +
						displayJobDirectory(folder.WorkspaceRoot)
				}
				inputLock.Unlock()
				refreshAfterToggle = true
			}
			if openJobID != "" {
				requestContext, cancel := context.WithTimeout(sessionContext, 5*time.Second)
				details, sections, detailsErr := client.jobView(requestContext, openJobID)
				cancel()
				inputLock.Lock()
				if detailsErr != nil {
					jobsView.open = false
					notice = errorNotice("Jobs: " + detailsErr.Error())
				} else {
					jobDetailsView = &dashboardJobDetailsView{
						job: details.Job, sections: sections,
						returnToJobs: true, keepSelected: true,
					}
				}
				inputLock.Unlock()
			}
			draw(refreshAfterToggle)
			continue
		}
		if character == escapeKey {
			dashboardHandleEscape(&commandInput, &history, &commandView, &selectedSuggestion, &notice)
			inputLock.Unlock()
			draw(false)
			continue
		}
		notice = dashboardNotice{}
		history.reset()
		var shortcut []string
		if inbox.focused(commandView, commandInput.text) {
			shortcut = inbox.shortcut(character)
			if shortcut != nil {
				character = '\r'
			}
		}
		switch character {
		case 5:
			original := commandInput.text
			editorOpen = true
			inputLock.Unlock()
			renderLock.Lock()
			fmt.Fprint(output, dashboardKeyboardDisable, jobsListMouseDisable, "\x1b[?2004l\x1b[?25h\x1b[?1049l")
			restoreErr := term.Restore(int(input.Fd()), terminalState)
			edited, editErr := original, restoreErr
			if restoreErr == nil {
				edited, editErr = editDashboardDraft(sessionContext, original, input, output)
			}
			_, rawErr := term.MakeRaw(int(input.Fd()))
			fmt.Fprint(output, "\x1b[?1049h\x1b[?25l\x1b[?2004h", dashboardKeyboardEnable, jobsListMouseDisable)
			frameRenderer = dashboardFrameRenderer{}
			renderLock.Unlock()
			inputLock.Lock()
			editorOpen = false
			mouseEnabled = false
			if editErr != nil {
				notice = errorNotice(editErr.Error())
			} else {
				commandInput.set(edited)
				notice = dashboardNotice{}
			}
			if rawErr != nil {
				inputLock.Unlock()
				return false, rawErr
			}
			inputLock.Unlock()
			draw(false)
			continue
		case 3:
			if commandView.running {
				cancel := commandCancel
				if cancel != nil {
					commandCancel = nil
					notice = infoNotice("Canceling the running command.")
				} else {
					notice = infoNotice("Waiting for the command to stop.")
				}
				inputLock.Unlock()
				if cancel != nil {
					cancel()
				}
				draw(false)
				continue
			}
			inputLock.Unlock()
			return true, nil
		case 4:
			if commandInput.text == "" {
				inputLock.Unlock()
				return true, nil
			}
			commandInput.delete()
		case 1:
			commandInput.move("home", 1)
		case 2:
			commandInput.move("collapse", 1)
		case 6:
			commandInput.move("expand", 1)
		case 8, 127:
			commandInput.backspace()
			selectedSuggestion = 0
		case 11:
			commandInput.killToLineEnd()
			selectedSuggestion = 0
		case '\t':
			commandInput.set(dashboardFillSuggestionWithContext(
				commandInput.text, selectedSuggestion, workspaceJobs, folders,
			))
			selectedSuggestion = 0
		case 21:
			commandInput.killToLineStart()
			selectedSuggestion = 0
		case 23:
			commandInput.deleteWordBackward()
			selectedSuggestion = 0
		case '\r', '\n':
			parsed := shortcut
			if parsed == nil {
				var clearInput, accepted bool
				parsed, notice, clearInput, accepted = dashboardValidateCommand(commandInput.text, commandView.running)
				if !accepted {
					if clearInput {
						commandInput.set("")
					}
					selectedSuggestion = 0
					inputLock.Unlock()
					draw(false)
					continue
				}
				history.add(commandInput.text)
			}
			if parsed[0] == "respond" {
				inputLock.Unlock()
				requestContext, cancel := context.WithTimeout(sessionContext, 5*time.Second)
				job, respondErr := client.job(requestContext, parsed[1])
				cancel()
				if respondErr == nil && shortcut != nil && job.Status != store.JobWaitingInput {
					respondErr = fmt.Errorf("%s no longer needs input", job.ID)
				}
				if respondErr == nil {
					respondErr = validateRespondJob(job)
				}
				inputLock.Lock()
				if respondErr != nil {
					notice = errorNotice("Respond: " + respondErr.Error())
				} else {
					responseView = &responseEditor{job: job}
					commandInput.set("")
					selectedSuggestion = 0
					commandView.commandMode = false
				}
				inputLock.Unlock()
				draw(false)
				continue
			}
			switch parsed[0] {
			case "exit", "quit":
				inputLock.Unlock()
				return true, nil
			case "clear":
				commandInput.set("")
				selectedSuggestion = 0
				commandView.clearOutput()
				commandView.commandMode = false
				bodyScroll.toBottom()
				inputLock.Unlock()
				draw(false)
				continue
			case "autonomous":
				autonomousCommand, _ := parseDashboardAutonomousCommand(parsed[1:])
				commandInput.set("")
				selectedSuggestion = 0
				commandView.commandMode = false
				if !autonomousCommand.latest && autonomousCommand.resumeID == "" {
					form := newAutonomousForm(autonomousCommand.goal, dashboardWorkspace)
					autonomousFormView = form
					inputLock.Unlock()
					draw(false)
					commandWait.Add(1)
					go func() {
						defer commandWait.Done()
						models, current, modelNotice, modelsErr := loadAutonomousModels(sessionContext)
						inputLock.Lock()
						form.setModels(models, current, modelNotice, modelsErr)
						inputLock.Unlock()
						if sessionContext.Err() == nil {
							draw(false)
						}
					}()
					continue
				}
				inputLock.Unlock()

				requestContext, cancel := context.WithTimeout(sessionContext, 5*time.Second)
				var session store.AutonomousSession
				var autonomousErr error
				if autonomousCommand.latest {
					session, autonomousErr = client.latestAutonomousSession(requestContext)
				} else {
					var details store.AutonomousDetails
					details, autonomousErr = client.autonomousDetails(requestContext, autonomousCommand.resumeID)
					session = details.Session
				}
				cancel()

				inputLock.Lock()
				if autonomousErr != nil {
					notice = errorNotice("Autonomous: " + autonomousErr.Error())
				} else {
					autonomousView = newDashboardAutonomousView(session.ID)
				}
				inputLock.Unlock()
				draw(true)
				continue
			case "archive":
				showAll, _ := parseShowAllFlag(parsed[1:])
				commandInput.set("")
				selectedSuggestion = 0
				commandView.commandMode = false
				jobsView = dashboardJobsView{open: true, archived: true, showAll: showAll}
				inputLock.Unlock()
				draw(true)
				continue
			case "jobs":
				switch {
				case len(parsed) == 1:
					commandInput.set("")
					selectedSuggestion = 0
					commandView.commandMode = false
					jobsView = dashboardJobsView{open: true}
					inputLock.Unlock()
					draw(true)
					continue
				case len(parsed) == 2 && (parsed[1] == "--all" || parsed[1] == "-a"):
					commandInput.set("")
					selectedSuggestion = 0
					commandView.commandMode = false
					jobsView = dashboardJobsView{open: true, showAll: true}
					inputLock.Unlock()
					draw(true)
					continue
				case len(parsed) == 3 && parsed[1] == "view":
					jobID := parsed[2]
					commandInput.set("")
					selectedSuggestion = 0
					commandView.commandMode = false
					inputLock.Unlock()

					requestContext, cancel := context.WithTimeout(sessionContext, 5*time.Second)
					details, sections, detailsErr := client.jobView(requestContext, jobID)
					cancel()
					inputLock.Lock()
					if detailsErr != nil {
						notice = errorNotice("Jobs: " + detailsErr.Error())
					} else {
						jobsView.open = false
						jobDetailsView = &dashboardJobDetailsView{
							job: details.Job, sections: sections, keepSelected: true,
						}
						if shortcut != nil {
							jobDetailsView.focusTranscript()
						}
					}
					inputLock.Unlock()
					draw(false)
					continue
				}
			case "model":
				if interactive, refresh := dashboardModelPickerCommand(parsed[1:]); interactive {
					commandContext, cancel := context.WithCancel(sessionContext)
					commandCancel = cancel
					commandView.start(strings.Join(parsed, " "), "Loading models...\n")
					bodyScroll.toBottom()
					commandInput.set("")
					selectedSuggestion = 0
					inputLock.Unlock()
					draw(false)
					commandWait.Add(1)
					go func() {
						defer commandWait.Done()
						defer cancel()
						picker, loadErr := loadModelPicker(commandContext, currentModelID(), refresh)
						inputLock.Lock()
						commandView.running = false
						commandCancel = nil
						if commandContext.Err() != nil {
							commandView.output = "Model selection canceled.\n"
							commandView.exitCode = 1
						} else if loadErr != nil {
							commandView.output = "Model: " + loadErr.Error() + "\n"
							commandView.exitCode = 1
						} else {
							commandView.discardCurrent()
							modelView = picker
						}
						inputLock.Unlock()
						if sessionContext.Err() == nil {
							draw(false)
						}
					}()
					continue
				}
				fallthrough
			case "auth":
				if dashboardNeedsInteractiveTerminal(parsed) {
					commandInput.set("")
					selectedSuggestion = 0
					commandView.commandMode = false
					editorOpen = true
					inputLock.Unlock()
					renderLock.Lock()
					fmt.Fprint(output, dashboardKeyboardDisable, jobsListMouseDisable, "\x1b[?2004l\x1b[?25h\x1b[?1049l")
					restoreErr := term.Restore(int(input.Fd()), terminalState)
					exitCode := 1
					var runErr error
					if restoreErr != nil {
						runErr = restoreErr
					} else {
						exitCode, runErr = executeInteractiveDashboardCommand(sessionContext, parsed, input, output)
					}
					_, rawErr := term.MakeRaw(int(input.Fd()))
					fmt.Fprint(output, "\x1b[?1049h\x1b[?25l\x1b[?2004h", dashboardKeyboardEnable, jobsListMouseDisable)
					frameRenderer = dashboardFrameRenderer{}
					renderLock.Unlock()
					inputLock.Lock()
					editorOpen = false
					mouseEnabled = false
					switch {
					case runErr != nil:
						notice = errorNotice(runErr.Error())
					case exitCode == 0:
						notice = infoNotice("Sign-in complete.")
						subscriptions.refresh()
					default:
						notice = errorNotice("Sign-in did not complete.")
					}
					if rawErr != nil {
						inputLock.Unlock()
						return false, rawErr
					}
					inputLock.Unlock()
					draw(true)
					continue
				}
				fallthrough
			default:
				inputLock.Unlock()
				startCommand(parsed)
				continue
			}
		default:
			if character == ':' && commandInput.text == "" && !commandView.commandMode {
				commandView.commandMode = true
			} else if !unicode.IsControl(character) && len(commandInput.text) < dashboardDraftLimit {
				commandInput.insert(string(character))
				selectedSuggestion = 0
			}
		}
		inputLock.Unlock()
		draw(false)
	}
}

var dashboardArt = []string{
	`    __________`,
	"  ,'_/_/\\/\\_\\_`.",
	"  `.  \\    /  ,'",
	"    `. \\  / ,'",
	"      `.\\/,'",
}

const (
	dashboardArtColumn   = 20
	dashboardArtMinWidth = 54
	dashboardTagline     = "agents at work in the background"
)

// writeDashboardArtHeader draws the diamond with the title beside it and the
// clock on the right of the first row.
func writeDashboardArtHeader(frame *bytes.Buffer, width int, color bool, clock string) {
	for row, art := range dashboardArt {
		line := dashboardPaint(color, ansiCyan, art)
		used := len(art)
		text, style := "", ""
		switch row {
		case 0:
			text, style = clock, ansiDim
		case 2:
			text, style = dashboardTitle, ansiBold+ansiCyan
		case 3:
			text, style = dashboardTagline, ansiDim
		}
		if text == "" {
			fmt.Fprintln(frame, line)
			continue
		}
		column := dashboardArtColumn
		if row == 0 {
			column = width - len(clock)
		}
		text = dashboardTruncate(text, width-column)
		fmt.Fprintln(frame, line+strings.Repeat(" ", column-used)+dashboardPaint(color, style, text))
	}
}

// chooseFolderDirectory opens the directory picker for a folder.
var chooseFolderDirectory = chooseJobDirectory

// dashboardFitHeight keeps the bottom rows of frame so it never pushes lines
// into the terminal's scrollback.
func dashboardFitHeight(frame string, height int) string {
	lines := strings.Split(strings.TrimSuffix(frame, "\n"), "\n")
	if height > 0 && len(lines) > height {
		lines = lines[len(lines)-height:]
	}
	return strings.Join(lines, "\n")
}

const dashboardWheelLines = 3

// dashboardBodyScroll is how far the dashboard above the input box is scrolled.
// It counts up from the bottom, so new output stays in view until you scroll up.
type dashboardBodyScroll struct {
	offset, total, visible int
}

func (scroll *dashboardBodyScroll) toBottom() { scroll.offset = 0 }

// apply reports whether the action was a scrolling one.
func (scroll *dashboardBodyScroll) apply(action string) bool {
	switch action {
	case "scroll_up":
		scroll.offset += dashboardWheelLines
	case "scroll_down":
		scroll.offset -= dashboardWheelLines
	case "page_up":
		scroll.offset += max(1, scroll.visible-1)
	case "page_down":
		scroll.offset -= max(1, scroll.visible-1)
	case "home":
		scroll.offset = scroll.total
	case "end":
		scroll.offset = 0
	default:
		return false
	}
	scroll.offset = min(max(0, scroll.offset), max(0, scroll.total-scroll.visible))
	return true
}

// fit returns a screenful: the scrolled part of the body above the input box.
func (scroll *dashboardBodyScroll) fit(body, composer string, width, height int, color bool) string {
	trimmedBody := strings.TrimSuffix(body, "\n")
	total := strings.Count(trimmedBody, "\n") + 1
	return scroll.fitRows(total, func(start, end int) string {
		if start == end {
			return ""
		}
		if start == 0 && end == total {
			if strings.HasSuffix(body, "\n") || height <= 0 {
				return body
			}
			return body + "\n"
		}
		lines := strings.Split(trimmedBody, "\n")
		return strings.Join(lines[start:end], "\n") + "\n"
	}, composer, width, height, color)
}

// fitRows asks for just the visible range. Each row ends in a newline.
func (scroll *dashboardBodyScroll) fitRows(total int, window func(int, int) string, composer string, width, height int, color bool) string {
	trimmedComposer := strings.TrimSuffix(composer, "\n")
	visible := height - strings.Count(trimmedComposer, "\n") - 1
	if height <= 0 || visible < 2 {
		*scroll = dashboardBodyScroll{}
		start := 0
		if height > 0 {
			start = max(0, total-max(0, visible))
		}
		return dashboardFitHeight(window(start, total)+composer, height)
	}
	if total <= visible {
		*scroll = dashboardBodyScroll{total: total, visible: visible}
		return window(0, total) + strings.Repeat("\n", visible-total) + trimmedComposer
	}
	// One line says there's more.
	visible--
	// While scrolled up, stay on the same lines as new ones arrive below.
	if scroll.offset > 0 && total > scroll.total {
		scroll.offset += total - scroll.total
	}
	scroll.total, scroll.visible = total, visible
	scroll.offset = min(max(0, scroll.offset), scroll.total-visible)
	end := scroll.total - scroll.offset
	start := end - visible
	var position []string
	if start > 0 {
		position = append(position, fmt.Sprintf("↑ %d above", start))
	}
	if scroll.offset > 0 {
		position = append(position, fmt.Sprintf("↓ %d below", scroll.offset))
	}
	position = append(position, "scroll or PgUp/PgDn")
	hint := dashboardPaint(color, ansiDim, dashboardTruncate("  "+strings.Join(position, " · "), width))
	return window(start, end) + hint + "\n" + trimmedComposer
}

func dashboardTerminalFrame(frame string) string {
	return strings.ReplaceAll(frame, "\n", "\r\n")
}

func dashboardInvalidCommandNotice(command string) string {
	return strings.ReplaceAll(invalidCommandMessage(command), "\n", " ")
}

func dashboardApplyJobsViewAction(
	view *dashboardJobsView,
	action string,
	jobCount int,
) bool {
	return dashboardApplyJobsViewActionAt(view, action, jobCount, time.Now())
}

func dashboardApplyJobsViewActionAt(
	view *dashboardJobsView,
	action string,
	jobCount int,
	now time.Time,
) bool {
	if view != nil && view.confirmArchive && (action == "scroll_up" || action == "scroll_down") {
		return false
	}
	if view == nil || jobCount <= 0 {
		if view != nil {
			view.selected, view.scroll = 0, 0
			view.wheel = listWheelNavigation{}
		}
		return false
	}
	action = view.wheel.filter(action, now)
	switch action {
	case "previous", "scroll_up":
		view.selected--
	case "next", "scroll_down":
		view.selected++
	case "page_up":
		view.selected -= max(1, view.bodyHeight-1)
	case "page_down":
		view.selected += max(1, view.bodyHeight-1)
	case "home":
		view.selected = 0
	case "end":
		view.selected = jobCount - 1
	default:
		return false
	}
	view.selected = min(max(0, view.selected), jobCount-1)
	view.confirmArchive = false
	view.notice = ""
	return true
}

func dashboardApplyJobDetailsAction(
	view *dashboardJobDetailsView,
	action string,
) {
	if view == nil || len(view.sections) == 0 {
		return
	}
	switch action {
	case "previous":
		view.selected = max(0, view.selected-1)
		view.keepSelected = true
	case "next":
		view.selected = min(len(view.sections)-1, view.selected+1)
		view.keepSelected = true
	case "toggle":
		view.sections[view.selected].Expanded = !view.sections[view.selected].Expanded
		view.keepSelected = true
	case "expand":
		view.sections[view.selected].Expanded = true
		view.keepSelected = true
	case "collapse":
		view.sections[view.selected].Expanded = false
		view.keepSelected = true
	case "expand_all":
		for index := range view.sections {
			view.sections[index].Expanded = true
		}
		view.keepSelected = true
	case "collapse_all":
		for index := range view.sections {
			view.sections[index].Expanded = false
		}
		view.keepSelected = true
	case "scroll_up":
		view.scroll--
	case "scroll_down":
		view.scroll++
	case "page_up":
		view.scroll -= max(1, view.bodyHeight-1)
	case "page_down":
		view.scroll += max(1, view.bodyHeight-1)
	case "home":
		view.scroll = 0
	case "end":
		view.scroll = max(0, view.totalLines-view.bodyHeight)
	default:
		return
	}
	view.scroll = min(
		max(0, view.scroll), max(0, view.totalLines-view.bodyHeight),
	)
}

func dashboardNeedsInteractiveTerminal(arguments []string) bool {
	if len(arguments) != 3 || !strings.EqualFold(arguments[0], "auth") || !strings.EqualFold(arguments[1], "login") {
		return false
	}
	target := arguments[2]
	if strings.HasPrefix(target, "-") {
		return false
	}
	provider, ok := normalizeProviderName(target)
	return ok && (provider == agent.ProviderAntigravity || provider == agent.ProviderClaude)
}

func executeInteractiveDashboardCommand(
	ctx context.Context,
	arguments []string,
	input io.Reader,
	output io.Writer,
) (int, error) {
	executable, err := os.Executable()
	if err != nil {
		return 1, fmt.Errorf("could not locate the Pearl executable: %w", err)
	}
	command := exec.CommandContext(ctx, executable, arguments...)
	command.Env = dashboardCommandEnvironment()
	command.Stdin = input
	command.Stdout = output
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		if ctx.Err() != nil {
			return 130, nil
		}
		if exitError, ok := err.(*exec.ExitError); ok {
			return exitError.ExitCode(), nil
		}
		return 1, fmt.Errorf("could not run command: %w", err)
	}
	return 0, nil
}

func executeDashboardCommand(
	ctx context.Context,
	arguments []string,
	appendOutput func(string),
) int {
	executable, err := os.Executable()
	if err != nil {
		appendOutput(fmt.Sprintf("Could not locate the Pearl executable: %v\n", err))
		return 1
	}
	command := exec.CommandContext(ctx, executable, arguments...)
	command.Env = dashboardCommandEnvironment()
	writer := dashboardCommandWriter{write: appendOutput}
	command.Stdout = writer
	command.Stderr = writer
	if err := command.Run(); err != nil {
		if ctx.Err() != nil {
			appendOutput("Command canceled.\n")
			return 130
		}
		if exitError, ok := err.(*exec.ExitError); ok {
			return exitError.ExitCode()
		}
		appendOutput(fmt.Sprintf("Could not run command: %v\n", err))
		return 1
	}
	return 0
}

func dashboardCommandEnvironment() []string {
	environment := os.Environ()
	for index, value := range environment {
		if strings.HasPrefix(value, "NO_COLOR=") {
			environment[index] = "NO_COLOR=1"
			return environment
		}
	}
	return append(environment, "NO_COLOR=1")
}

func dashboardAppendCommandOutput(current, value string) string {
	if len(value) > dashboardCommandBufferLimit {
		return strings.Clone(value[len(value)-dashboardCommandBufferLimit:])
	}
	keep := min(len(current), dashboardCommandBufferLimit-len(value))
	return current[len(current)-keep:] + value
}

func dashboardCommandSuggestions(value string) []dashboardCommandSuggestion {
	return dashboardCommandSuggestionsInternal(value, nil, nil, false)
}

func dashboardCommandSuggestionsWithJobs(
	value string,
	jobs []store.Job,
) []dashboardCommandSuggestion {
	return dashboardCommandSuggestionsInternal(value, jobs, nil, true)
}

func dashboardCommandSuggestionsWithContext(
	value string,
	jobs []store.Job,
	folders []store.Folder,
) []dashboardCommandSuggestion {
	return dashboardCommandSuggestionsInternal(value, jobs, folders, true)
}

func dashboardCommandSuggestionsInternal(
	value string,
	jobs []store.Job,
	folders []store.Folder,
	useJobIDs bool,
) []dashboardCommandSuggestion {
	if _, rest, stripped := dashboardLeadingPrefix(value); stripped {
		if strings.TrimSpace(rest) == "" {
			return dashboardTopLevelSuggestions("")
		}
		value = rest
	}
	input := strings.TrimLeftFunc(value, unicode.IsSpace)
	if input == "" {
		if value == "" {
			return nil
		}
		return dashboardTopLevelSuggestions("")
	}
	separator := strings.IndexFunc(input, unicode.IsSpace)
	if separator == -1 {
		return dashboardTopLevelSuggestions(strings.ToLower(input))
	}
	command := strings.ToLower(input[:separator])
	remainder := strings.TrimSpace(input[separator:])
	trailingSpace := strings.TrimRightFunc(input, unicode.IsSpace) != input
	if useJobIDs && command == "run" {
		return dashboardRunCommandSuggestions(remainder, trailingSpace, jobs)
	}
	if useJobIDs && command == "jobs" {
		return dashboardJobsCommandSuggestions(remainder, trailingSpace, jobs)
	}
	if useJobIDs && command == "respond" {
		return dashboardRespondCommandSuggestions(remainder, trailingSpace, jobs)
	}
	if picker, found := dashboardJobPickers[command]; useJobIDs && found {
		return dashboardJobIDSuggestions(command, remainder, trailingSpace, jobs, picker)
	}
	if command == "auth" {
		if authSuggestions, handled := dashboardAuthCommandSuggestions(remainder, trailingSpace); handled {
			return authSuggestions
		}
	}
	if command == "folder" && len(folders) > 0 {
		if folderSuggestions, handled := dashboardFolderCommandSuggestions(remainder, trailingSpace, folders); handled {
			return folderSuggestions
		}
	}
	if command == "job" && len(folders) > 0 {
		if folderSuggestions, handled := dashboardJobFolderFlagSuggestions(input, trailingSpace, folders); handled {
			return folderSuggestions
		}
	}
	remainder = strings.ToLower(remainder)
	return dashboardCommandItemSuggestions(command, remainder)
}

func dashboardMatchJobID(value, query string) (matched, isPrefix bool) {
	if query == "" {
		return true, true
	}
	lower := strings.ToLower(value)
	escaped := strings.ToLower(dashboardEscapeCommandArgument(value))
	if strings.HasPrefix(escaped, query) || strings.HasPrefix(lower, query) {
		return true, true
	}
	if len([]rune(query)) >= 2 && (strings.Contains(escaped, query) || strings.Contains(lower, query)) {
		return true, false
	}
	return false, false
}

func dashboardAuthCommandSuggestions(
	remainder string,
	trailingSpace bool,
) ([]dashboardCommandSuggestion, bool) {
	lower := strings.ToLower(remainder)
	var (
		subcommand string
		options    []dashboardCommandSuggestion
	)
	for _, candidate := range []struct {
		name    string
		options []dashboardCommandSuggestion
	}{
		{name: "login", options: dashboardAuthLoginOptions},
		{name: "logout", options: dashboardAuthLogoutOptions},
	} {
		if lower == candidate.name {
			subcommand, options = candidate.name, candidate.options
			break
		}
		if strings.HasPrefix(lower, candidate.name) {
			r, _ := utf8.DecodeRuneInString(remainder[len(candidate.name):])
			if unicode.IsSpace(r) {
				subcommand, options = candidate.name, candidate.options
				break
			}
		}
	}
	if subcommand == "" {
		return nil, false
	}
	query := strings.TrimSpace(remainder[len(subcommand):])
	if query == "" {
		return slices.Clone(options), true
	}
	if trailingSpace || strings.IndexFunc(query, unicode.IsSpace) != -1 {
		return nil, true
	}
	query = strings.ToLower(strings.Trim(query, "\"'"))
	prefixMatches := make([]dashboardCommandSuggestion, 0, len(options))
	var substringMatches []dashboardCommandSuggestion
	for _, option := range options {
		matched, isPrefix := dashboardMatchJobID(option.usage, query)
		if !matched {
			continue
		}
		if isPrefix {
			prefixMatches = append(prefixMatches, option)
		} else {
			substringMatches = append(substringMatches, option)
		}
	}
	return append(prefixMatches, substringMatches...), true
}

func dashboardFolderSuggestions(prefix, query string, folders []store.Folder) []dashboardCommandSuggestion {
	query = strings.ToLower(strings.Trim(query, "\"'"))
	var prefixMatches, substringMatches []dashboardCommandSuggestion
	for _, folder := range folders {
		matched, isPrefix := dashboardMatchJobID(folder.Name, query)
		if !matched {
			continue
		}
		description := "Job folder"
		if root := strings.TrimSpace(folder.WorkspaceRoot); root != "" {
			description = dashboardText(displayJobDirectory(root))
		}
		suggestion := dashboardCommandSuggestion{
			usage:       folder.Name,
			completion:  prefix + dashboardEscapeCommandArgument(folder.Name),
			description: description,
		}
		if isPrefix {
			prefixMatches = append(prefixMatches, suggestion)
		} else {
			substringMatches = append(substringMatches, suggestion)
		}
	}
	return append(prefixMatches, substringMatches...)
}

func dashboardFolderCommandSuggestions(
	remainder string,
	trailingSpace bool,
	folders []store.Folder,
) ([]dashboardCommandSuggestion, bool) {
	lower := strings.ToLower(remainder)
	for _, subcommand := range []string{"edit", "remove"} {
		switch {
		case lower == subcommand && trailingSpace:
			return dashboardFolderSuggestions("folder "+subcommand+" ", "", folders), true
		case strings.HasPrefix(lower, subcommand+" "):
			query := strings.TrimSpace(remainder[len(subcommand):])
			if trailingSpace && strings.HasSuffix(query, `\`) {
				query, trailingSpace = query+" ", false
			}
			if trailingSpace && query != "" {
				return nil, true
			}
			return dashboardFolderSuggestions("folder "+subcommand+" ", query, folders), true
		}
	}
	return nil, false
}

func dashboardJobFolderFlagSuggestions(
	input string,
	trailingSpace bool,
	folders []store.Folder,
) ([]dashboardCommandSuggestion, bool) {
	lower := strings.ToLower(input)
	const marker = " --folder "
	index := strings.LastIndex(lower, marker)
	if index == -1 {
		return nil, false
	}
	prefix := input[:index+len(marker)]
	after := input[index+len(marker):]
	query := strings.TrimLeftFunc(after, unicode.IsSpace)
	if query == "" {
		return dashboardFolderSuggestions(prefix, "", folders), true
	}
	trimmedQuery := strings.TrimRightFunc(query, unicode.IsSpace)
	hasTrailing := trimmedQuery != query
	if hasTrailing && strings.HasSuffix(trimmedQuery, `\`) {
		trimmedQuery, hasTrailing = trimmedQuery+" ", false
	}
	if hasTrailing {
		return nil, true
	}
	// If the user started typing another argument after an unescaped space, stop completing folder names.
	for i := 0; i < len(trimmedQuery); i++ {
		if trimmedQuery[i] == ' ' && (i == 0 || trimmedQuery[i-1] != '\\') && !strings.HasPrefix(trimmedQuery, "\"") && !strings.HasPrefix(trimmedQuery, "'") {
			return nil, false
		}
	}
	return dashboardFolderSuggestions(prefix, trimmedQuery, folders), true
}

func dashboardJobsCommandSuggestions(
	remainder string,
	trailingSpace bool,
	jobs []store.Job,
) []dashboardCommandSuggestion {
	const (
		viewCommand = "view"
		allOption   = "--all"
	)
	viewSuggestion := dashboardCommandSuggestion{
		usage:       "view <job-id>",
		completion:  "jobs view ",
		description: "Show job details and transcript",
	}
	allSuggestion := dashboardCommandSuggestion{
		usage:       "--all",
		completion:  "jobs --all",
		description: "List jobs across all workspaces",
	}
	lower := strings.ToLower(remainder)
	if lower == "" {
		return []dashboardCommandSuggestion{viewSuggestion, allSuggestion}
	}
	if strings.HasPrefix(viewCommand, lower) && !trailingSpace {
		return []dashboardCommandSuggestion{viewSuggestion}
	}
	if (strings.HasPrefix(allOption, lower) || lower == "-a") && !trailingSpace {
		return []dashboardCommandSuggestion{allSuggestion}
	}
	if lower != viewCommand && !strings.HasPrefix(lower, viewCommand+" ") {
		return nil
	}

	query := ""
	if lower != viewCommand {
		query = strings.Trim(strings.TrimSpace(remainder[len(viewCommand):]), "\"'")
	}
	query = strings.ToLower(query)
	prefixMatches := make([]dashboardCommandSuggestion, 0, len(jobs))
	substringMatches := make([]dashboardCommandSuggestion, 0)
	for _, job := range jobs {
		matched, isPrefix := dashboardMatchJobID(job.ID, query)
		if !matched {
			continue
		}
		suggestion := dashboardCommandSuggestion{
			usage:       job.ID,
			completion:  "jobs view " + dashboardEscapeCommandArgument(job.ID),
			description: job.Status + "  " + dashboardRunSuggestionDescription(job),
		}
		if isPrefix {
			prefixMatches = append(prefixMatches, suggestion)
		} else {
			substringMatches = append(substringMatches, suggestion)
		}
	}
	return append(prefixMatches, substringMatches...)
}

func dashboardRunCommandSuggestions(
	remainder string,
	trailingSpace bool,
	jobs []store.Job,
) []dashboardCommandSuggestion {
	const detachedOption = "--detach"
	lower := strings.ToLower(remainder)
	detached := false
	query := remainder
	switch {
	case lower == detachedOption && trailingSpace:
		detached = true
		query = ""
	case lower == detachedOption:
		return []dashboardCommandSuggestion{{
			usage:       "--detach <job-id>",
			completion:  "run --detach ",
			description: "Run without attaching",
		}}
	case strings.HasPrefix(lower, detachedOption+" "):
		detached = true
		query = strings.TrimSpace(remainder[len(detachedOption):])
	case strings.HasPrefix(detachedOption, lower) && strings.HasPrefix(lower, "-"):
		return []dashboardCommandSuggestion{{
			usage:       "--detach <job-id>",
			completion:  "run --detach ",
			description: "Run without attaching",
		}}
	case strings.HasPrefix(lower, "-"):
		return nil
	}

	query = strings.Trim(strings.ToLower(query), "\"'")
	prefix := "run "
	if detached {
		prefix = "run --detach "
	}
	prefixMatches := make([]dashboardCommandSuggestion, 0, len(jobs)+1)
	substringMatches := make([]dashboardCommandSuggestion, 0)
	for _, job := range jobs {
		if !jobCanRun(job) {
			continue
		}
		matched, isPrefix := dashboardMatchJobID(job.ID, query)
		if !matched {
			continue
		}
		suggestion := dashboardCommandSuggestion{
			usage:       job.ID,
			completion:  prefix + dashboardEscapeCommandArgument(job.ID),
			description: dashboardRunSuggestionDescription(job),
		}
		if isPrefix {
			prefixMatches = append(prefixMatches, suggestion)
		} else {
			substringMatches = append(substringMatches, suggestion)
		}
	}
	suggestions := append(prefixMatches, substringMatches...)
	if !detached && query == "" {
		suggestions = append(suggestions, dashboardCommandSuggestion{
			usage:       "--detach <job-id>",
			completion:  "run --detach ",
			description: "Run without attaching",
		})
	}
	return suggestions
}

// dashboardJobPicker describes which jobs a job ID argument can name.
type dashboardJobPicker struct {
	include  func(store.Job) bool
	describe func(store.Job) string
	// rank orders suggestions; lower ranks come first.
	rank   func(store.Job) int
	suffix string
	none   string
}

var dashboardJobPickers = map[string]dashboardJobPicker{
	"attach": {
		include:  func(store.Job) bool { return true },
		describe: dashboardJobStatusDescription,
		rank:     dashboardActiveFirst,
		none:     "No jobs to attach to",
	},
	"cancel": {
		include: func(job store.Job) bool {
			switch job.Status {
			case store.JobPending, store.JobQueued, store.JobRunning, store.JobWaitingInput:
				return true
			}
			return false
		},
		describe: dashboardJobStatusDescription,
		rank:     dashboardActiveFirst,
		none:     "No jobs can be cancelled",
	},
	"retry": {
		include:  func(job store.Job) bool { return jobsListAction(job) == "retry" },
		describe: dashboardJobStatusDescription,
		none:     "No finished jobs to retry",
	},
	"respond": {
		include: func(job store.Job) bool {
			return job.Status == store.JobWaitingInput || jobsListAction(job) == "retry"
		},
		describe: dashboardRespondDescription,
		rank: func(job store.Job) int {
			if job.Status == store.JobWaitingInput {
				return 0
			}
			return 1
		},
		none: "No paused or finished jobs",
	},
}

func dashboardActiveFirst(job store.Job) int {
	switch job.Status {
	case store.JobRunning, store.JobWaitingInput, store.JobQueued:
		return 0
	}
	return 1
}

func dashboardJobStatusDescription(job store.Job) string {
	return job.Status + "  " + dashboardRunSuggestionDescription(job)
}

// dashboardJobIDSuggestions lists the jobs that command accepts while the job
// ID is being typed.
func dashboardJobIDSuggestions(
	command, remainder string,
	trailingSpace bool,
	jobs []store.Job,
	picker dashboardJobPicker,
) []dashboardCommandSuggestion {
	if trailingSpace && strings.HasSuffix(remainder, `\`) {
		remainder, trailingSpace = remainder+" ", false
	}
	if trailingSpace && remainder != "" {
		return nil
	}
	query := strings.ToLower(strings.Trim(remainder, "\"'"))
	prefixMatches := make([]*store.Job, 0, len(jobs))
	var substringMatches []*store.Job
	for index := range jobs {
		job := &jobs[index]
		if !picker.include(*job) {
			continue
		}
		matched, isPrefix := dashboardMatchJobID(job.ID, query)
		if !matched {
			continue
		}
		if isPrefix {
			prefixMatches = append(prefixMatches, job)
		} else {
			substringMatches = append(substringMatches, job)
		}
	}
	if picker.rank != nil {
		rankSort := func(left, right *store.Job) int {
			return picker.rank(*left) - picker.rank(*right)
		}
		slices.SortStableFunc(prefixMatches, rankSort)
		slices.SortStableFunc(substringMatches, rankSort)
	}
	matches := append(prefixMatches, substringMatches...)
	suggestions := make([]dashboardCommandSuggestion, 0, len(matches))
	for _, job := range matches {
		suggestions = append(suggestions, dashboardCommandSuggestion{
			usage:       job.ID,
			completion:  command + " " + dashboardEscapeCommandArgument(job.ID) + picker.suffix,
			description: picker.describe(*job),
		})
	}
	if len(suggestions) == 0 && query == "" {
		return []dashboardCommandSuggestion{{
			usage: "<job-id>", completion: command + " ", description: picker.none,
		}}
	}
	return suggestions
}

// dashboardRespondCommandSuggestions lists jobs that can open the answer editor.
func dashboardRespondCommandSuggestions(
	remainder string,
	trailingSpace bool,
	jobs []store.Job,
) []dashboardCommandSuggestion {
	return dashboardJobIDSuggestions("respond", remainder, trailingSpace, jobs, dashboardJobPickers["respond"])
}

func dashboardRespondDescription(job store.Job) string {
	if job.Status != store.JobWaitingInput {
		return "Follow up on " + job.Status + " job: " + dashboardText(job.Prompt)
	}
	question := dashboardText(job.Question)
	if question == "" {
		return "Waiting for an answer"
	}
	return "Asks: " + question
}

func dashboardRunSuggestionDescription(job store.Job) string {
	prompt := dashboardText(job.Prompt)
	directory := strings.TrimSpace(job.WorkspaceRoot)
	if directory == "" {
		return prompt
	}
	directory = dashboardText(displayJobDirectory(directory))
	if directory == "" {
		return prompt
	}
	return prompt + "  " + directory
}

func dashboardEscapeCommandArgument(value string) string {
	var escaped strings.Builder
	for _, character := range value {
		if unicode.IsSpace(character) || character == '\\' || character == '\'' || character == '"' {
			escaped.WriteRune('\\')
		}
		escaped.WriteRune(character)
	}
	return escaped.String()
}

func dashboardTopLevelSuggestions(query string) []dashboardCommandSuggestion {
	suggestions := make([]dashboardCommandSuggestion, 0, len(dashboardCommandDescriptions))
	seen := make(map[string]bool, len(dashboardCommandDescriptions))
	for _, option := range dashboardCommandOptions {
		fields := strings.Fields(option.usage)
		if len(fields) == 0 {
			continue
		}
		command := fields[0]
		if seen[command] || !strings.HasPrefix(command, query) {
			continue
		}
		seen[command] = true
		suggestions = append(suggestions, dashboardCommandSuggestion{
			usage:       command,
			completion:  command,
			description: dashboardCommandDescriptions[command],
		})
	}
	return suggestions
}

func dashboardCommandItemSuggestions(
	command string,
	query string,
) []dashboardCommandSuggestion {
	if _, found := dashboardCommandDescriptions[command]; !found {
		return nil
	}
	prefixMatches := make([]dashboardCommandSuggestion, 0, dashboardSuggestionLimit)
	commandMatches := make([]dashboardCommandSuggestion, 0, dashboardSuggestionLimit)
	for _, option := range dashboardCommandOptions {
		fields := strings.Fields(option.usage)
		if len(fields) == 0 || fields[0] != command {
			continue
		}
		item := strings.TrimSpace(strings.TrimPrefix(option.usage, command))
		if item == "" {
			continue
		}
		suggestion := option
		suggestion.usage = item
		if query == "" || strings.HasPrefix(strings.ToLower(item), query) {
			prefixMatches = append(prefixMatches, suggestion)
		} else {
			commandMatches = append(commandMatches, suggestion)
		}
	}
	suggestions := prefixMatches
	if len(suggestions) == 0 {
		suggestions = commandMatches
	}
	return suggestions
}

func dashboardMoveSuggestion(value string, selected, direction int) int {
	return dashboardMoveSuggestionWithContext(value, selected, direction, nil, nil)
}

func dashboardMoveSuggestionWithJobs(
	value string,
	selected, direction int,
	jobs []store.Job,
) int {
	return dashboardMoveSuggestionWithContext(value, selected, direction, jobs, nil)
}

func dashboardMoveSuggestionWithContext(
	value string,
	selected, direction int,
	jobs []store.Job,
	folders []store.Folder,
) int {
	count := len(dashboardCommandSuggestionsWithContext(value, jobs, folders))
	if count == 0 {
		return 0
	}
	selected = (selected + direction) % count
	if selected < 0 {
		selected += count
	}
	return selected
}

func dashboardFillSuggestion(value string, selected int) string {
	return dashboardFillSuggestionWithContext(value, selected, nil, nil)
}

func dashboardFillSuggestionWithJobs(
	value string,
	selected int,
	jobs []store.Job,
) string {
	return dashboardFillSuggestionWithContext(value, selected, jobs, nil)
}

func dashboardCommandHasArguments(command string) bool {
	prefix := strings.ToLower(command) + " "
	for _, option := range dashboardCommandOptions {
		if strings.HasPrefix(strings.ToLower(option.usage), prefix) {
			return true
		}
	}
	return false
}

func dashboardNormalizeCommandSpacing(value string) string {
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return ""
	}
	normalized := strings.Join(fields, " ")
	if strings.TrimRightFunc(value, unicode.IsSpace) != value {
		normalized += " "
	}
	return normalized
}

func dashboardCompletionApplies(rest, completion string) bool {
	normalized := dashboardNormalizeCommandSpacing(rest)
	if normalized == "" {
		return true
	}
	lowerComp := strings.ToLower(completion)
	lowerNorm := strings.ToLower(normalized)
	if strings.HasPrefix(lowerComp, lowerNorm) {
		return true
	}
	// Preserve quoted/substring argument completions without letting generic
	// command placeholders truncate already-typed arguments.
	if strings.HasSuffix(normalized, " ") {
		return false
	}
	lastSpace := strings.LastIndexByte(normalized, ' ')
	if lastSpace == -1 {
		return false
	}
	head := normalized[:lastSpace+1]
	tail := strings.ToLower(strings.Trim(normalized[lastSpace+1:], "\"'"))
	if tail == "" || !strings.HasPrefix(lowerComp, strings.ToLower(head)) {
		return false
	}
	compTail := strings.ToLower(completion[len(head):])
	if compTail == "" {
		return false
	}
	unescapedCompTail := strings.ReplaceAll(compTail, `\ `, " ")
	return strings.Contains(compTail, tail) || strings.Contains(unescapedCompTail, tail)
}

func dashboardFillSuggestionWithContext(
	value string,
	selected int,
	jobs []store.Job,
	folders []store.Folder,
) string {
	suggestions := dashboardCommandSuggestionsWithContext(value, jobs, folders)
	if len(suggestions) == 0 {
		return value
	}
	selected %= len(suggestions)
	if selected < 0 {
		selected += len(suggestions)
	}
	completion := suggestions[selected].completion
	prefix, rest, stripped := dashboardLeadingPrefix(value)
	if !stripped {
		prefix, rest = "", value
	}
	if strings.TrimSpace(rest) == "" {
		return prefix + completion
	}
	if strings.EqualFold(strings.TrimSpace(rest), completion) &&
		!strings.Contains(completion, " ") &&
		dashboardCommandHasArguments(completion) {
		return prefix + completion + " "
	}
	if !dashboardCompletionApplies(rest, completion) {
		return value
	}
	return prefix + completion
}

// stripDashboardSlashPrefix removes a leading "/" from the first token so
// slash-style commands like "/jobs" or "/model" run normally in the dashboard.
func stripDashboardSlashPrefix(arguments []string) []string {
	if len(arguments) == 0 || !strings.HasPrefix(arguments[0], "/") {
		return arguments
	}
	trimmed := strings.TrimPrefix(arguments[0], "/")
	if trimmed == "" {
		return arguments
	}
	return append([]string{trimmed}, arguments[1:]...)
}

// stripDashboardPearlPrefix removes a leading "pearl" token so commands typed
// with a "pearl " prefix inside the dashboard still run normally.
func stripDashboardPearlPrefix(arguments []string) []string {
	if len(arguments) > 0 && strings.EqualFold(arguments[0], "pearl") {
		return arguments[1:]
	}
	return arguments
}

// dashboardLeadingPrefix splits a leading "pearl" or "/" prefix from composer input.
func dashboardLeadingPrefix(value string) (prefix, rest string, stripped bool) {
	if prefix, rest, stripped = dashboardPearlPrefix(value); stripped {
		return prefix, rest, true
	}
	trimmed := strings.TrimLeftFunc(value, unicode.IsSpace)
	if !strings.HasPrefix(trimmed, "/") {
		return "", value, false
	}
	leadLen := len(value) - len(trimmed)
	return value[:leadLen+1], trimmed[1:], true
}

// dashboardPearlPrefix splits a leading "pearl" token from composer input so
// suggestions and tab completion work even if the user types "pearl".
func dashboardPearlPrefix(value string) (prefix, rest string, stripped bool) {
	trimmed := strings.TrimLeftFunc(value, unicode.IsSpace)
	if len(trimmed) < len("pearl") || !strings.EqualFold(trimmed[:len("pearl")], "pearl") {
		return "", value, false
	}
	afterPearl := trimmed[len("pearl"):]
	if afterPearl == "" {
		return value + " ", "", true
	}
	firstRune, _ := utf8.DecodeRuneInString(afterPearl)
	if !unicode.IsSpace(firstRune) {
		return "", value, false
	}
	rest = strings.TrimLeftFunc(afterPearl, unicode.IsSpace)
	return value[:len(value)-len(rest)], rest, true
}

func parseDashboardCommand(value string) ([]string, error) {
	var arguments []string
	var current strings.Builder
	var quote rune
	escaped := false
	tokenStarted := false

	flush := func() {
		if !tokenStarted {
			return
		}
		arguments = append(arguments, current.String())
		current.Reset()
		tokenStarted = false
	}

	for _, character := range value {
		if escaped {
			current.WriteRune(character)
			escaped = false
			tokenStarted = true
			continue
		}

		if quote != 0 {
			if character == quote {
				quote = 0
				tokenStarted = true
				continue
			}
			if quote == '"' && character == '\\' {
				escaped = true
				continue
			}
			current.WriteRune(character)
			tokenStarted = true
			continue
		}

		switch {
		case character == '\\':
			escaped = true
			tokenStarted = true
		case character == '\'' || character == '"':
			quote = character
			tokenStarted = true
		case unicode.IsSpace(character):
			flush()
		default:
			current.WriteRune(character)
			tokenStarted = true
		}
	}

	if escaped {
		return nil, fmt.Errorf("unfinished escape sequence")
	}
	if quote != 0 {
		return nil, fmt.Errorf("missing closing %c quote", quote)
	}
	flush()
	return arguments, nil
}

func parseDashboardAutonomousCommand(
	arguments []string,
) (dashboardAutonomousCommand, error) {
	if len(arguments) == 1 && arguments[0] == "--latest" {
		return dashboardAutonomousCommand{latest: true}, nil
	}
	if len(arguments) > 0 && arguments[0] == "--resume" {
		if len(arguments) != 2 || strings.TrimSpace(arguments[1]) == "" {
			return dashboardAutonomousCommand{}, errors.New(
				"Usage: autonomous --resume <session-id>",
			)
		}
		return dashboardAutonomousCommand{resumeID: strings.TrimSpace(arguments[1])}, nil
	}
	if len(arguments) > 0 && strings.HasPrefix(arguments[0], "--") {
		return dashboardAutonomousCommand{}, errors.New(
			"Usage: autonomous [--latest | --resume <session-id> | \"goal\"]",
		)
	}
	// With no goal, the form opens empty.
	return dashboardAutonomousCommand{goal: strings.TrimSpace(strings.Join(arguments, " "))}, nil
}

func newDashboardAutonomousView(sessionID string) *dashboardAutonomousView {
	return &dashboardAutonomousView{sessionID: sessionID}
}

func renderDashboard(
	jobs []store.Job,
	now time.Time,
	width int,
	color bool,
	loadErr error,
) string {
	return renderDashboardWithInput(jobs, now, width, color, loadErr, "", "")
}

func renderDashboardWithInput(
	jobs []store.Job,
	now time.Time,
	width int,
	color bool,
	loadErr error,
	commandText string,
	notice string,
) string {
	return renderDashboardWithSelection(
		jobs, now, width, color, loadErr, commandText, notice, 0,
	)
}

func renderDashboardWithSelection(
	jobs []store.Job,
	now time.Time,
	width int,
	color bool,
	loadErr error,
	commandText string,
	notice string,
	selectedSuggestion int,
) string {
	return renderDashboardState(
		jobs, now, width, color, loadErr, commandText, notice,
		selectedSuggestion, dashboardCommandView{},
	)
}

func renderDashboardState(
	jobs []store.Job,
	now time.Time,
	width int,
	color bool,
	loadErr error,
	commandText string,
	notice string,
	selectedSuggestion int,
	commandView dashboardCommandView,
) string {
	body, composer := renderDashboardParts(
		jobs, now, width, color, loadErr, commandText, notice, selectedSuggestion, commandView,
	)
	return body + composer
}

// renderDashboardParts returns what can scroll and the input box that stays put.
func renderDashboardParts(
	jobs []store.Job,
	now time.Time,
	width int,
	color bool,
	loadErr error,
	commandText string,
	notice string,
	selectedSuggestion int,
	commandView dashboardCommandView,
) (string, string) {
	if commandView.workspace != "" {
		jobs = filterJobsForWorkspace(jobs, commandView.workspace)
	}
	inbox := newDashboardInbox(jobs, "")
	return inbox.parts(jobs, now, width, 0, color, loadErr, commandText, notice, selectedSuggestion, commandView)
}

func (inbox *dashboardInbox) parts(jobs []store.Job, now time.Time, width, height int, color bool, loadErr error,
	commandText, notice string, selectedSuggestion int, commandView dashboardCommandView,
) (string, string) {
	body, composer := inbox.panels(jobs, now, width, height, color, loadErr, commandText, notice, selectedSuggestion, commandView)
	if !commandView.hasOutput() {
		return body, composer
	}
	return body + "\n" + renderDashboardCommandOutput(commandView, max(1, width), color) + "\n", composer
}

func (inbox *dashboardInbox) panels(jobs []store.Job, now time.Time, width, height int, color bool, loadErr error,
	commandText, notice string, selectedSuggestion int, commandView dashboardCommandView,
) (string, string) {
	width = max(1, width)
	composer := subscriptionWarningLines(commandView.subscriptions, width, color) + renderDashboardComposerWithView(
		jobs, commandText, dashboardNotice{text: notice, level: commandView.noticeLevel}, width, color, selectedSuggestion,
		commandView, *inbox, loadErr == nil,
	)
	var body string
	hasOutput := commandView.hasOutput()
	if loadErr == nil && len(inbox.jobs) > 0 {
		available := 0
		if height > 0 && !hasOutput {
			available = max(1, height-strings.Count(composer, "\n"))
		}
		body = inbox.render(now, width, available, color, inbox.focused(commandView, commandText))
	} else {
		body = renderDashboardEmpty(jobs, now, width, color, loadErr, !hasOutput)
	}
	return body, composer
}

func renderDashboardEmpty(jobs []store.Job, now time.Time, width int, color bool, loadErr error, showHint bool) string {
	var frame bytes.Buffer
	title := dashboardPaint(color, ansiBold+ansiCyan, dashboardTitle)
	clock := now.Local().Format("15:04:05")
	if width >= dashboardArtMinWidth {
		writeDashboardArtHeader(&frame, width, color, clock)
	} else if width >= len(dashboardTitle)+len(clock)+1 {
		fmt.Fprintf(&frame, "%s%s%s\n", title,
			strings.Repeat(" ", width-len(dashboardTitle)-len(clock)),
			dashboardPaint(color, ansiDim, clock))
	} else {
		fmt.Fprintln(&frame, dashboardPaint(
			color, ansiBold+ansiCyan, dashboardTruncate(dashboardTitle, width),
		))
	}
	fmt.Fprintln(&frame, strings.Repeat("─", width))
	fmt.Fprintln(&frame)

	if loadErr != nil {
		fmt.Fprintln(&frame, dashboardPaint(
			color, ansiRed, dashboardTruncate("Daemon connection lost", width),
		))
		fmt.Fprintln(&frame, dashboardTruncate(dashboardText(loadErr.Error()), width))
		fmt.Fprintln(&frame)
		fmt.Fprintln(&frame, dashboardTruncate("Pearl will retry on the next refresh.", width))
	} else {
		fmt.Fprintln(&frame, dashboardPaint(color, ansiBold, dashboardTruncate("Inbox", width)))
		fmt.Fprintln(&frame, dashboardPaint(color, ansiDim, dashboardTruncate("No active jobs. Pearl is waiting for work.", width)))
		if showHint {
			pendingCount, finishedCount := 0, 0
			for _, job := range jobs {
				if job.Status == store.JobPending {
					pendingCount++
				} else {
					finishedCount++
				}
			}
			var hint string
			if pendingCount > 0 || finishedCount > 0 {
				var counts []string
				if pendingCount > 0 {
					counts = append(counts, fmt.Sprintf("%d pending", pendingCount))
				}
				if finishedCount > 0 {
					counts = append(counts, fmt.Sprintf("%d finished", finishedCount))
				}
				hint = fmt.Sprintf("%s — type \"jobs\" to browse or Space for commands", strings.Join(counts, " · "))
			} else {
				hint = `Try "job <prompt>", "autonomous", "model", or press Space for all commands`
			}
			fmt.Fprintln(&frame, dashboardPaint(
				color, ansiDim, dashboardTruncate(hint, width),
			))
		}
	}
	fmt.Fprintln(&frame)
	return frame.String()
}

func dashboardCommandRows(body string, view dashboardCommandView, width, height int, color bool) *dashboardRows {
	return newDashboardRows(height, func(rows *dashboardRows) {
		for line := range strings.SplitSeq(body, "\n") {
			rows.line(line)
			if rows.done() {
				return
			}
		}
		writeDashboardCommandOutput(rows.line, view, width, color)
		rows.line("")
	})
}

func renderDashboardCommandOutput(view dashboardCommandView, width int, color bool) string {
	var output strings.Builder
	writeDashboardCommandOutput(func(line string) {
		output.WriteString(line)
		output.WriteByte('\n')
	}, view, width, color)
	return output.String()
}

func writeDashboardCommandOutput(line func(string), view dashboardCommandView, width int, color bool) {
	wrote := false
	for _, entry := range view.entries {
		if entry.command == "" {
			continue
		}
		if wrote {
			line("")
		}
		writeDashboardCommandEntry(line, entry, width, color)
		wrote = true
	}
	if view.command != "" {
		if wrote {
			line("")
		}
		writeDashboardCommandEntry(line, dashboardCommandEntry{
			command:  view.command,
			output:   view.output,
			running:  view.running,
			exitCode: view.exitCode,
		}, width, color)
	}
}

func writeDashboardCommandEntry(
	emit func(string),
	entry dashboardCommandEntry,
	width int,
	color bool,
) {
	command := "$ pearl " + dashboardOutputText(entry.command)
	status := "running"
	statusColor := ansiYellow
	if !entry.running {
		status = "done"
		statusColor = ansiGreen
		if entry.exitCode != 0 {
			status = fmt.Sprintf("exit %d", entry.exitCode)
			statusColor = ansiRed
		}
	}
	commandWidth := utf8.RuneCountInString(command)
	statusWidth := utf8.RuneCountInString(status)
	if commandWidth+statusWidth+1 <= width {
		emit(dashboardPaint(color, ansiCyan, command) +
			strings.Repeat(" ", width-commandWidth-statusWidth) +
			dashboardPaint(color, statusColor, status))
	} else {
		emit(dashboardPaint(
			color, ansiCyan, dashboardTruncate(command, width),
		))
	}
	emit(strings.Repeat("─", width))
	lines := dashboardCommandOutputLines(entry.output)
	thinking := entry.running && dashboardCommandStreamsJob(entry.command) &&
		!dashboardModelOutputStarted(lines)
	if len(lines) == 0 {
		message := "Waiting for output..."
		if thinking {
			message = dashboardThinkingMessage
		} else if !entry.running {
			message = "Command completed without output."
		}
		emit(dashboardPaint(
			color, ansiDim, dashboardTruncate(message, width),
		))
		return
	}
	table := dashboardCommandPrintsTable(entry.command)
	for _, line := range lines {
		line = dashboardOutputText(line)
		if table {
			line = dashboardTruncate(line, width)
			if strings.TrimSpace(entry.command) == "jobs" {
				line = dashboardColorJobTableLine(line, color)
			}
			emit(line)
			continue
		}
		modelLine := strings.HasPrefix(line, "[model] ") || strings.HasPrefix(line, "[models] ")
		for wrapped := range jobViewWrappedLines(line, max(1, width)) {
			if modelLine {
				wrapped = dashboardPaint(color, ansiBlue, wrapped)
			}
			emit(wrapped)
		}
	}
	if thinking {
		emit(dashboardPaint(
			color, ansiDim, dashboardTruncate(dashboardThinkingMessage, width),
		))
	}
}

// dashboardCommandStreamsJob reports commands that attach to a job's live output.
func dashboardCommandStreamsJob(command string) bool {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "run":
		return !slices.Contains(fields[1:], "--detach")
	case "retry", "respond", "attach":
		return true
	}
	return false
}

func dashboardModelOutputStarted(lines []string) bool {
	for _, line := range lines {
		for _, marker := range []string{"[reasoning]", "[answer]", "[tool", "[input required]"} {
			if strings.HasPrefix(line, marker) {
				return true
			}
		}
	}
	return false
}

// dashboardCommandPrintsTable reports output whose columns would break if wrapped.
func dashboardCommandPrintsTable(command string) bool {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "jobs":
		return len(fields) < 2 || fields[1] != "view"
	case "archive":
		return true
	case "model":
		return slices.Contains(fields[1:], "--list")
	}
	return false
}

func dashboardCommandOutputLines(value string) []string {
	value = strings.TrimRight(value, "\r\n")
	if value == "" {
		return nil
	}
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	hidden := strings.Count(value, "\n") + 1 - dashboardCommandOutputLimit
	if hidden <= 0 {
		return strings.Split(value, "\n")
	}
	start := len(value)
	for range dashboardCommandOutputLimit {
		start = strings.LastIndexByte(value[:start], '\n')
	}
	lines := strings.Split(value[start:], "\n")
	lines[0] = fmt.Sprintf("... %d earlier lines", hidden)
	return lines
}

func dashboardOutputText(value string) string {
	// Most streamed lines are already printable. Keep slices of the original
	// output in the viewport instead of rebuilding them on every write.
	if strings.IndexFunc(value, func(r rune) bool { return unicode.IsControl(r) || r == utf8.RuneError }) < 0 {
		return value
	}
	var output strings.Builder
	escapeSequence := false
	for _, character := range value {
		if escapeSequence {
			if unicode.IsLetter(character) || character == '~' {
				escapeSequence = false
			}
			continue
		}
		if character == '\x1b' {
			escapeSequence = true
			continue
		}
		if unicode.IsControl(character) {
			output.WriteRune(' ')
			continue
		}
		output.WriteRune(character)
	}
	return output.String()
}

func dashboardColorJobTableLine(value string, color bool) string {
	if !color {
		return value
	}
	start, end, found := dashboardSecondField(value)
	if !found {
		return value
	}
	field := value[start:end]
	code := ""
	switch field {
	case "STATUS":
		code = ansiBold + ansiCyan
	case store.JobQueued, store.JobPending, store.JobRunning, store.JobWaitingInput,
		store.JobCompleted, store.JobFailed, store.JobCancelled, store.JobInterrupted:
		code = jobStatusColor(field)
	default:
		return value
	}
	return value[:start] + dashboardPaint(true, code, field) + value[end:]
}

func dashboardSecondField(value string) (int, int, bool) {
	index := 0
	for index < len(value) && (value[index] == ' ' || value[index] == '\t') {
		index++
	}
	for index < len(value) && value[index] != ' ' && value[index] != '\t' {
		index++
	}
	for index < len(value) && (value[index] == ' ' || value[index] == '\t') {
		index++
	}
	start := index
	for index < len(value) && value[index] != ' ' && value[index] != '\t' {
		index++
	}
	return start, index, start < index
}

func renderDashboardSuggestionLine(prefix, usage, description string, innerWidth int, selected, color bool) string {
	plain := dashboardTruncate(prefix+usage+"  "+description, innerWidth)
	if !color {
		return plain
	}
	usageRunes := len([]rune(prefix + usage))
	plainRunes := []rune(plain)
	if len(plainRunes) <= usageRunes {
		if selected {
			return dashboardPaint(true, ansiBold+ansiCyan, plain)
		}
		return plain
	}
	usagePart := string(plainRunes[:usageRunes])
	descPart := string(plainRunes[usageRunes:])
	if selected {
		return dashboardPaint(true, ansiBold+ansiCyan, usagePart) + dashboardPaint(true, ansiCyan, descPart)
	}
	return usagePart + dashboardPaint(true, ansiDim, descPart)
}

func renderDashboardComposer(
	jobs []store.Job,
	commandText, notice string,
	width int,
	color bool,
	selectedSuggestion int,
	commandRunning bool,
	recalling bool,
	model, harness string,
	running, queued, waiting int,
	daemonActive bool,
	providers ...string,
) string {
	return renderDashboardComposerAtCursor(nil, false, jobs, commandText, notice, width, color,
		selectedSuggestion, commandRunning, recalling, model, harness,
		running, queued, waiting, daemonActive, providers...)
}

func renderDashboardComposerAtCursor(
	inputCursor *int,
	mouseScroll bool,
	jobs []store.Job,
	commandText, notice string,
	width int,
	color bool,
	selectedSuggestion int,
	commandRunning bool,
	recalling bool,
	model, harness string,
	running, queued, waiting int,
	daemonActive bool,
	providers ...string,
) string {
	provider := ""
	if len(providers) > 0 {
		provider = providers[0]
	}
	return renderDashboardComposerWithView(
		jobs, commandText, errorNotice(notice), width, color, selectedSuggestion,
		dashboardCommandView{
			inputCursor: inputCursor,
			mouseScroll: mouseScroll,
			running:     commandRunning,
			recalling:   recalling,
			model:       model,
			harness:     harness,
			provider:    provider,
		},
		dashboardInbox{running: running, queued: queued, waiting: waiting}, daemonActive,
	)
}

func renderDashboardComposerWithView(
	jobs []store.Job,
	commandText string,
	notice dashboardNotice,
	width int,
	color bool,
	selectedSuggestion int,
	view dashboardCommandView,
	inbox dashboardInbox,
	daemonActive bool,
) string {
	var composer strings.Builder
	composer.Grow(width*6 + 128)
	displayText := commandText
	focused := daemonActive && inbox.focused(view, commandText)
	if notice.text != "" {
		writePainted(&composer, color, dashboardNoticeColor(notice.level), dashboardTruncate(notice.text, width))
		composer.WriteByte('\n')
	}
	if !focused {
		composer.WriteString(renderDashboardJobCounts(
			inbox.running, inbox.queued, inbox.waiting, width, color, daemonActive,
		))
		composer.WriteByte('\n')
	}
	if width < 8 {
		value := displayText
		if value == "" {
			value = "Type"
		}
		writeDashboardTruncated(&composer, "› "+value, width)
		composer.WriteByte('\n')
		return composer.String()
	}

	writeBoxRule := func(left, right string) {
		if color {
			composer.WriteString(ansiDim)
		}
		composer.WriteString(left)
		writeRule(&composer, width-2)
		composer.WriteString(right)
		if color {
			composer.WriteString(ansiReset)
		}
		composer.WriteByte('\n')
	}
	writeBar := func() {
		writePainted(&composer, color, ansiDim, "│")
	}

	writeBoxRule("╭", "╮")
	innerWidth := width - 4
	const indicator = "› "
	if commandText == "" {
		placeholder := "Type a Pearl command"
		if view.commandMode {
			placeholder = "█ Type a Pearl command"
		}
		placeholderLimit := max(0, innerWidth-2)
		writeBar()
		composer.WriteByte(' ')
		writePainted(&composer, color, ansiCyan, indicator)
		if color {
			composer.WriteString(ansiDim)
		}
		placeholderRunes := writeDashboardTruncated(&composer, placeholder, placeholderLimit)
		if color {
			composer.WriteString(ansiReset)
		}
		if pad := innerWidth - (2 + placeholderRunes); pad > 0 {
			writeSpaces(&composer, pad)
		}
		composer.WriteByte(' ')
		writeBar()
		composer.WriteByte('\n')
	} else {
		cursor := len(displayText)
		if view.inputCursor != nil {
			cursor = *view.inputCursor
		}
		rows, hiddenAbove, hiddenBelow := composerViewportAtCursor(displayText, cursor, max(1, innerWidth-3), 6)
		for index, row := range rows {
			plainPrefix := "  "
			styledPrefix := plainPrefix
			switch {
			case index == 0 && hiddenAbove:
				plainPrefix = "↑ "
				styledPrefix = dashboardPaint(color, ansiDim, plainPrefix)
			case index == 0:
				plainPrefix = indicator
				styledPrefix = indicator
			case index == len(rows)-1 && hiddenBelow:
				plainPrefix = "↓ "
				styledPrefix = dashboardPaint(color, ansiDim, plainPrefix)
			}
			writeBar()
			composer.WriteByte(' ')
			composer.WriteString(styledPrefix)
			composer.WriteString(row)
			if pad := innerWidth - (utf8.RuneCountInString(plainPrefix) + utf8.RuneCountInString(row)); pad > 0 {
				writeSpaces(&composer, pad)
			}
			composer.WriteByte(' ')
			writeBar()
			composer.WriteByte('\n')
		}
	}
	var suggestions []dashboardCommandSuggestion
	if !view.recalling && commandText != "" {
		suggestions = dashboardCommandSuggestionsWithContext(commandText, jobs, view.folders)
	}
	if len(suggestions) == 0 {
		writeBoxRule("╰", "╯")
	} else {
		writeBoxRule("├", "┤")
		selectedSuggestion %= len(suggestions)
		if selectedSuggestion < 0 {
			selectedSuggestion += len(suggestions)
		}
		start := 0
		if selectedSuggestion >= dashboardSuggestionLimit {
			start = selectedSuggestion - dashboardSuggestionLimit + 1
		}
		end := min(len(suggestions), start+dashboardSuggestionLimit)
		for offset, suggestion := range suggestions[start:end] {
			index := start + offset
			prefix := "  "
			if index == selectedSuggestion {
				prefix = "› "
			}
			plainLine := dashboardTruncate(
				prefix+suggestion.usage+"  "+suggestion.description,
				innerWidth,
			)
			writeBar()
			composer.WriteByte(' ')
			composer.WriteString(renderDashboardSuggestionLine(prefix, suggestion.usage, suggestion.description, innerWidth, index == selectedSuggestion, color))
			if pad := innerWidth - utf8.RuneCountInString(plainLine); pad > 0 {
				writeSpaces(&composer, pad)
			}
			composer.WriteByte(' ')
			writeBar()
			composer.WriteByte('\n')
		}
		writeBoxRule("╰", "╯")
	}
	if focused {
		inbox.writeHint(&composer, view, width, color)
		composer.WriteByte('\n')
	} else if view.model != "" || view.harness != "" || view.workspace != "" {
		var details []string
		if view.provider != "" {
			details = append(details, "Billing: "+billingLabel(daemon.BillingFor(view.provider)))
		}
		if view.model != "" {
			details = append(details, "Model: "+view.model)
		}
		if view.harness != "" {
			details = append(details, "Harness: "+harnessLabel(view.harness))
		}
		if view.workspace != "" {
			details = append(details, "Workspace: "+dashboardText(displayJobDirectory(view.workspace)))
		}
		writeDashboardTruncated(&composer, "  "+strings.Join(details, " · "), width)
		composer.WriteByte('\n')
	}

	leftHint := ""
	if view.running {
		leftHint = "  Ctrl-C to cancel the running command"
	} else if view.recalling {
		leftHint = "  ↑/↓ history · Enter to run · type to edit"
	} else if len(suggestions) > 0 {
		leftHint = fmt.Sprintf(
			"  ↑/↓ choose %d/%d · Tab to fill · Enter to run · Ctrl-C exit",
			selectedSuggestion+1,
			len(suggestions),
		)
	} else if view.commandMode || view.hasOutput() {
		leftHint = "  Esc inbox · ↑/↓ history"
	}
	if leftHint != "" {
		if color {
			composer.WriteString(ansiDim)
		}
		writeDashboardTruncated(&composer, leftHint, width)
		if color {
			composer.WriteString(ansiReset)
		}
		composer.WriteByte('\n')
	}
	if view.inputCursor != nil && view.mouseScroll {
		const selectionHint = "  Mouse scroll on · Shift+drag to select · F2 mouse off"
		if color {
			composer.WriteString(ansiDim)
		}
		writeDashboardTruncated(&composer, selectionHint, width)
		if color {
			composer.WriteString(ansiReset)
		}
		composer.WriteByte('\n')
	}
	return composer.String()
}

func renderDashboardJobCounts(
	running, queued, waiting, width int,
	color bool,
	daemonActive bool,
) string {
	counts := fmt.Sprintf("%d running, %d queued, %d waiting", running, queued, waiting)
	daemonLabel := "● Daemon active"
	daemonColor := ansiGreen
	if !daemonActive {
		daemonLabel = "● Daemon not active"
		daemonColor = ansiRed
	}
	plain := counts + "  " + daemonLabel
	if len([]rune(plain)) > width {
		return dashboardPaint(color, ansiDim, dashboardTruncate(plain, width))
	}
	return fmt.Sprintf("%s, %s, %s  %s",
		dashboardPaint(color, ansiGreen, fmt.Sprintf("%d running", running)),
		dashboardPaint(color, ansiYellow, fmt.Sprintf("%d queued", queued)),
		dashboardPaint(color, ansiMagenta, fmt.Sprintf("%d waiting", waiting)),
		dashboardPaint(color, daemonColor, daemonLabel),
	)
}

func dashboardJobAge(job store.Job, now time.Time) string {
	var buf [16]byte
	return string(appendDashboardJobAge(buf[:0], &job, now))
}

func dashboardPaint(enabled bool, code, value string) string {
	if !enabled {
		return value
	}
	return code + value + ansiReset
}

func dashboardText(value string) string {
	return dashboardTextPrefix(value, len(value))
}

func dashboardTextPrefix(value string, limit int) string {
	if limit <= 0 || value == "" {
		return ""
	}
	// Fast path for clean printable ASCII without leading/trailing/consecutive spaces.
	ascii := true
	prevSpace := true
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= utf8.RuneSelf || c < 0x20 || c == 0x7f {
			ascii = false
			break
		}
		if c == ' ' {
			if prevSpace {
				ascii = false
				break
			}
			prevSpace = true
		} else {
			prevSpace = false
		}
		if i+1 == limit {
			if !prevSpace {
				return value[:limit]
			}
			ascii = false
			break
		}
	}
	if ascii && !prevSpace {
		return value
	}

	var text strings.Builder
	text.Grow(min(len(value), limit))
	space := false
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= utf8.RuneSelf {
			// Fall back to full Unicode handling for the remainder.
			for _, character := range value[i:] {
				if unicode.IsControl(character) || unicode.IsSpace(character) {
					space = text.Len() != 0
					continue
				}
				if space {
					text.WriteByte(' ')
					limit--
					if limit == 0 {
						break
					}
					space = false
				}
				text.WriteRune(character)
				limit--
				if limit <= 0 {
					break
				}
			}
			return text.String()
		}
		if c <= ' ' || c == 0x7f {
			space = text.Len() != 0
			continue
		}
		if space {
			text.WriteByte(' ')
			limit--
			if limit == 0 {
				break
			}
			space = false
		}
		text.WriteByte(c)
		limit--
		if limit <= 0 {
			break
		}
	}
	return text.String()
}

func dashboardTruncate(value string, width int) string {
	if width <= 0 {
		return ""
	}
	if len(value) <= width {
		return value
	}
	cut, count := 0, 0
	for index := range value {
		if count == width-3 {
			cut = index
		}
		if count == width {
			if width <= 3 {
				return value[:index]
			}
			return value[:cut] + "..."
		}
		count++
	}
	return value
}

func dashboardPromptText(value string, width int) string {
	value = strings.Map(func(character rune) rune {
		if unicode.IsControl(character) {
			return ' '
		}
		return character
	}, value)
	characters := []rune(value)
	if width <= 0 {
		return ""
	}
	if len(characters) <= width {
		return value
	}
	if width <= 3 {
		return string(characters[len(characters)-width:])
	}
	return "..." + string(characters[len(characters)-(width-3):])
}

func dashboardWidth(terminal *os.File) int {
	if width, _, err := term.GetSize(int(terminal.Fd())); err == nil && width > 0 {
		return width
	}
	if value, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && value > 0 {
		return value
	}
	return 110
}

func dashboardHeight(terminal *os.File) int {
	if _, height, err := term.GetSize(int(terminal.Fd())); err == nil && height > 0 {
		return height
	}
	return 24
}
