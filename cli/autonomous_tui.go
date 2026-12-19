package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"iter"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
	"golang.org/x/term"
)

type autonomousActivity struct {
	At     time.Time
	Text   string
	Status string
}

// autonomousScreen is what both the dashboard and `pearl autonomous` show.
type autonomousScreen struct {
	details         store.AutonomousDetails
	loadErr         error
	confirmStop     bool
	showReasoning   bool
	scroll          dashboardBodyScroll
	allowJobActions bool
	selectedJobID   string
	visibleJobs     []store.Job
	jobView         *autonomousJobDetailsView
	responseView    *responseEditor
}

type autonomousJobDetailsView struct {
	job             store.Job
	sections        []jobViewSection
	selected        int
	scroll          int
	bodyHeight      int
	totalLines      int
	headerPositions []int
	keepSelected    bool
}

func (view *autonomousJobDetailsView) handleKey(key rune) (closeView, redraw bool) {
	switch key {
	case 3, 4, escapeKey:
		return true, true
	case '\r', '\n', ' ':
		if len(view.sections) > 0 && view.selected >= 0 && view.selected < len(view.sections) {
			view.sections[view.selected].Expanded = !view.sections[view.selected].Expanded
			view.keepSelected = true
			return false, true
		}
	case '\t':
		return false, view.applyAction("next")
	case 'j':
		return false, view.applyAction("scroll_down")
	case 'k':
		return false, view.applyAction("scroll_up")
	case 'a', 'A':
		for index := range view.sections {
			view.sections[index].Expanded = true
		}
		view.keepSelected = true
		return false, true
	case 'c', 'C':
		for index := range view.sections {
			view.sections[index].Expanded = false
		}
		view.keepSelected = true
		return false, true
	case 'g':
		return false, view.applyAction("home")
	case 'G':
		return false, view.applyAction("end")
	}
	return false, false
}

func (view *autonomousJobDetailsView) applyAction(action string) bool {
	maxScroll := max(0, view.totalLines-view.bodyHeight)
	switch action {
	case "previous", "previous_field":
		if view.selected > 0 {
			view.selected--
			view.keepSelected = true
			return true
		}
		if view.scroll > 0 {
			view.scroll--
			return true
		}
		return false
	case "next":
		if view.selected < len(view.sections)-1 {
			view.selected++
			view.keepSelected = true
			return true
		}
		if view.scroll < maxScroll {
			view.scroll++
			return true
		}
		return false
	case "expand":
		if view.selected >= 0 && view.selected < len(view.sections) {
			view.sections[view.selected].Expanded = true
			view.keepSelected = true
			return true
		}
	case "collapse":
		if view.selected >= 0 && view.selected < len(view.sections) {
			view.sections[view.selected].Expanded = false
			view.keepSelected = true
			return true
		}
	case "scroll_up":
		if view.scroll == 0 {
			return false
		}
		view.scroll = max(0, view.scroll-1)
		return true
	case "scroll_down":
		if view.scroll >= maxScroll {
			return false
		}
		view.scroll = min(maxScroll, view.scroll+1)
		return true
	case "page_up":
		view.scroll = max(0, view.scroll-max(1, view.bodyHeight-1))
		return true
	case "page_down":
		view.scroll = min(maxScroll, view.scroll+max(1, view.bodyHeight-1))
		return true
	case "home":
		view.scroll = 0
		return true
	case "end":
		view.scroll = maxScroll
		return true
	}
	return false
}

func (view *autonomousJobDetailsView) render(width, height int, color bool) string {
	screen := renderJobViewScreenWithQuitLabel(
		view.job, view.sections, width, height, view.selected, view.scroll, color, "Esc back",
	)
	if view.keepSelected && view.selected >= 0 && view.selected < len(screen.HeaderPositions) {
		header := screen.HeaderPositions[view.selected]
		if header < view.scroll {
			view.scroll = header
		} else if header >= view.scroll+screen.BodyHeight {
			view.scroll = header - screen.BodyHeight + 1
		}
		screen = renderJobViewScreenWithQuitLabel(
			view.job, view.sections, width, height, view.selected, view.scroll, color, "Esc back",
		)
	}
	view.scroll = min(max(0, view.scroll), max(0, screen.TotalLines-screen.BodyHeight))
	view.bodyHeight = screen.BodyHeight
	view.totalLines = screen.TotalLines
	view.headerPositions = screen.HeaderPositions
	view.keepSelected = false
	return screen.Frame
}

type autonomousScreenResult int

const (
	autonomousScreenStay autonomousScreenResult = iota
	autonomousScreenLeave
	autonomousScreenRefresh
	autonomousScreenStop
	autonomousScreenRedraw
	autonomousScreenViewJob
	autonomousScreenRespondJob
	autonomousScreenSubmitResponse
)

func (screen *autonomousScreen) selectableJobs() []store.Job {
	if len(screen.visibleJobs) > 0 {
		return screen.visibleJobs
	}
	return screen.details.Jobs
}

func (screen *autonomousScreen) selectedJob() (store.Job, bool) {
	jobs := screen.selectableJobs()
	if len(jobs) == 0 {
		return store.Job{}, false
	}
	for _, job := range jobs {
		if job.ID == screen.selectedJobID {
			return job, true
		}
	}
	return jobs[0], true
}

func (screen *autonomousScreen) selectJobDelta(delta int) bool {
	jobs := screen.selectableJobs()
	if len(jobs) == 0 {
		return false
	}
	current := 0
	for index, job := range jobs {
		if job.ID == screen.selectedJobID {
			current = index
			break
		}
	}
	next := min(max(0, current+delta), len(jobs)-1)
	changed := screen.selectedJobID != jobs[next].ID
	screen.selectedJobID = jobs[next].ID
	return changed
}

func (screen *autonomousScreen) selectJobAt(index int) bool {
	jobs := screen.selectableJobs()
	if len(jobs) == 0 {
		return false
	}
	index = min(max(0, index), len(jobs)-1)
	changed := screen.selectedJobID != jobs[index].ID
	screen.selectedJobID = jobs[index].ID
	return changed
}

