package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
	"golang.org/x/term"
)

const folderUsage = `Usage:
  pearl folder [list] [--search text] [--json]       List saved folders across all workspaces
    --search text                                    Match part of a name or path, ignoring case
    --json                                           Print full paths, creation times and job counts
  pearl folder create <name> [-d | --workspace path] Create a folder (default: this directory)
  pearl folder edit <name> [--workspace path]        Change a folder's directory (default: picker)
  pearl folder remove <name>                         Remove a folder and keep its jobs`

func runFolder(args []string) int {
	return runFolderWithPicker(args, chooseJobDirectory)
}

func runFolderWithPicker(args []string, pickDirectory func(string) (string, error)) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "--search") {
		return listFolders(args)
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Println(folderUsage)
		return 0
	case "list", "ls":
		if len(args) == 2 && isHelpArg(args[1]) {
			fmt.Println(folderUsage)
			return 0
		}
		return listFolders(args)
	case "create", "new", "edit":
		return saveFolder(args[0] == "edit", args[1:], pickDirectory)
	case "remove", "rm", "delete":
		return runRemoveFolder(args[1:])
	default:
		if suggestion := closestSuggestion(args[0], []string{"list", "create", "edit", "remove"}); suggestion != "" {
			fmt.Fprintf(os.Stderr, "Unknown folder command %q. Did you mean \"pearl folder %s\"?\n%s\n",
				args[0], suggestion, folderUsage)
		} else {
			fmt.Fprintf(os.Stderr, "Unknown folder command %q.\n%s\n", args[0], folderUsage)
		}
		return 2
	}
}

func runRemoveFolder(args []string) int {
	endOfFlags := false
	var nameParts []string
	for _, argument := range args {
		if !endOfFlags {
			switch {
			case argument == "--":
				endOfFlags = true
				continue
			case isHelpFlag(argument):
				fmt.Println(folderUsage)
				return 0
			case strings.HasPrefix(argument, "-") && argument != "-":
				fmt.Fprintf(os.Stderr, "Unknown flag %q\n%s\n", argument, folderUsage)
				return 2
			}
		}
		nameParts = append(nameParts, argument)
	}
	name := strings.TrimSpace(strings.Join(nameParts, " "))
	if name == "" {
		fmt.Fprintf(os.Stderr, "Missing folder name\n%s\n", folderUsage)
		return 2
	}
	return removeFolder(name)
}

