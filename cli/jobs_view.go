package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/August-H/pearl-cli/internal/store"
	"golang.org/x/term"
)

type jobTranscriptMessage struct {
	Role       string                  `json:"role"`
	Content    string                  `json:"content"`
	Reasoning  string                  `json:"reasoning"`
	Name       string                  `json:"name"`
	ToolCallID string                  `json:"tool_call_id"`
	ToolCalls  []jobTranscriptToolCall `json:"tool_calls"`
}

type jobTranscriptToolCall struct {
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type storedToolResult struct {
	Success bool            `json:"success"`
	Result  json.RawMessage `json:"result"`
	Error   string          `json:"error"`
}

type jobFileChange struct {
	Path   string
	Action string
}

type jobViewSection struct {
	Title    string
	Summary  string
	Lines    []string
	Expanded bool
}

func parseShowAllFlag(arguments []string) (bool, []string) {
	showAll := false
	var rest []string
	for _, argument := range arguments {
		switch argument {
		case "-a", "--all":
			showAll = true
		default:
			rest = append(rest, argument)
		}
	}
	return showAll, rest
}

func runJobs(args []string) int {
	showAll, rest := parseJobsArguments(args)
	switch {
	case len(rest) == 0:
		return listJobs(showAll)
	case len(rest) == 2 && rest[0] == "view":
		return viewJob(rest[1])
	case len(rest) > 0 && rest[0] != "view":
		return printInvalidCommand("jobs " + rest[0])
	default:
		fmt.Fprintln(os.Stderr, "Usage: pearl jobs [--all] [view <job-id>]")
		return 2
	}
}

func parseJobsArguments(arguments []string) (bool, []string) {
	if len(arguments) > 0 &&
		(arguments[0] == "-a" || arguments[0] == "--all") {
		return true, arguments[1:]
	}
	return false, arguments
}

func viewJob(jobID string) int {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		fmt.Fprintln(os.Stderr, "Usage: pearl jobs view <job-id>")
		return 2
	}
	if err := ensureDaemonRunning(); err != nil {
		return printError("Jobs", err)
	}
	client, err := newDaemonClient()
	if err != nil {
		return printError("Jobs", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	details, sections, err := client.jobView(ctx, jobID)
	cancel()
	if err != nil {
		return printError("Jobs", err)
	}
	if term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) {
		if err := runJobDetailsTUI(os.Stdin, os.Stdout, details.Job, sections); err != nil {
			return printError("Jobs", err)
		}
		return 0
	}
	if err := writeJobDetails(os.Stdout, details, sections); err != nil {
		return printError("Jobs", err)
	}
	return 0
}

func viewJobInteractiveWithClient(client *daemonClient, jobID, quitLabel string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	details, sections, err := client.jobView(ctx, jobID)
	cancel()
	if err != nil {
		return err
	}
	return runJobDetailsTUIWithQuitLabel(os.Stdin, os.Stdout, details.Job, sections, quitLabel)
}

func writeJobDetails(output io.Writer, details jobDetails, sections []jobViewSection) error {
	fmt.Fprintf(output, "Job: %s\n", jobViewText(details.Job.ID))
	for _, section := range sections {
		fmt.Fprintf(output, "\n%s\n", section.Title)
		if len(section.Lines) == 0 {
			fmt.Fprintln(output, "  None recorded")
			continue
		}
		for _, line := range section.Lines {
			fmt.Fprintln(output, "  "+line)
		}
	}
	return nil
}

func buildJobViewSections(details jobDetails) ([]jobViewSection, error) {
	var transcript io.Reader
	if len(details.Transcript) > 0 {
		transcript = bytes.NewReader(details.Transcript)
	}
	return buildJobViewSectionsFrom(details, transcript)
}

func buildJobViewSectionsFrom(details jobDetails, transcript io.Reader) ([]jobViewSection, error) {
	job := details.Job
	overview := []string{
		"Status: " + job.Status,
		"Created: " + formatJobCreatedAt(job.CreatedAt),
	}
	if job.ArchivedAt != nil {
		overview = append(overview, "Archived: "+formatJobCreatedAt(*job.ArchivedAt))
	}
	if job.StartedAt != nil {
		overview = append(overview, "Started: "+formatJobCreatedAt(*job.StartedAt))
	}
	if job.FinishedAt != nil {
		overview = append(overview, "Finished: "+formatJobCreatedAt(*job.FinishedAt))
	}
	if duration := jobViewDuration(job, details.StatusEvents); duration != "" {
		overview = append(overview, "Duration: "+duration)
	}
	if job.Folder != "" {
		overview = append(overview, "Folder: "+jobViewText(job.Folder))
	}
	overview = append(overview, "Directory: "+jobViewText(displayJobDirectory(job.WorkspaceRoot)))
	overview = append(overview, "Harness: "+jobViewHarness(job))
	if job.Provider != "" {
		overview = append(overview, "Billing: "+billingLabel(job.Provider))
	}
	if job.Model != "" {
		overview = append(overview, "Model: "+modelLabel(job.Model))
	}
	overview = append(overview, "Tests: "+jobVerificationLabel(job))
	if job.VerificationCommand != "" {
		overview = append(overview, "Test command: "+job.VerificationCommand)
	}
	if job.WorktreeBranch != "" {
		overview = append(overview, "Branch: "+job.WorktreeBranch)
	}
	if job.MergeStatus != "" {
		mergeLine := job.MergeStatus
		if job.MergeCommit != "" {
			short := job.MergeCommit
			if len(short) > 8 {
				short = short[:8]
			}
			mergeLine += " (" + short + ")"
		}
		overview = append(overview, "Merge: "+mergeLine)
	}
	if job.MergeError != "" {
		overview = append(overview, "Merge error: "+jobViewOneLine(job.MergeError))
	}
	sections := []jobViewSection{{
		Title:    "Overview",
		Summary:  job.Status,
		Lines:    overview,
		Expanded: true,
	}, {
		Title:   "Prompt",
		Summary: jobViewOneLine(job.Prompt),
		Lines:   jobViewValueLines(job.Prompt),
	}}
	if job.Question != "" {
		sections = append(sections, jobViewSection{
			Title: "Waiting for input", Summary: jobViewOneLine(job.Question),
			Lines: jobViewValueLines(job.Question), Expanded: true,
		})
	}
	if job.Error != "" {
		message := formatAgentError(job.Error)
		sections = append(sections, jobViewSection{
			Title: "Error", Summary: jobViewOneLine(message), Lines: jobViewValueLines(message),
			Expanded: true,
		})
	}

	sections = append(sections, jobChangeSections(details)...)

	toolLines := make([]string, 0, len(details.ToolExecutions))
	for _, execution := range details.ToolExecutions {
		status := "failed"
		if toolExecutionSucceeded(execution.Result) {
			status = "ok"
		}
		summary := toolArgumentsSummary(execution.Arguments)
		if summary != "" {
			summary = " " + summary
		}
		toolLines = append(toolLines,
			jobViewText(execution.ToolName)+jobViewText(summary)+"  "+status)
	}
	sections = append(sections, jobViewSection{
		Title:   "Tool activity",
		Summary: jobViewCountSummary(len(details.ToolExecutions), "call", "calls"),
		Lines:   toolLines,
	})

	var transcriptLines []string
	var messageCount int
	if transcript != nil {
		var err error
		transcriptLines, messageCount, err = readJobTranscriptLines(transcript)
		if err != nil {
			return nil, fmt.Errorf("decode job transcript: %w", err)
		}
	}
	sections = append(sections, jobViewSection{
		Title: "Transcript", Summary: jobViewCountSummary(messageCount, "message", "messages"),
		Lines: transcriptLines,
	})
	if len(details.Models) > 0 {
		title := "Model used"
		if len(details.Models) > 1 {
			title = "Models used"
		}
		lines := make([]string, 0, len(details.Models))
		for _, model := range details.Models {
			lines = append(lines, jobViewText(model))
		}
		sections = append(sections, jobViewSection{
			Title: title, Summary: jobViewOneLine(strings.Join(details.Models, ", ")), Lines: lines,
		})
	}
	if messageCount == 0 && job.Result != "" {
		sections = append(sections, jobViewSection{
			Title: "Result", Summary: jobViewOneLine(job.Result), Lines: jobViewValueLines(job.Result),
		})
	}
	return sections, nil
}

// jobViewHarness names the harness for a job. Jobs without one either ran
// before harnesses existed, which means Pearl's, or use the default when they start.
func jobViewHarness(job store.Job) string {
	switch {
	case job.Harness != "":
		return harnessLabel(job.Harness)
	case job.StartedAt != nil:
		return harnessLabel(store.HarnessPearl)
	default:
		return "default"
	}
}

func readJobTranscriptLines(input io.Reader) ([]string, int, error) {
	decoder := json.NewDecoder(input)
	start, err := decoder.Token()
	if err != nil {
		return nil, 0, err
	}
	var lines []string
	count := 0
	switch start {
	case json.Delim('['):
		for decoder.More() {
			var message jobTranscriptMessage
			if err := decoder.Decode(&message); err != nil {
				return nil, 0, err
			}
			lines = appendTranscriptMessage(lines, message)
			count++
		}
		if _, err := decoder.Token(); err != nil {
			return nil, 0, err
		}
	case nil:
	default:
		return nil, 0, fmt.Errorf("expected an array of messages")
	}
	if _, err := decoder.Token(); err != io.EOF {
		if err != nil {
			return nil, 0, err
		}
		return nil, 0, fmt.Errorf("unexpected data after transcript")
	}
	for len(lines) > 0 {
		last := len(lines) - 1
		lines[last] = strings.TrimRightFunc(lines[last], unicode.IsSpace)
		if lines[last] != "" {
			break
		}
		lines = lines[:last]
	}
	return lines, count, nil
}

func appendTranscriptMessage(lines []string, message jobTranscriptMessage) []string {
	appendHeader := func(title string) {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		for line := range strings.SplitSeq(jobViewText(title), "\n") {
			lines = append(lines, line)
		}
	}
	appendSection := func(title, value string) {
		appendHeader(title)
		value = strings.TrimSpace(jobViewText(value))
		if value == "" {
			value = "None"
		}
		for line := range strings.SplitSeq(value, "\n") {
			lines = append(lines, "  "+line)
		}
	}
	role := strings.ToLower(strings.TrimSpace(message.Role))
	if role == "assistant" && strings.TrimSpace(message.Reasoning) != "" {
		appendSection("[assistant reasoning]", message.Reasoning)
	}
	if strings.TrimSpace(message.Content) != "" {
		title := "[" + role + "]"
		if role == "tool" && message.Name != "" {
			title = "[tool result: " + message.Name + "]"
		}
		content := message.Content
		if role == "tool" {
			content = readableStoredToolResult(content)
		}
		appendSection(title, content)
	}
	for _, call := range message.ToolCalls {
		summary := toolArgumentsSummary(call.Function.Arguments)
		if summary != "" {
			summary = " " + summary
		}
		appendHeader("[tool call] " + call.Function.Name + summary)
	}
	return lines
}

func jobViewValueLines(value string) []string {
	value = strings.TrimSpace(jobViewText(value))
	if value == "" {
		return nil
	}
	return strings.Split(value, "\n")
}

func jobViewOneLine(value string) string {
	return strings.Join(strings.Fields(jobViewText(value)), " ")
}

func jobViewCountSummary(count int, singular, plural string) string {
	if count == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %s", count, plural)
}

func readableStoredToolResult(value string) string {
	var result storedToolResult
	if err := json.Unmarshal([]byte(value), &result); err != nil {
		return value
	}
	if result.Error != "" {
		return "Error: " + result.Error
	}
	if len(result.Result) == 0 {
		if result.Success {
			return "OK"
		}
		return value
	}
	var text string
	if json.Unmarshal(result.Result, &text) == nil {
		return text
	}
	var formatted bytes.Buffer
	if json.Indent(&formatted, result.Result, "", "  ") == nil {
		return formatted.String()
	}
	return string(result.Result)
}

func changedFilesForJob(executions []store.ToolExecution) []jobFileChange {
	var changes []jobFileChange
	indexes := make(map[string]int)
	for _, execution := range executions {
		if (execution.ToolName != "create_file" && execution.ToolName != "write_to_file" && execution.ToolName != "apply_patch") ||
			!toolExecutionSucceeded(execution.Result) {
			continue
		}
		var arguments struct {
			RelativePath string `json:"relative_path"`
		}
		if json.Unmarshal([]byte(execution.Arguments), &arguments) != nil ||
			strings.TrimSpace(arguments.RelativePath) == "" {
			continue
		}
		if execution.ToolName == "create_file" &&
			strings.Contains(strings.ToLower(readableStoredToolResult(execution.Result)), "already") {
			continue
		}
		path := filepath.ToSlash(filepath.Clean(arguments.RelativePath))
		action := "modified"
		if execution.ToolName == "create_file" {
			action = "created"
		}
		if index, found := indexes[path]; found {
			if changes[index].Action != "created" {
				changes[index].Action = action
			}
			continue
		}
		indexes[path] = len(changes)
		changes = append(changes, jobFileChange{Path: path, Action: action})
	}
	return changes
}

func jobChangeSections(details jobDetails) []jobViewSection {
	if len(details.ChangeRuns) == 0 {
		changes := changedFilesForJob(details.ToolExecutions)
		lines := []string{"Based on tool records; shell changes may be missing."}
		for _, change := range changes {
			lines = append(lines, fmt.Sprintf("%-8s %s", change.Action, jobViewText(change.Path)))
		}
		return []jobViewSection{{Title: "Changed files", Summary: jobViewCountSummary(len(changes), "file", "files") + " · tool records", Lines: lines}}
	}
	var changeLines, diffLines []string
	paths := make(map[string]bool)
	for i, run := range details.ChangeRuns {
		heading := fmt.Sprintf("Run %d · %s", i+1, formatJobCreatedAt(run.StartedAt))
		changeLines = append(changeLines, heading)
		if run.FinishedAt == nil {
			changeLines = append(changeLines, "Changes will be captured when this run stops.")
			continue
		}
		if len(run.Report.Changes) == 0 && len(run.Report.Notes) == 0 {
			changeLines = append(changeLines, "No file changes captured.")
		}
		for _, note := range run.Report.Notes {
			changeLines = append(changeLines, jobViewText(note))
		}
		if len(run.Report.Changes) > 0 {
			if len(diffLines) > 0 {
				diffLines = append(diffLines, "")
			}
			diffLines = append(diffLines, heading)
		}
		for changeIndex, change := range run.Report.Changes {
			paths[change.Path] = true
			label := fmt.Sprintf("%-8s %s", change.Action, jobViewText(change.Path))
			changeLines = append(changeLines, label)
			if changeIndex > 0 {
				diffLines = append(diffLines, "")
			}
			diffLines = append(diffLines, label)
			if change.Diff != "" {
				diffLines = append(diffLines, jobViewValueLines(change.Diff)...)
			}
			if change.Note != "" {
				diffLines = append(diffLines, jobViewText(change.Note))
			}
		}
	}
	sections := []jobViewSection{{Title: "Changed files", Summary: jobViewCountSummary(len(paths), "file", "files"), Lines: changeLines}}
	if len(diffLines) > 0 {
		sections = append(sections, jobViewSection{Title: "Diffs", Summary: jobViewCountSummary(len(paths), "file", "files"), Lines: diffLines})
	}
	return sections
}

func toolExecutionSucceeded(value string) bool {
	var result struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}
	return json.Unmarshal([]byte(value), &result) == nil && result.Success && result.Error == ""
}