// handleKey takes one key press and says what the caller should do.
func (screen *autonomousScreen) handleKey(key rune) autonomousScreenResult {
	if screen.responseView != nil {
		submit, cancel := screen.responseView.handleKey(key)
		switch {
		case cancel:
			screen.responseView = nil
			return autonomousScreenRefresh
		case submit:
			return autonomousScreenSubmitResponse
		default:
			return autonomousScreenRedraw
		}
	}
	if screen.jobView != nil {
		closeView, redraw := screen.jobView.handleKey(key)
		if closeView {
			screen.jobView = nil
			return autonomousScreenRefresh
		}
		if redraw {
			return autonomousScreenRedraw
		}
		return autonomousScreenStay
	}
	if screen.showReasoning {
		switch key {
		case 3, 4:
			return autonomousScreenLeave
		case escapeKey, 't', 'T':
			screen.showReasoning = false
			return autonomousScreenRefresh
		case 'j':
			screen.applyAction("next")
		case 'k':
			screen.applyAction("previous")
		case 'g':
			screen.applyAction("home")
		case 'G':
			screen.applyAction("end")
		default:
			return autonomousScreenStay
		}
		return autonomousScreenRedraw
	}
	switch key {
	case 3, 4, escapeKey:
		return autonomousScreenLeave
	case 'r', 'R':
		return autonomousScreenRefresh
	case 't', 'T':
		screen.confirmStop = false
		screen.showReasoning = true
		screen.scroll = dashboardBodyScroll{}
		return autonomousScreenRefresh
	case 'x', 'X':
		if screen.details.Session.Terminal() {
			return autonomousScreenStay
		}
		stopping := screen.confirmStop
		screen.confirmStop = !stopping
		if stopping {
			return autonomousScreenStop
		}
		return autonomousScreenRefresh
	}
	if screen.allowJobActions {
		wasConfirm := screen.confirmStop
		switch key {
		case 'j':
			screen.confirmStop = false
			if screen.selectJobDelta(1) || wasConfirm {
				return autonomousScreenRedraw
			}
			return autonomousScreenStay
		case 'k':
			screen.confirmStop = false
			if screen.selectJobDelta(-1) || wasConfirm {
				return autonomousScreenRedraw
			}
			return autonomousScreenStay
		case '\r', '\n':
			screen.confirmStop = false
			if _, ok := screen.selectedJob(); ok {
				return autonomousScreenViewJob
			}
		case ' ':
			screen.confirmStop = false
			if job, ok := screen.selectedJob(); ok && job.Status == store.JobWaitingInput {
				return autonomousScreenRespondJob
			}
		}
		if wasConfirm {
			screen.confirmStop = false
			return autonomousScreenRefresh
		}
		return autonomousScreenStay
	}
	if screen.confirmStop {
		screen.confirmStop = false
		return autonomousScreenRefresh
	}
	return autonomousScreenStay
}

// applyAction takes an arrow key or the wheel. It returns whether to redraw.
func (screen *autonomousScreen) applyAction(action string) bool {
	return screen.applyActionAtWidth(action, 80)
}

func (screen *autonomousScreen) applyActionAtWidth(action string, width int) bool {
	if screen.responseView != nil {
		screen.responseView.applyAction(action, max(20, width))
		return true
	}
	if screen.jobView != nil {
		return screen.jobView.applyAction(action)
	}
	if screen.showReasoning {
		switch action {
		case "previous":
			screen.scroll.offset++
			action = "clamp"
		case "next":
			screen.scroll.offset--
			action = "clamp"
		}
		if action == "clamp" {
			screen.scroll.offset = min(max(0, screen.scroll.offset), max(0, screen.scroll.total-screen.scroll.visible))
			return true
		}
		return screen.scroll.apply(action)
	}
	if !screen.allowJobActions {
		return false
	}
	switch action {
	case "previous":
		screen.confirmStop = false
		return screen.selectJobDelta(-1)
	case "next":
		screen.confirmStop = false
		return screen.selectJobDelta(1)
	case "home":
		screen.confirmStop = false
		return screen.selectJobAt(0)
	case "end":
		screen.confirmStop = false
		return screen.selectJobAt(len(screen.selectableJobs()) - 1)
	}
	return false
}

// frame draws the whole screen.
func (screen *autonomousScreen) frame(leave string, width, height int, color bool, now time.Time) string {
	if screen.responseView != nil {
		return fitAutonomousFrame(screen.responseView.render(width, height, color), height)
	}
	if screen.jobView != nil {
		return fitAutonomousFrame(screen.jobView.render(width, height, color), height)
	}
	if screen.showReasoning {
		return renderAutonomousReasoningAt(screen.details, &screen.scroll, width, height, color, now)
	}
	frame, visible, selectedID := renderAutonomousScreenCore(
		screen.details, screen.loadErr, width, height, color,
		func(selected *store.Job) string {
			return autonomousScreenHintWithJob(leave, screen.details.Session, screen.confirmStop, screen.allowJobActions, selected)
		},
		screen.allowJobActions, screen.selectedJobID, now,
	)
	screen.visibleJobs = visible
	if screen.allowJobActions {
		screen.selectedJobID = selectedID
	}
	return frame
}