// saveFolder creates a folder, or with edit set, moves an existing one.
func saveFolder(edit bool, args []string, pickDirectory func(string) (string, error)) int {
	chooseDirectory := false
	workspacePath := ""
	endOfFlags := false
	var nameParts []string
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if !endOfFlags {
			switch {
			case argument == "--":
				endOfFlags = true
				continue
			case isHelpFlag(argument):
				fmt.Println(folderUsage)
				return 0
			case argument == "-d" || argument == "--directory":
				chooseDirectory = true
				continue
			case argument == "--workspace":
				if index+1 >= len(args) || strings.TrimSpace(args[index+1]) == "" {
					fmt.Fprintf(os.Stderr, "Missing value for --workspace\n%s\n", folderUsage)
					return 2
				}
				index++
				workspacePath = args[index]
				continue
			case strings.HasPrefix(argument, "--workspace="):
				value := strings.TrimPrefix(argument, "--workspace=")
				if strings.TrimSpace(value) == "" {
					fmt.Fprintf(os.Stderr, "Missing value for --workspace\n%s\n", folderUsage)
					return 2
				}
				workspacePath = value
				continue
			case strings.HasPrefix(argument, "-") && argument != "-":
				fmt.Fprintf(os.Stderr, "Unknown flag %q\n%s\n", argument, folderUsage)
				return 2
			}
		}
		nameParts = append(nameParts, argument)
	}
	name := strings.TrimSpace(strings.Join(nameParts, " "))
	if name == "" {
		fmt.Fprintf(os.Stderr, "Missing folder name\n%s\n", folderUsage)
		return 2
	}
	if err := store.ValidateFolderName(name); err != nil {
		return printError("Folder", err)
	}
	if chooseDirectory && workspacePath != "" {
		return printError("Folder", errors.New("use either --directory or --workspace"))
	}
	if err := ensureDaemonRunning(); err != nil {
		return printError("Folder", err)
	}
	client, err := newDaemonClient()
	if err != nil {
		return printError("Folder", err)
	}

	start, err := os.Getwd()
	if err != nil {
		return printError("Folder", err)
	}
	if edit {
		folder, err := findFolder(client, name)
		if err != nil {
			return printError("Folder", err)
		}
		start = folder.WorkspaceRoot
		chooseDirectory = workspacePath == ""
	}
	workspace := start
	if workspacePath != "" {
		if workspace, err = explicitWorkspace(workspacePath); err != nil {
			return printError("Workspace", err)
		}
	}
	if chooseDirectory {
		workspace, err = pickDirectory(start)
		if errors.Is(err, errDirectoryPickerCancelled) {
			fmt.Fprintln(os.Stderr, "Directory selection cancelled")
			return 1
		}
		if err != nil {
			return printError("Directory", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var folder store.Folder
	if edit {
		folder, err = client.setFolderWorkspace(ctx, name, workspace)
	} else {
		folder, err = client.createFolder(ctx, name, workspace)
	}
	if err != nil {
		return printError("Folder", err)
	}
	fmt.Println("Folder:", folder.Name)
	fmt.Println("Directory:", displayJobDirectory(folder.WorkspaceRoot))
	return 0
}

func findFolder(client *daemonClient, name string) (store.Folder, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	folders, err := client.folders(ctx)
	if err != nil {
		return store.Folder{}, err
	}
	names := make([]string, 0, len(folders))
	for _, folder := range folders {
		if folder.Name == name {
			return folder, nil
		}
		names = append(names, folder.Name)
	}
	if suggestion := closestSuggestion(name, names); suggestion != "" {
		return store.Folder{}, fmt.Errorf("folder %q not found; did you mean %q? Run `pearl folder list`", name, suggestion)
	}
	if len(folders) > 0 {
		return store.Folder{}, fmt.Errorf("folder %q not found; run `pearl folder list`", name)
	}
	return store.Folder{}, fmt.Errorf("folder %q not found; create one with `pearl folder create <name>`", name)
}

func isHelpFlag(arg string) bool {
	return arg == "-h" || arg == "--help" || arg == "-help"
}

func isHelpArg(arg string) bool {
	return isHelpFlag(arg) || arg == "help"
}

// closestSuggestion returns the nearest candidate within a small edit distance,
// or "" when no candidate is close enough to be a likely typo.
func closestSuggestion(input string, candidates []string) string {
	query := strings.ToLower(strings.TrimSpace(input))
	if query == "" {
		return ""
	}
	best := ""
	bestDistance := 0
	for _, candidate := range candidates {
		target := strings.ToLower(candidate)
		if target == "" {
			continue
		}
		maxDistance := 2
		if len([]rune(target)) <= 4 {
			maxDistance = 1
		}
		distance := damerauLevenshtein(query, target)
		if distance <= maxDistance && (best == "" || distance < bestDistance) {
			best = candidate
			bestDistance = distance
		}
	}
	return best
}

func damerauLevenshtein(left, right string) int {
	a := []rune(left)
	b := []rune(right)
	rows, cols := len(a)+1, len(b)+1
	matrix := make([][]int, rows)
	for i := range matrix {
		matrix[i] = make([]int, cols)
		matrix[i][0] = i
	}
	for j := 0; j < cols; j++ {
		matrix[0][j] = j
	}
	for i := 1; i < rows; i++ {
		for j := 1; j < cols; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			best := min(matrix[i-1][j]+1, min(matrix[i][j-1]+1, matrix[i-1][j-1]+cost))
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				best = min(best, matrix[i-2][j-2]+1)
			}
			matrix[i][j] = best
		}
	}
	return matrix[len(a)][len(b)]
}