func toolArgumentsSummary(value string) string {
	var arguments struct {
		RelativePath string   `json:"relative_path"`
		Question     string   `json:"question"`
		Command      string   `json:"command"`
		Args         []string `json:"args"`
	}
	if json.Unmarshal([]byte(value), &arguments) != nil {
		return ""
	}
	if arguments.Command != "" {
		return strings.Join(append([]string{arguments.Command}, arguments.Args...), " ")
	}
	if strings.TrimSpace(arguments.RelativePath) != "" {
		return filepath.ToSlash(filepath.Clean(arguments.RelativePath))
	}
	return strings.TrimSpace(arguments.Question)
}

func jobViewDuration(job store.Job, statusEvents []store.Event) string {
	if job.StartedAt == nil {
		return ""
	}
	end := time.Now()
	if job.FinishedAt != nil {
		end = *job.FinishedAt
	}
	duration := end.Sub(*job.StartedAt) - pausedDuration(*job.StartedAt, end, statusEvents)
	if duration < 0 {
		duration = 0
	}
	return duration.Round(time.Second).String()
}

func pausedDuration(start, end time.Time, statusEvents []store.Event) time.Duration {
	var paused time.Duration
	var pauseStart time.Time
	for _, event := range statusEvents {
		if event.Type != "status" {
			continue
		}
		timestamp := event.CreatedAt.Local()
		if timestamp.Before(start) {
			continue
		}
		if pauseStart.IsZero() {
			if event.Data == store.JobWaitingInput {
				pauseStart = timestamp
			}
			continue
		}
		if event.Data != store.JobWaitingInput {
			paused += timestamp.Sub(pauseStart)
			pauseStart = time.Time{}
		}
	}
	if !pauseStart.IsZero() {
		if end.Before(pauseStart) {
			end = pauseStart
		}
		paused += end.Sub(pauseStart)
	}
	if paused < 0 {
		return 0
	}
	return paused
}

func jobViewText(value string) string {
	clean := true
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 0x80 || (c < 0x20 && c != '\n' && c != '\t') || c == 0x7f {
			clean = false
			break
		}
	}
	if clean {
		return value
	}
	return strings.Map(func(character rune) rune {
		if character == '\n' || character == '\t' {
			return character
		}
		if unicode.IsControl(character) {
			return ' '
		}
		return character
	}, value)
}