func runAutonomous(args []string) int {
	flags := flag.NewFlagSet("autonomous", flag.ContinueOnError)
	flags.SetOutput(flagOutput(args))
	maxJobs := flags.Int("max-jobs", 0, "total jobs allowed in this session; zero uses settings")
	maxTokens := flags.Int64("max-tokens", 0, "reported token cap for this session; zero uses settings")
	maxCost := flags.Float64("max-cost-usd", 0, "reported spending cap for this session; zero uses settings")
	resume := flags.String("resume", "", "open an autonomous session by ID")
	latest := flags.Bool("latest", false, "open the latest autonomous session")
	status := flags.Bool("status", false, "print session progress without opening the monitor")
	asJSON := flags.Bool("json", false, "print session status as JSON")
	workspacePath := flags.String("workspace", "", "workspace directory path for a new session")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), `Usage: pearl autonomous ["goal"] [--workspace <path>]`)
		fmt.Fprintln(flags.Output(), `       pearl autonomous --latest | --resume <session-id>`)
		fmt.Fprintln(flags.Output(), `       pearl autonomous --status [--resume <session-id>] [--json]`)
		fmt.Fprintln(flags.Output(), "  --status prints progress and a resume command for the latest session by default.")
		fmt.Fprintln(flags.Output(), "  It requires a running daemon and does not open the interactive monitor.")
		fmt.Fprintln(flags.Output(), "  Limits: --max-jobs N --max-tokens N --max-cost-usd USD. Zero uses settings.")
		fmt.Fprintln(flags.Output(), "  Opens the form to start a session, with the goal filled in if you give one.")
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	sessionID := strings.TrimSpace(*resume)
	if *status || *asJSON {
		valid := *status && flags.NArg() == 0 && !(*latest && sessionID != "")
		flags.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "status", "latest", "json":
			case "resume":
				valid = valid && sessionID != ""
			default:
				valid = false
			}
		})
		if !valid {
			return autonomousStatusError(errors.New("usage: pearl autonomous --status [--resume <session-id>] [--json]"), *asJSON)
		}
		return runAutonomousStatus(sessionID, *asJSON)
	}
	if *maxJobs < 0 || *maxTokens < 0 || *maxCost < 0 || math.IsNaN(*maxCost) || math.IsInf(*maxCost, 0) {
		return printError("Autonomous", errors.New("limits must be finite and nonnegative"))
	}
	goal := strings.TrimSpace(strings.Join(flags.Args(), " "))
	opening := *latest || sessionID != ""
	if *latest && sessionID != "" || opening && (goal != "" || *workspacePath != "" || *maxJobs != 0 || *maxTokens != 0 || *maxCost != 0) {
		flags.Usage()
		return 2
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return printError("Autonomous", errors.New("requires an interactive terminal"))
	}
	if err := ensureDaemonRunning(); err != nil {
		return printError("Autonomous", err)
	}
	client, err := newDaemonClient()
	if err != nil {
		return printError("Autonomous", err)
	}

	if !opening {
		workspace, workspaceErr := os.Getwd()
		if *workspacePath != "" {
			workspace, workspaceErr = explicitWorkspace(*workspacePath)
		}
		if workspaceErr != nil {
			return printError("Autonomous", workspaceErr)
		}
		var result autonomousFormResult
		sessionID, result, err = runAutonomousForm(os.Stdin, os.Stdout, client, goal, workspace, store.AutonomousConfig{MaxJobs: *maxJobs, MaxTokens: *maxTokens, MaxCostUSD: *maxCost})
		if err != nil {
			return printError("Autonomous", err)
		}
		if result == autonomousFormCancelled {
			return 0
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *latest || !opening && sessionID == "" {
		requestContext, cancel := context.WithTimeout(ctx, 5*time.Second)
		session, err := client.latestAutonomousSession(requestContext)
		cancel()
		if err != nil {
			return printError("Autonomous", err)
		}
		sessionID = session.ID
	}
	if err := autonomousTUILoop(ctx, os.Stdin, os.Stdout, client, sessionID, 500*time.Millisecond); err != nil &&
		!errors.Is(err, context.Canceled) {
		return printError("Autonomous", err)
	}
	return 0
}

// runAutonomousForm shows the form until it starts a session or the user leaves. It
// returns the new session's ID, or no ID to open the latest one. Keys are read on
// this goroutine so nothing is left reading them when the session screen opens.
func runAutonomousForm(
	input, output *os.File,
	client *daemonClient,
	goal, workspace string,
	limits store.AutonomousConfig,
) (string, autonomousFormResult, error) {
	terminalState, err := term.MakeRaw(int(input.Fd()))
	if err != nil {
		return "", autonomousFormCancelled, fmt.Errorf("enable autonomous input: %w", err)
	}
	defer term.Restore(int(input.Fd()), terminalState)
	fmt.Fprint(output, "\x1b[?1049h\x1b[?25l\x1b[?2004h", dashboardKeyboardEnable, jobsListMouseEnable)
	defer fmt.Fprint(output, jobsListMouseDisable, dashboardKeyboardDisable, "\x1b[?2004l\x1b[?25h\x1b[?1049l")

	form := newAutonomousForm(goal, workspace)
	form.canReloadModels = true
	color := os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
	var lock sync.Mutex
	closed := false
	defer func() {
		lock.Lock()
		closed = true
		lock.Unlock()
	}()
	// draw needs the lock held.
	var frameRenderer dashboardFrameRenderer
	draw := func() {
		width, height, sizeErr := term.GetSize(int(output.Fd()))
		if sizeErr != nil || width <= 0 {
			width = 80
		}
		if sizeErr != nil || height <= 0 {
			height = 24
		}
		frameRenderer.writeTo(output, form.render(width, height, color), width, height)
	}
	lock.Lock()
	draw()
	lock.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startModelLoad := func() {
		go func() {
			models, current, notice, err := loadAutonomousModels(ctx)
			lock.Lock()
			defer lock.Unlock()
			if !closed {
				form.setModels(models, current, notice, err)
				draw()
			}
		}()
	}
	startModelLoad()

	reader := bufio.NewReader(input)
	sequence := ""
	for {
		key, err := readTerminalKey(reader)
		if err != nil {
			return "", autonomousFormCancelled, err
		}
		if sequence != "" {
			sequence += string(key)
			if isComposerEscapePrefix(sequence) {
				continue
			}
			if sequence == "\x1b[200~" {
				sequence = ""
				text, pasteErr := readComposerPaste(reader)
				lock.Lock()
				if pasteErr != nil {
					form.notice = pasteErr.Error()
				} else {
					form.addText(text)
				}
				draw()
				lock.Unlock()
				continue
			}
			decoded, report := composerKeyFromSequence(sequence)
			if !report {
				action, complete := dashboardEscapeAction(sequence)
				if !complete {
					continue
				}
				sequence = ""
				lock.Lock()
				if form.applyAction(action) {
					draw()
				}
				lock.Unlock()
				continue
			}
			sequence = ""
			key = decoded
		}
		if key == '\x1b' {
			sequence = "\x1b"
			continue
		}
		lock.Lock()
		if key == composerNewlineKey || key == '\n' {
			if form.picker == nil && form.focus == autonomousFieldGoal {
				form.addText("\n")
				draw()
				lock.Unlock()
				continue
			}
			key = '\r'
		}
		result := form.handleKey(key)
		switch result {
		case autonomousFormCancelled, autonomousFormOpenLatest:
			lock.Unlock()
			return "", result, nil
		case autonomousFormReloadModels:
			form.startModelReload()
			startModelLoad()
		case autonomousFormBrowse:
			start := form.browseStart()
			lock.Unlock()
			path, browseErr := chooseAutonomousRepository(start)
			lock.Lock()
			form.finishBrowse(path, browseErr)
		case autonomousFormSubmitted:
			config, err := form.config()
			if err != nil {
				form.notice = err.Error()
				break
			}
			config.MaxJobs, config.MaxTokens, config.MaxCostUSD = limits.MaxJobs, limits.MaxTokens, limits.MaxCostUSD
			requestContext, cancelRequest := context.WithTimeout(ctx, 5*time.Second)
			session, err := client.createAutonomousSession(requestContext, config)
			cancelRequest()
			if err != nil {
				form.notice = dashboardText(err.Error())
				break
			}
			lock.Unlock()
			return session.ID, result, nil
		}
		draw()
		lock.Unlock()
	}
}

type autonomousPasteBuffer struct {
	active  bool
	buf     strings.Builder
	matched int
	tooBig  bool
}

func (paste *autonomousPasteBuffer) start() {
	paste.active = true
	paste.buf.Reset()
	paste.matched = 0
	paste.tooBig = false
}

// push feeds one rune of a bracketed paste and reports when the paste ends.
func (paste *autonomousPasteBuffer) push(character rune) (text string, tooBig, done bool) {
	const end = "\x1b[201~"
	if character == escapeKey {
		character = '\x1b'
	}
	if paste.buf.Len() < dashboardDraftLimit+len(end) {
		paste.buf.WriteRune(character)
	} else {
		paste.tooBig = true
	}
	if character == rune(end[paste.matched]) {
		paste.matched++
	} else if character == rune(end[0]) {
		paste.matched = 1
	} else {
		paste.matched = 0
	}
	if paste.matched < len(end) {
		return "", false, false
	}
	paste.active = false
	overLimit := paste.tooBig
	result := ""
	if !overLimit {
		result = strings.TrimSuffix(paste.buf.String(), end)
	}
	paste.buf.Reset()
	paste.matched = 0
	paste.tooBig = false
	return result, overLimit, true
}

func autonomousTUILoop(
	ctx context.Context,
	input, output *os.File,
	client *daemonClient,
	sessionID string,
	refresh time.Duration,
) error {
	terminalState, err := term.MakeRaw(int(input.Fd()))
	if err != nil {
		return fmt.Errorf("enable autonomous input: %w", err)
	}
	defer term.Restore(int(input.Fd()), terminalState)

	fmt.Fprint(output, "\x1b[?1049h\x1b[?25l")
	mouse := false
	keyboard := false
	defer func() {
		if keyboard {
			fmt.Fprint(output, dashboardKeyboardDisable, "\x1b[?2004l")
		}
		if mouse {
			fmt.Fprint(output, jobsListMouseDisable)
		}
		fmt.Fprint(output, "\x1b[?25h\x1b[?1049l")
	}()

	screen := autonomousScreen{allowJobActions: true}
	color := os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
	ticker := time.NewTicker(refresh)
	defer ticker.Stop()
	polling := true
	currentSize := func() (int, int) {
		width, height, sizeErr := term.GetSize(int(output.Fd()))
		if sizeErr != nil || width <= 0 {
			width = 80
		}
		if sizeErr != nil || height <= 0 {
			height = 24
		}
		return width, height
	}
	var frameRenderer dashboardFrameRenderer
	draw := func(load bool) {
		if load {
			requestContext, cancel := context.WithTimeout(ctx, 2*time.Second)
			loaded, err := client.autonomousDetails(requestContext, sessionID)
			cancel()
			screen.loadErr = err
			if err == nil {
				screen.details = loaded
				if loaded.Session.ID != "" {
					if loaded.Session.Terminal() && polling {
						ticker.Stop()
						polling = false
					} else if !loaded.Session.Terminal() && !polling {
						ticker.Reset(refresh)
						polling = true
					}
				}
			}
		}
		// Only scrollable sub-views enable mouse reporting so main screen text stays selectable.
		wantMouse := screen.showReasoning || screen.jobView != nil
		if wantMouse != mouse {
			mouse = wantMouse
			if mouse {
				fmt.Fprint(output, jobsListMouseEnable)
			} else {
				fmt.Fprint(output, jobsListMouseDisable)
			}
		}
		wantKeyboard := screen.responseView != nil
		if wantKeyboard != keyboard {
			keyboard = wantKeyboard
			if keyboard {
				fmt.Fprint(output, "\x1b[?2004h", dashboardKeyboardEnable)
			} else {
				fmt.Fprint(output, dashboardKeyboardDisable, "\x1b[?2004l")
			}
		}
		width, height := currentSize()
		frame := screen.frame("Esc detach", width, height, color, time.Now())
		frameRenderer.writeTo(output, frame, width, height)
	}
	draw(true)

	resize, stopResize := watchDashboardResize()
	defer stopResize()

	type inputResult struct {
		character rune
		err       error
	}
	inputReady := make(chan inputResult, 1)
	go func() {
		reader := bufio.NewReader(input)
		for {
			character, err := readTerminalKey(reader)
			select {
			case inputReady <- inputResult{character: character, err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	sequence := ""
	var paste autonomousPasteBuffer
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-resize:
			draw(false)
		case result := <-inputReady:
			if result.err != nil {
				return result.err
			}
			if paste.active {
				if text, tooBig, done := paste.push(result.character); done {
					if screen.responseView != nil {
						if tooBig {
							screen.responseView.notice = "Answer exceeds 1 MB; text was not added."
						} else {
							screen.responseView.addText(text)
						}
						draw(false)
					}
				}
				continue
			}
			key := result.character
			if sequence != "" {
				sequence += string(key)
				if screen.responseView != nil {
					if isComposerEscapePrefix(sequence) {
						continue
					}
					if sequence == "\x1b[200~" {
						sequence = ""
						paste.start()
						continue
					}
					if decoded, ok := composerKeyFromSequence(sequence); ok {
						sequence = ""
						key = decoded
					} else {
						action, complete := dashboardEscapeAction(sequence)
						if !complete {
							continue
						}
						sequence = ""
						width, _ := currentSize()
						if screen.applyActionAtWidth(action, width) {
							draw(false)
						}
						continue
					}
				} else {
					action, complete := jobViewEscapeAction(sequence)
					if !complete {
						continue
					}
					sequence = ""
					width, _ := currentSize()
					if screen.applyActionAtWidth(action, width) {
						draw(false)
					}
					continue
				}
			} else if key == '\x1b' {
				sequence = "\x1b"
				continue
			}
			switch screen.handleKey(key) {
			case autonomousScreenLeave:
				return nil
			case autonomousScreenRedraw:
				draw(false)
			case autonomousScreenRefresh:
				draw(true)
			case autonomousScreenStop:
				requestContext, cancel := context.WithTimeout(ctx, 5*time.Second)
				if err := client.stopAutonomousSession(requestContext, sessionID); err != nil {
					screen.loadErr = err
				}
				cancel()
				draw(true)
			case autonomousScreenViewJob:
				job, ok := screen.selectedJob()
				if !ok {
					break
				}
				requestContext, cancel := context.WithTimeout(ctx, 5*time.Second)
				details, sections, err := client.jobView(requestContext, job.ID)
				cancel()
				if err != nil {
					screen.loadErr = err
					draw(false)
					break
				}
				screen.loadErr = nil
				screen.jobView = &autonomousJobDetailsView{job: details.Job, sections: sections, keepSelected: true}
				draw(false)
			case autonomousScreenRespondJob:
				job, ok := screen.selectedJob()
				if !ok || job.Status != store.JobWaitingInput {
					break
				}
				requestContext, cancel := context.WithTimeout(ctx, 5*time.Second)
				fresh, err := client.job(requestContext, job.ID)
				cancel()
				if err == nil {
					job = fresh
				}
				if err := validateRespondJob(job); err != nil {
					screen.loadErr = err
					draw(false)
					break
				}
				screen.loadErr = nil
				screen.responseView = &responseEditor{job: job}
				draw(false)
			case autonomousScreenSubmitResponse:
				if screen.responseView == nil {
					break
				}
				targetID := screen.responseView.job.ID
				answer := screen.responseView.answer.text
				requestContext, cancel := context.WithTimeout(ctx, 5*time.Second)
				_, _, err := client.respondToJob(requestContext, targetID, answer)
				cancel()
				if err != nil {
					screen.responseView.notice = dashboardText(err.Error())
					draw(false)
					break
				}
				screen.responseView = nil
				screen.loadErr = nil
				draw(true)
			}
		case <-ticker.C:
			if screen.jobView == nil && screen.responseView == nil {
				draw(true)
			}
		}
	}
}

// buildAutonomousActivity lists what happened from what's saved, so it's the same
// whenever the screen is opened.
func buildAutonomousActivity(details store.AutonomousDetails) []autonomousActivity {
	session := details.Session
	activity := []autonomousActivity{{At: session.CreatedAt, Text: "session started", Status: store.AutonomousRunning}}
	for _, turn := range details.Turns {
		if turn.FinishedAt != nil && turn.Outcome != "" {
			activity = append(activity, autonomousActivity{
				At: *turn.FinishedAt, Status: store.AutonomousReviewing,
				Text: fmt.Sprintf("orchestrator · %s", dashboardText(turn.Outcome)),
			})
		}
	}
	assigned := make(map[string]string, len(details.Jobs))
	for _, job := range details.Jobs {
		if job.AssignedModel != "" {
			assigned[job.ID] = " · " + modelLabel(job.AssignedModel)
		}
	}
	statuses := make(map[string]string, len(details.Jobs))
	for _, event := range details.Events {
		previous, found := statuses[event.JobID]
		switch {
		case !found:
			activity = append(activity, autonomousActivity{
				At: event.CreatedAt, Status: event.Data,
				Text: "created " + event.JobID + " · " + event.Data + assigned[event.JobID],
			})
		case previous != event.Data:
			activity = append(activity, autonomousActivity{
				At: event.CreatedAt, Status: event.Data,
				Text: event.JobID + " · " + previous + " → " + event.Data,
			})
		}
		statuses[event.JobID] = event.Data
	}
	if session.FinishedAt != nil {
		activity = append(activity, autonomousActivity{At: *session.FinishedAt, Status: session.Status, Text: "session " + session.Status})
	}
	sort.SliceStable(activity, func(left, right int) bool { return activity[left].At.Before(activity[right].At) })
	return activity
}

func renderAutonomousScreen(
	details store.AutonomousDetails,
	loadErr error,
	width, height int,
	color bool,
	now time.Time,
) string {
	return renderAutonomousScreenAt(
		details, loadErr, width, height, color,
		autonomousScreenHint("Esc detach", details.Session, false), now,
	)
}

// autonomousScreenHint names the keys that work right now.
func autonomousScreenHint(leave string, session store.AutonomousSession, confirmStop bool) string {
	return autonomousScreenHintWithJob(leave, session, confirmStop, false, nil)
}

func autonomousScreenHintWithJob(
	leave string,
	session store.AutonomousSession,
	confirmStop, allowJobActions bool,
	selected *store.Job,
) string {
	if confirmStop {
		return "Press x again to stop this session and its jobs · any other key keeps it going"
	}
	parts := []string{leave}
	if allowJobActions && selected != nil {
		parts = append(parts, "Enter view")
		if selected.Status == store.JobWaitingInput {
			parts = append(parts, "Space answer")
		}
	}
	parts = append(parts, "t full reasoning", "r refresh")
	if !session.Terminal() {
		parts = append(parts, "x stop")
		if !allowJobActions || selected == nil {
			parts = append(parts, "work continues in daemon")
		}
	}
	return strings.Join(parts, " · ")
}

// autonomousSessionSettings is the screen's line about what the user chose.
func autonomousSessionSettings(session store.AutonomousSession) string {
	parts := []string{filepath.Base(session.WorkspaceRoot)}
	if session.Orchestrator.ID != "" {
		parts = append(parts, "Orchestrator: "+autonomousModelName(session.Orchestrator))
	}
	switch {
	case session.AllModels:
		parts = append(parts, "Subagents: all models")
	case len(session.AllowedModels) > 0:
		names := make([]string, 0, len(session.AllowedModels))
		for _, model := range session.AllowedModels {
			names = append(names, autonomousModelName(model))
		}
		parts = append(parts, "Subagents: "+strings.Join(names, ", "))
	}
	if session.MaxSubagents > 0 {
		parts = append(parts, fmt.Sprintf("Max %d at once", session.MaxSubagents))
	}
	return strings.Join(parts, " · ")
}

// autonomousQuietNotice is how long a model can say nothing before the screen says so.
const autonomousQuietNotice = 45 * time.Second

// autonomousDuration is a short running time: 42s, 1m 04s, 2h 05m.
func autonomousDuration(elapsed time.Duration) string {
	seconds := int(max(0, elapsed).Seconds())
	switch {
	case seconds < 60:
		return fmt.Sprintf("%ds", seconds)
	case seconds < 3600:
		return fmt.Sprintf("%dm %02ds", seconds/60, seconds%60)
	}
	return fmt.Sprintf("%dh %02dm", seconds/3600, seconds/60%60)
}

// autonomousStats is the line that shows how far along the session is.
func autonomousStats(details store.AutonomousDetails, now time.Time) string {
	session := details.Session
	end := now
	if session.FinishedAt != nil {
		end = *session.FinishedAt
	}
	counts := map[string]int{}
	passed, failed := 0, 0
	for _, job := range details.Jobs {
		counts[job.Status]++
		switch job.Verification {
		case "passed":
			passed++
		case "failed":
			failed++
		}
	}
	parts := []string{
		"Elapsed " + autonomousDuration(end.Sub(session.CreatedAt)),
		fmt.Sprintf("Jobs: %d created", len(details.Jobs)),
		fmt.Sprintf("%d completed", counts[store.JobCompleted]),
		fmt.Sprintf("%d running", counts[store.JobRunning]),
	}
	add := func(count int, label string) {
		if count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", count, label))
		}
	}
	add(counts[store.JobQueued], "queued")
	add(counts[store.JobWaitingInput], "need your answer")
	add(counts[store.JobFailed]+counts[store.JobInterrupted], "failed")
	add(counts[store.JobCancelled], "cancelled")
	add(passed, "tests passed")
	add(failed, "tests failed")
	if len(details.Turns) > 0 {
		parts = append(parts, fmt.Sprintf("Turn %d", details.Turns[len(details.Turns)-1].Turn))
	}
	return strings.Join(parts, " · ")
}

// autonomousOpenTurn is the turn in progress, if any.
func autonomousOpenTurn(details store.AutonomousDetails) (store.AutonomousTurn, bool) {
	if details.Session.Terminal() || len(details.Turns) == 0 {
		return store.AutonomousTurn{}, false
	}
	last := details.Turns[len(details.Turns)-1]
	return last, last.FinishedAt == nil
}

func autonomousBytes(size int) string {
	if size < 1024 {
		return fmt.Sprintf("%d B", size)
	}
	return fmt.Sprintf("%.1f KB", float64(size)/1024)
}

// autonomousOrchestratorStatus says what the orchestrator is doing right now.
func autonomousOrchestratorStatus(details store.AutonomousDetails, now time.Time) string {
	session := details.Session
	name := "The orchestrator"
	if session.Orchestrator.ID != "" {
		name = autonomousModelName(session.Orchestrator)
	}
	if turn, open := autonomousOpenTurn(details); open {
		elapsed := autonomousDuration(now.Sub(turn.StartedAt))
		// A long quiet spell is worth saying out loud: it may be stuck, not thinking.
		heard := turn.StartedAt
		if turn.UpdatedAt != nil {
			heard = *turn.UpdatedAt
		}
		if quiet := now.Sub(heard); quiet >= autonomousQuietNotice {
			return fmt.Sprintf("%s has been quiet for %s · turn %d", name, autonomousDuration(quiet), turn.Turn)
		}
		if turn.DecisionBytes > 0 {
			return fmt.Sprintf("%s is writing jobs · %s · %s", name, autonomousBytes(turn.DecisionBytes), elapsed)
		}
		return fmt.Sprintf("%s is thinking · turn %d · %s", name, turn.Turn, elapsed)
	}
	switch session.Status {
	case store.AutonomousWaitingInput:
		for _, job := range details.Jobs {
			if job.Status == store.JobWaitingInput {
				if question := jobViewOneLine(job.Question); question != "" {
					return fmt.Sprintf("Paused: %s asks %q", jobViewText(job.ID), question)
				}
				return fmt.Sprintf("Paused: %s needs your answer", jobViewText(job.ID))
			}
		}
		return "Paused: a job needs your answer"
	case store.AutonomousCompleted, store.AutonomousFailed, store.AutonomousCancelled:
		return "Session " + session.Status
	}
	running := 0
	for _, job := range details.Jobs {
		if job.Status == store.JobRunning || job.Status == store.JobQueued {
			running++
		}
	}
	if running > 0 {
		return fmt.Sprintf("Waiting for a job to report back · %d still going", running)
	}
	if len(details.Turns) > 0 {
		return name + " is about to read the latest report"
	}
	return name + " is starting"
}

// autonomousReasoningRows returns the end of what the orchestrator last said.
func autonomousReasoningRows(details store.AutonomousDetails, rows, width int, color bool) []string {
	reasoning := ""
	for index := len(details.Turns) - 1; index >= 0 && reasoning == ""; index-- {
		reasoning = strings.TrimSpace(details.Turns[index].Reasoning)
	}
	if reasoning == "" {
		return []string{dashboardPaint(color, ansiDim, dashboardTruncate("  Waiting for the model's first words.", width))}
	}
	if rows <= 0 {
		return nil
	}
	tail := make([]string, rows)
	total := 0
	for line := range autonomousTextLines(reasoning, width-2) {
		tail[total%rows] = line
		total++
	}
	lines := make([]string, 0, min(rows, total))
	for i := max(0, total-rows); i < total; i++ {
		lines = append(lines, "  "+tail[i%rows])
	}
	return lines
}

// autonomousTextLines wraps by word and keeps the model's line breaks, but
// skips blank lines, which waste rows on a small screen.
func autonomousTextLines(text string, width int) iter.Seq[string] {
	return func(yield func(string) bool) {
		for text != "" {
			var line string
			line, text, _ = strings.Cut(text, "\n")
			line = dashboardText(line)
			if line == "" {
				continue
			}
			for wrapped := range jobViewWrappedLines(line, max(8, width)) {
				if !yield(wrapped) {
					return
				}
			}
		}
	}
}

// autonomousVisibleJobs picks what fits, with work in progress first, and keeps
// them in the order they were created.
func autonomousVisibleJobs(jobs []store.Job, rows int) []store.Job {
	if len(jobs) <= rows {
		return jobs
	}
	chosen := make(map[string]bool, rows)
	remaining := rows
	for _, wanted := range []func(store.Job) bool{
		func(job store.Job) bool { return job.Status == store.JobRunning || job.Status == store.JobWaitingInput },
		func(job store.Job) bool { return job.Status == store.JobQueued },
		func(store.Job) bool { return true },
	} {
		// Newest first within each group.
		for _, job := range slices.Backward(jobs) {
			if remaining > 0 && !chosen[job.ID] && wanted(job) {
				chosen[job.ID] = true
				remaining--
			}
		}
	}
	visible := make([]store.Job, 0, rows)
	for _, job := range jobs {
		if chosen[job.ID] {
			visible = append(visible, job)
		}
	}
	return visible
}

func autonomousOutcomeLines(session store.AutonomousSession, width, maxLines int, color bool) []string {
	var text, style string
	if errText := strings.TrimSpace(session.Error); errText != "" {
		text = "Error: " + errText
		style = ansiBold + ansiRed
	} else if summary := strings.TrimSpace(session.Summary); summary != "" {
		text = "Summary: " + summary
		style = ansiBold + ansiGreen
	} else {
		return nil
	}
	maxLines = max(1, maxLines)
	var wrapped []string
	for line := range autonomousTextLines(text, width) {
		wrapped = append(wrapped, line)
		if len(wrapped) > maxLines {
			break
		}
	}
	if len(wrapped) == 0 {
		return nil
	}
	if len(wrapped) > maxLines {
		wrapped = wrapped[:maxLines]
		last := wrapped[maxLines-1]
		if width > 3 {
			wrapped[maxLines-1] = dashboardTruncate(last, width-3) + "..."
		}
	}
	lines := make([]string, 0, len(wrapped))
	for _, line := range wrapped {
		lines = append(lines, dashboardPaint(color, style, dashboardTruncate(line, width)))
	}
	return lines
}

func renderAutonomousScreenAt(
	details store.AutonomousDetails,
	loadErr error,
	width, height int,
	color bool,
	hint string,
	now time.Time,
) string {
	frame, _, _ := renderAutonomousScreenCore(
		details, loadErr, width, height, color,
		func(*store.Job) string { return hint },
		false, "", now,
	)
	return frame
}

func renderAutonomousScreenCore(
	details store.AutonomousDetails,
	loadErr error,
	width, height int,
	color bool,
	hintFn func(*store.Job) string,
	allowJobActions bool,
	selectedJobID string,
	now time.Time,
) (string, []store.Job, string) {
	width = max(32, width)
	height = max(12, height)
	var head []string
	title := "Pearl autonomous"
	status := details.Session.Status
	if status == "" {
		status = "connecting"
	}
	statusText := strings.ToUpper(status)
	titleWidth := len([]rune(title))
	statusWidth := len([]rune(statusText))
	if titleWidth+statusWidth+1 <= width {
		head = append(head, dashboardPaint(color, ansiBold+ansiCyan, title)+
			strings.Repeat(" ", width-titleWidth-statusWidth)+
			dashboardPaint(color, jobStatusColor(status), statusText))
	} else {
		head = append(head, dashboardTruncate(title, width))
	}
	head = append(head, dashboardPaint(color, ansiDim, strings.Repeat("─", width)))
	if loadErr != nil {
		head = append(head, dashboardPaint(color, ansiRed, dashboardTruncate("Daemon: "+dashboardText(loadErr.Error()), width)))
	}
	if details.Session.ID != "" {
		head = append(head, dashboardTruncate("Goal: "+dashboardText(details.Session.Goal), width))
		head = append(head, dashboardPaint(color, ansiDim, dashboardTruncate(autonomousSessionSettings(details.Session), width)))
		for line := range autonomousTextLines(autonomousStats(details, now), width) {
			head = append(head, dashboardPaint(color, ansiBold, line))
		}
		if plan := dashboardText(details.Session.Plan); plan != "" && height >= 30 {
			head = append(head, dashboardTruncate("Plan: "+plan, width))
		}
	}

	maxOutcome := max(1, min(4, height/4))
	if avail := height - len(head) - 8; avail < maxOutcome {
		maxOutcome = max(1, avail)
	}
	outcome := autonomousOutcomeLines(details.Session, width, maxOutcome, color)

	// Three section titles, any outcome banner, and the footer's two lines are fixed,
	// and the rest is shared. Reasoning gets whatever the other sections don't need.
	room := max(3, height-len(head)-len(outcome)-5)
	jobRows := min(max(1, len(details.Jobs)), max(1, room/2))
	activity := buildAutonomousActivity(details)
	if details.Session.ID == "" {
		activity = nil
	}
	activityRows := min(max(1, len(activity)), 5, max(1, (room-jobRows)/2))
	reasoningRows := max(1, room-jobRows-activityRows)

	body := append([]string(nil), head...)
	body = append(body, dashboardPaint(color, ansiBold, dashboardTruncate(
		"ORCHESTRATOR · "+autonomousOrchestratorStatus(details, now), width)))
	reasoning := autonomousReasoningRows(details, reasoningRows, width, color)
	body = append(body, reasoning...)
	for used := len(reasoning); used < reasoningRows; used++ {
		body = append(body, "")
	}

	visibleJobs := autonomousVisibleJobs(details.Jobs, jobRows)
	jobsTitle := "JOBS"
	if len(visibleJobs) < len(details.Jobs) {
		jobsTitle = fmt.Sprintf("JOBS (showing %d of %d)", len(visibleJobs), len(details.Jobs))
	}
	body = append(body, dashboardPaint(color, ansiBold, dashboardTruncate(jobsTitle, width)))
	var selectedJob *store.Job
	resolvedSelectedID := ""
	if len(details.Jobs) == 0 {
		body = append(body, dashboardPaint(color, ansiDim, dashboardTruncate("  The orchestrator hasn't started any yet.", width)))
	} else {
		if allowJobActions && len(visibleJobs) > 0 {
			for index := range visibleJobs {
				if visibleJobs[index].ID == selectedJobID {
					selectedJob = &visibleJobs[index]
					resolvedSelectedID = visibleJobs[index].ID
					break
				}
			}
			if selectedJob == nil {
				selectedJob = &visibleJobs[0]
				resolvedSelectedID = visibleJobs[0].ID
			}
		}
		for _, job := range visibleJobs {
			selected := allowJobActions && resolvedSelectedID != "" && job.ID == resolvedSelectedID
			body = append(body, renderAutonomousJobRow(job, details.JobActivity[job.ID], width, selected, color, now))
		}
	}

	body = append(body, dashboardPaint(color, ansiBold, "ACTIVITY"))
	for _, entry := range activity[max(0, len(activity)-activityRows):] {
		line := entry.At.Local().Format("15:04:05") + "  " + entry.Text
		body = append(body, dashboardPaint(color, jobStatusColor(entry.Status), dashboardTruncate(line, width)))
	}

	footerHint := ""
	if hintFn != nil {
		footerHint = hintFn(selectedJob)
	}
	if footerHint == "" {
		footerHint = "Session active"
	}
	bodyLimit := max(1, height-2-len(outcome))
	if len(body) > bodyLimit {
		body = body[:bodyLimit]
	}
	for len(body) < bodyLimit {
		body = append(body, "")
	}
	body = append(body, outcome...)
	body = append(body,
		dashboardPaint(color, ansiDim, strings.Repeat("─", width)),
		dashboardPaint(color, ansiDim, dashboardTruncate(dashboardText(footerHint), width)),
	)
	return strings.Join(body, "\n") + "\n", visibleJobs, resolvedSelectedID
}

// renderAutonomousReasoningAt is the full, scrollable account of the session.
func renderAutonomousReasoningAt(
	details store.AutonomousDetails,
	scroll *dashboardBodyScroll,
	width, height int,
	color bool,
	now time.Time,
) string {
	width = max(32, width)
	height = max(12, height)
	rows := newDashboardRows(height, func(rows *dashboardRows) {
		addText := func(text, style string) bool {
			if !color {
				style = ""
			}
			wrote := false
			for line := range autonomousTextLines(text, width-2) {
				rows.add(dashboardRow{text: line, style: style, indent: true})
				wrote = true
				if rows.done() {
					break
				}
			}
			return wrote
		}
		rows.line(dashboardPaint(color, ansiBold+ansiCyan, dashboardTruncate("Orchestrator reasoning · "+autonomousStats(details, now), width)))
		rows.line(dashboardPaint(color, ansiDim, strings.Repeat("─", width)))
		if plan := strings.TrimSpace(details.Session.Plan); plan != "" {
			rows.line(dashboardPaint(color, ansiBold, "Current plan"))
			addText(plan, "")
			rows.line("")
		}
		if len(details.Turns) == 0 {
			rows.line(dashboardPaint(color, ansiDim, "The orchestrator hasn't started yet."))
		}
		for _, turn := range details.Turns {
			if rows.done() {
				return
			}
			end := now
			if turn.FinishedAt != nil {
				end = *turn.FinishedAt
			}
			heading := fmt.Sprintf("Turn %d · %s · %s", turn.Turn, turn.StartedAt.Local().Format("15:04:05"), autonomousDuration(end.Sub(turn.StartedAt)))
			if turn.Trigger != "" {
				heading += " · " + dashboardText(turn.Trigger)
			}
			rows.line(dashboardPaint(color, ansiBold, dashboardTruncate(heading, width)))
			hasReasoning := addText(turn.Reasoning, "")
			switch {
			case turn.Outcome != "":
				rows.line(dashboardPaint(color, ansiCyan, dashboardTruncate("  → "+dashboardText(turn.Outcome), width)))
			case details.Session.Terminal() || turn.FinishedAt != nil:
			case turn.DecisionBytes > 0:
				rows.line(dashboardPaint(color, ansiDim, "  Writing its plan and job assignments · "+autonomousBytes(turn.DecisionBytes)))
			case !hasReasoning:
				rows.line(dashboardPaint(color, ansiDim, "  Waiting for the model's first words."))
			}
			rows.line("")
		}
		if errText := strings.TrimSpace(details.Session.Error); errText != "" {
			rows.line(dashboardPaint(color, ansiBold+ansiRed, "Session error"))
			addText(errText, ansiRed)
			rows.line("")
		} else if summary := strings.TrimSpace(details.Session.Summary); summary != "" {
			rows.line(dashboardPaint(color, ansiBold+ansiGreen, "Session summary"))
			addText(summary, ansiGreen)
			rows.line("")
		}
	})
	footer := dashboardPaint(color, ansiDim, dashboardTruncate("t or Esc back · ↑/↓ PgUp/PgDn or scroll to read", width)) + "\n"
	return scroll.fitRows(rows.total, rows.window, footer, width, height, color) + "\n"
}

// renderAutonomousJob shows who is doing what, and for how long.
func renderAutonomousJob(job store.Job, activity string, width int, color bool, now time.Time) string {
	return renderAutonomousJobRow(job, activity, width, false, color, now)
}

func renderAutonomousJobRow(job store.Job, activity string, width int, selected, color bool, now time.Time) string {
	const statusWidth = 13
	const timeWidth = 7
	idWidth := min(20, max(8, width-statusWidth-4))
	prefix := "  "
	if selected {
		prefix = "› "
	}
	idText := fmt.Sprintf("%-*s", idWidth, dashboardTruncate(job.ID, idWidth))
	if selected {
		prefix = dashboardPaint(color, ansiBold+ansiCyan, prefix)
		idText = dashboardPaint(color, ansiBold+ansiCyan, idText)
	}
	line := prefix + idText + "  " +
		dashboardPaint(color, jobStatusColor(job.Status), fmt.Sprintf("%-*s", statusWidth, job.Status))
	used := 2 + idWidth + 2 + statusWidth
	if job.StartedAt != nil && width-used > timeWidth+2 {
		end := now
		if job.FinishedAt != nil {
			end = *job.FinishedAt
		}
		line += fmt.Sprintf("  %*s", timeWidth, autonomousDuration(end.Sub(*job.StartedAt)))
		used += 2 + timeWidth
	}
	var details []string
	if model := job.AssignedModel; model != "" {
		details = append(details, modelLabel(model))
	}
	if job.Verification == "passed" || job.Verification == "failed" {
		details = append(details, "tests "+job.Verification)
	}
	switch job.MergeStatus {
	case store.MergeQueued:
		details = append(details, "merge queued")
	case store.MergeMerging:
		details = append(details, "merging")
	case store.MergeResolving:
		details = append(details, "resolving conflict")
	case store.MergeMerged:
		details = append(details, "merged")
	case store.MergeConflict:
		details = append(details, "merge conflict")
	case store.MergeFailed:
		details = append(details, "merge failed")
	}
	// While it runs, what it's doing says more than what it was asked.
	if job.Status == store.JobRunning && strings.TrimSpace(activity) != "" {
		details = append(details, strings.TrimSpace(activity))
	} else if job.Status == store.JobWaitingInput && strings.TrimSpace(job.Question) != "" {
		details = append(details, "asks: "+jobViewOneLine(job.Question))
	} else {
		details = append(details, strings.TrimSpace(strings.SplitN(job.Prompt, "\n", 2)[0]))
	}
	if room := width - used - 2; room > 3 {
		line += "  " + dashboardTruncate(dashboardText(strings.Join(details, " · ")), room)
	}
	return line
}

func fitAutonomousFrame(frame string, height int) string {
	lines := strings.Split(strings.TrimSuffix(frame, "\n"), "\n")
	if len(lines) > height {
		lines = lines[:height]
	}
	for len(lines) < height {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n") + "\n"
}