func removeFolder(name string) int {
	if err := ensureDaemonRunning(); err != nil {
		return printError("Folder", err)
	}
	client, err := newDaemonClient()
	if err != nil {
		return printError("Folder", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.deleteFolder(ctx, name); err != nil {
		return printError("Folder", err)
	}
	fmt.Println("Removed folder", name+". Its jobs are still on the job board.")
	return 0
}

func parseFolderList(args []string) (string, error) {
	if len(args) > 0 && (args[0] == "list" || args[0] == "ls") {
		args = args[1:]
	}
	if len(args) == 0 {
		return "", nil
	}
	var search string
	if args[0] == "--search" {
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			return "", errors.New("Missing value for --search")
		}
		search, args = args[1], args[2:]
	} else if value, ok := strings.CutPrefix(args[0], "--search="); ok {
		search, args = value, args[1:]
	}
	if len(args) != 0 {
		return "", fmt.Errorf("Unexpected argument %q for pearl folder list", args[0])
	}
	if search = strings.TrimSpace(search); search == "" {
		return "", errors.New("Missing value for --search")
	}
	return search, nil
}

type folderListRow struct {
	store.Folder
	JobCount int `json:"job_count"`
}

func folderListRows(ctx context.Context, client *daemonClient, search string) ([]folderListRow, error) {
	folders, err := client.folders(ctx)
	if err != nil {
		return nil, err
	}
	query := strings.ToLower(search)
	rows := make([]folderListRow, 0, len(folders))
	for _, folder := range folders {
		if query == "" || strings.Contains(strings.ToLower(folder.Name), query) ||
			strings.Contains(strings.ToLower(folder.WorkspaceRoot), query) {
			rows = append(rows, folderListRow{Folder: folder})
		}
	}
	if len(rows) == 0 {
		return rows, nil
	}
	jobs, err := client.jobs(ctx)
	if err != nil {
		return nil, err
	}
	counts := folderJobCounts(jobs)
	for i := range rows {
		rows[i].JobCount = counts[rows[i].Name]
	}
	return rows, nil
}

func listFolders(args []string) int {
	search, err := parseFolderList(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s\n%s\n", err, folderUsage)
		return 2
	}
	if err := ensureDaemonRunning(); err != nil {
		return printError("Folders", err)
	}
	client, err := newDaemonClient()
	if err != nil {
		return printError("Folders", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	folders, err := folderListRows(ctx, client, search)
	if err != nil {
		return printError("Folders", err)
	}
	if len(folders) == 0 {
		if search != "" {
			fmt.Printf("No folders match %q. Run `pearl folder list` to see all folders.\n", search)
		} else {
			fmt.Println("No folders. Create one with: pearl folder create <name>")
		}
		return 0
	}
	color := os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" &&
		term.IsTerminal(int(os.Stdout.Fd()))
	writer := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', tabwriter.StripEscape)
	fmt.Fprintln(writer, jobBoardPaint(color, ansiBold+ansiCyan, "FOLDER\tJOBS\tDIRECTORY"))
	for _, folder := range folders {
		fmt.Fprintf(writer, "%s\t%d\t%s\n", singleLineTableText(folder.Name),
			folder.JobCount, displayJobDirectory(folder.WorkspaceRoot))
	}
	_ = writer.Flush()
	return 0
}

func folderJobCounts(jobs []store.Job) map[string]int {
	counts := make(map[string]int)
	for _, job := range jobs {
		if job.Folder != "" {
			counts[job.Folder]++
		}
	}
	return counts
}

// jobsListEntry is one row of a jobs list: a folder or a job.
type jobsListEntry struct {
	folder   *store.Folder
	jobCount int
	job      *store.Job
}

func (entry jobsListEntry) isFolder() bool { return entry.folder != nil }

// buildJobsListEntries lists folders first, then jobs outside any folder.
// Inside openFolder it lists only that folder's jobs. An empty workspace shows
// every directory.
func buildJobsListEntries(
	jobs []store.Job,
	folders []store.Folder,
	workspace, openFolder string,
) []jobsListEntry {
	entries := []jobsListEntry{}
	if openFolder != "" {
		for index := range jobs {
			if jobs[index].Folder == openFolder {
				entries = append(entries, jobsListEntry{job: &jobs[index]})
			}
		}
		return entries
	}
	counts := folderJobCounts(jobs)
	known := make(map[string]bool, len(folders))
	belongs := jobsWorkspaceMatcher(workspace)
	for index := range folders {
		folder := &folders[index]
		known[folder.Name] = true
		if !belongs(folder.WorkspaceRoot) {
			continue
		}
		entries = append(entries, jobsListEntry{folder: folder, jobCount: counts[folder.Name]})
	}
	for index := range jobs {
		job := &jobs[index]
		if known[job.Folder] {
			continue
		}
		if !belongs(job.WorkspaceRoot) {
			continue
		}
		entries = append(entries, jobsListEntry{job: job})
	}
	return entries
}

func jobsListEntriesFooter(
	entries []jobsListEntry,
	selected int,
	quitLabel string,
	allowActions bool,
	openFolder string,
) string {
	var b strings.Builder
	b.Grow(96)
	b.WriteString(quitLabel)
	b.WriteString(" · ↑/↓ navigate")
	if len(entries) > 0 {
		entry := entries[min(max(0, selected), len(entries)-1)]
		if entry.isFolder() {
			b.WriteString(" · Enter open · Space new job · e directory")
		} else {
			b.WriteString(" · Enter view")
			if allowActions {
				switch jobsListAction(*entry.job) {
				case "respond":
					b.WriteString(" · Space answer")
				case "run":
					b.WriteString(" · Space run")
				case "retry":
					b.WriteString(" · Space retry")
				}
				b.WriteString(" · d archive")
			}
		}
	}
	if allowActions && openFolder != "" {
		b.WriteString(" · n new job · e directory")
	} else if allowActions {
		b.WriteString(" · f new folder")
	}
	return b.String()
}

func jobsListFolderJobCommand(folder string) string {
	return jobsListFolderJobCommandWithEscape(folder, dashboardEscapeCommandArgument)
}

// jobsListShellFolderJobCommand builds a folder job preload line safe for
// injection into the user's interactive shell.
func jobsListShellFolderJobCommand(folder string) string {
	return jobsListFolderJobCommandWithEscape(folder, shellEscapeArgument)
}

func jobsListFolderJobCommandWithEscape(folder string, escape func(string) string) string {
	return "job --folder " + escape(folder) + " "
}

// moveFolderJobs mirrors store.SetFolderWorkspace on a local copy of the board.
func moveFolderJobs(jobs []store.Job, folder store.Folder) {
	for index := range jobs {
		job := &jobs[index]
		if job.Folder == folder.Name && job.Status != store.JobRunning &&
			job.Status != store.JobWaitingInput {
			job.WorkspaceRoot = folder.WorkspaceRoot
		}
	}
}
