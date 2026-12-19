package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
)

func testFolderBoard() ([]store.Job, []store.Folder) {
	folders := []store.Folder{
		{Name: "docs", WorkspaceRoot: "/work/site"},
		{Name: "elsewhere", WorkspaceRoot: "/other"},
	}
	jobs := []store.Job{
		{ID: "loose-job", Prompt: "fix it", WorkspaceRoot: "/work/site", Status: store.JobPending},
		{ID: "docs-one", Prompt: "write", WorkspaceRoot: "/work/site", Folder: "docs", Status: store.JobPending},
		{ID: "docs-two", Prompt: "edit", WorkspaceRoot: "/work/site", Folder: "docs", Status: store.JobRunning},
		{ID: "far-job", Prompt: "far", WorkspaceRoot: "/other", Status: store.JobPending},
		{ID: "orphan", Prompt: "lost", WorkspaceRoot: "/work/site", Folder: "gone", Status: store.JobPending},
	}
	return jobs, folders
}

func entryNames(entries []jobsListEntry) []string {
	names := make([]string, len(entries))
	for index, entry := range entries {
		if entry.isFolder() {
			names[index] = entry.folder.Name + "/"
		} else {
			names[index] = entry.job.ID
		}
	}
	return names
}

func TestJobsListEntriesPutFoldersFirstAndHideTheirJobs(t *testing.T) {
	jobs, folders := testFolderBoard()
	top := buildJobsListEntries(jobs, folders, "/work/site", "")
	if got := strings.Join(entryNames(top), ","); got != "docs/,loose-job,orphan" {
		t.Fatalf("top level = %s", got)
	}
	if top[0].jobCount != 2 {
		t.Fatalf("docs count = %d", top[0].jobCount)
	}
	all := buildJobsListEntries(jobs, folders, "", "")
	if got := strings.Join(entryNames(all), ","); got != "docs/,elsewhere/,loose-job,far-job,orphan" {
		t.Fatalf("all workspaces = %s", got)
	}
	inside := buildJobsListEntries(jobs, folders, "/work/site", "docs")
	if got := strings.Join(entryNames(inside), ","); got != "docs-one,docs-two" {
		t.Fatalf("inside docs = %s", got)
	}
}

func TestJobsListStateOpensFoldersAndCreatesJobsInThem(t *testing.T) {
	jobs, folders := testFolderBoard()
	state := newJobsListState(jobs, jobsListMode{
		title: "Pearl", allowActions: true, workspace: "/work/site", folders: folders,
	})
	now := time.Now()
	if result, done, _ := state.handle(' ', "", now); !done ||
		result.Preload != "job --folder "+shellEscapeArgument("docs")+" " {
		t.Fatalf("Space on a folder = %+v, %v", result, done)
	}
	if _, done, redraw := state.handle('\r', "", now); done || !redraw || state.openFolder != "docs" {
		t.Fatalf("Enter did not open the folder: %q", state.openFolder)
	}
	if result, done, _ := state.handle('\r', "", now); !done || result.JobID != "docs-one" {
		t.Fatalf("Enter on a folder job = %+v", result)
	}
	if result, done, _ := state.handle('n', "", now); !done ||
		result.Preload != "job --folder "+shellEscapeArgument("docs")+" " {
		t.Fatalf("n inside a folder = %+v", result)
	}
	state.handle(0, "next", now)
	if _, done, _ := state.handle(escapeKey, "", now); done || state.openFolder != "" || state.selected != 0 {
		t.Fatalf("Esc should return to the folder row: open=%q selected=%d", state.openFolder, state.selected)
	}
	if _, done, _ := state.handle(escapeKey, "", now); !done {
		t.Fatal("Esc at the top level should leave the list")
	}
	if result, done, _ := state.handle('f', "", now); !done || result.Preload != "folder create " {
		t.Fatalf("f = %+v", result)
	}
}

func TestJobsListStateMovesAFolderWithE(t *testing.T) {
	jobs, folders := testFolderBoard()
	var picked, moved string
	state := newJobsListState(jobs, jobsListMode{
		title: "Pearl", allowActions: true, folders: folders,
		pickDirectory: func(start string) (string, error) {
			picked = start
			return "/new/site", nil
		},
		moveFolder: func(name, directory string) (store.Folder, error) {
			moved = name + " " + directory
			return store.Folder{Name: name, WorkspaceRoot: directory}, nil
		},
	})
	now := time.Now()
	state.handle('e', "", now)
	if picked != "/work/site" || moved != "docs /new/site" {
		t.Fatalf("picker started at %q and moved %q", picked, moved)
	}
	if !strings.HasPrefix(state.notice, "Moved docs to /new/site") {
		t.Fatalf("notice = %q", state.notice)
	}
	for _, job := range state.jobs {
		want := map[string]string{"docs-one": "/new/site", "docs-two": "/work/site"}[job.ID]
		if want != "" && job.WorkspaceRoot != want {
			t.Fatalf("%s is in %q, want %q", job.ID, job.WorkspaceRoot, want)
		}
	}

	state.mode.pickDirectory = func(string) (string, error) { return "", errDirectoryPickerCancelled }
	state.handle('e', "", now)
	if state.notice != "Directory unchanged" {
		t.Fatalf("cancel notice = %q", state.notice)
	}
	state.mode.pickDirectory = func(string) (string, error) { return "", errors.New("no picker") }
	state.handle('e', "", now)
	if state.notice != "Folder failed: no picker" {
		t.Fatalf("error notice = %q", state.notice)
	}
	state.handle(0, "end", now)
	state.handle('e', "", now)
	if state.notice != "Select a folder to change its directory" {
		t.Fatalf("e on a job = %q", state.notice)
	}
}

func TestJobsListScreenShowsFolderRows(t *testing.T) {
	jobs, folders := testFolderBoard()
	state := newJobsListState(jobs, jobsListMode{
		title: "Pearl", allowActions: true, workspace: "/work/site", folders: folders,
	})
	screen := state.screen(100, 12, false).Frame
	for _, want := range []string{
		"1 folder · 2 jobs",
		"› docs/",
		"2 jobs",
		"/work/site",
		"Enter open · Space new job · e directory",
	} {
		if !strings.Contains(screen, want) {
			t.Fatalf("screen missing %q:\n%s", want, screen)
		}
	}
	state.handle('\r', "", time.Now())
	if screen := state.screen(100, 12, false).Frame; !strings.Contains(screen, "Pearl · docs") ||
		!strings.Contains(screen, "Esc back") || !strings.Contains(screen, "n new job") {
		t.Fatalf("folder screen:\n%s", screen)
	}
}

func TestJobFolderFlagCanFollowThePrompt(t *testing.T) {
	for _, args := range [][]string{
		{"write docs", "--folder", "docs"},
		{"write docs", "-f", "docs"},
		{"write docs", "--folder=docs"},
	} {
		rest, trailing := splitTrailingJobFlags(args)
		if len(rest) != 1 || trailing.folder != "docs" {
			t.Fatalf("splitTrailingJobFlags(%q) = %q, %+v", args, rest, trailing)
		}
	}
}

func TestFolderSubcommandsHandleHelpAndRejectBadFlags(t *testing.T) {
	for _, args := range [][]string{
		{"list", "--help"},
		{"list", "-h"},
		{"create", "--help"},
		{"edit", "--help"},
		{"remove", "--help"},
		{"remove", "-h"},
	} {
		stdout, stderr, code := captureUpdateOutput(t, func() int {
			return runFolderWithPicker(args, func(string) (string, error) {
				t.Fatal("picker should not run on --help")
				return "", nil
			})
		})
		if code != 0 || stderr != "" || !strings.Contains(stdout, "Usage:") {
			t.Fatalf("folder %v: code=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}

	for _, test := range []struct {
		args []string
		want string
	}{
		{args: []string{"create", "docs", "--bogus"}, want: `Unknown flag "--bogus"`},
		{args: []string{"create", "docs", "--workspace"}, want: "Missing value for --workspace"},
		{args: []string{"create", "docs", "--workspace="}, want: "Missing value for --workspace"},
		{args: []string{"remove", "--bogus"}, want: `Unknown flag "--bogus"`},
		{args: []string{"list", "extra"}, want: `Unexpected argument "extra"`},
		{args: []string{"list", "--search"}, want: "Missing value for --search"},
		{args: []string{"ls", "--search=  "}, want: "Missing value for --search"},
		{args: []string{"list", "--search", "app", "extra"}, want: `Unexpected argument "extra"`},
		{args: []string{"creat", "docs"}, want: `Did you mean "pearl folder create"?`},
		{args: []string{"edti", "docs"}, want: `Did you mean "pearl folder edit"?`},
		{args: []string{"remov", "docs"}, want: `Did you mean "pearl folder remove"?`},
	} {
		stdout, stderr, code := captureUpdateOutput(t, func() int {
			return runFolderWithPicker(test.args, func(string) (string, error) {
				t.Fatal("picker should not run on invalid args")
				return "", nil
			})
		})
		if code != 2 || stdout != "" || !strings.Contains(stderr, test.want) {
			t.Fatalf("folder %v: code=%d stdout=%q stderr=%q, want %q", test.args, code, stdout, stderr, test.want)
		}
	}
}

func TestFolderListSearchAndJSON(t *testing.T) {
	client := startTestDaemon(t, answerRunner{})
	ctx := t.Context()
	run := func(args ...string) string {
		t.Helper()
		stdout, stderr, code := captureUpdateOutput(t, func() int { return Run(args) })
		if code != 0 || stderr != "" {
			t.Fatalf("%v: code=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
		return stdout
	}
	if out := run("folder", "--json"); strings.TrimSpace(out) != "[]" {
		t.Fatalf("empty folder list = %q", out)
	}
	root := filepath.Join(t.TempDir(), "Release Notes")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	docs, err := client.createFolder(ctx, "My Docs", root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.createFolder(ctx, "Backend", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := client.submitJob(ctx, "current", "write docs", "", docs.Name); err != nil {
		t.Fatal(err)
	}
	old, err := client.submitJob(ctx, "old", "previous docs", "", docs.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.archiveJob(ctx, old.ID); err != nil {
		t.Fatal(err)
	}

	type mapping struct {
		Name          string    `json:"name"`
		WorkspaceRoot string    `json:"workspace_root"`
		CreatedAt     time.Time `json:"created_at"`
		JobCount      int       `json:"job_count"`
	}
	all := run("folder", "list", "--json")
	var folders []mapping
	if json.Unmarshal([]byte(all), &folders) != nil || len(folders) != 2 ||
		folders[0].Name != "Backend" || folders[0].JobCount != 0 || folders[1].Name != docs.Name {
		t.Fatalf("all folders = %s", all)
	}
	for _, args := range [][]string{
		{"folder", "list", "--search", "MY doc", "--json"},
		{"--json", "folders", "ls", "--search=release NOT"},
		{"folder", "--json", "--search", "docs"},
	} {
		out := run(args...)
		var rows []mapping
		if json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 1 || rows[0].Name != docs.Name ||
			rows[0].WorkspaceRoot != docs.WorkspaceRoot || !rows[0].CreatedAt.Equal(docs.CreatedAt) || rows[0].JobCount != 1 {
			t.Fatalf("%v: unexpected folder mapping %s", args, out)
		}
	}
	if out := run("folder", "list", "--json", "--search=missing-project"); strings.TrimSpace(out) != "[]" {
		t.Fatalf("no matches = %q", out)
	}
	out := run("folder", "--search", "release notes")
	if !strings.Contains(out, "My Docs") || !strings.Contains(out, "JOBS") || strings.Contains(out, "Backend") {
		t.Fatalf("filtered table = %q", out)
	}
	if out := run("folder", "ls", "--search=missing-project"); !strings.Contains(out, "No folders match") {
		t.Fatalf("no matches = %q", out)
	}
}

func TestFolderListJSONErrors(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", socketTempDir(t, "pearl-folders-"))
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"folder", "list", "--search", "--json"}, "Missing value for --search"},
		{[]string{"--json", "folder", "remove", "docs"}, "Unexpected argument"},
		{[]string{"folder", "list", "--json"}, "daemon is unavailable"},
	} {
		stdout, stderr, code := captureUpdateOutput(t, func() int { return Run(test.args) })
		var failure map[string]string
		if code != 1 || stdout != "" || json.Unmarshal([]byte(stderr), &failure) != nil ||
			!strings.Contains(failure["error"], test.want) {
			t.Fatalf("%v: code=%d stdout=%q stderr=%q", test.args, code, stdout, stderr)
		}
	}
}

func TestFolderDoubleDashStopsFlagParsingAndFindFolderSuggests(t *testing.T) {
	client := startTestDaemon(t, answerRunner{})
	workspace := t.TempDir()
	stdout, stderr, code := captureUpdateOutput(t, func() int {
		return runFolderWithPicker([]string{"create", "--workspace", workspace, "--", "docs", "--extra"}, nil)
	})
	if code != 0 || !strings.Contains(stdout, "Folder: docs --extra") {
		t.Fatalf("create with -- failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	// Passing a dash-prefixed name after -- reaches folder validation instead of unknown-flag rejection.
	stdout, stderr, code = captureUpdateOutput(t, func() int {
		return runFolderWithPicker([]string{"create", "--workspace", workspace, "--", "-dash"}, nil)
	})
	if code != 1 || stdout != "" || !strings.Contains(stderr, "hyphen") {
		t.Fatalf("create -- -dash: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if _, err := client.createFolder(context.Background(), "docs", workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := findFolder(client, "doc"); err == nil || !strings.Contains(err.Error(), `did you mean "docs"`) {
		t.Fatalf("findFolder typo err = %v, want suggestion for docs", err)
	}
	if _, err := findFolder(client, "completely-different"); err == nil || !strings.Contains(err.Error(), "pearl folder list") {
		t.Fatalf("findFolder missing err = %v, want list hint", err)
	}
	stdout, stderr, code = captureUpdateOutput(t, func() int {
		return runFolderWithPicker([]string{"remove", "--", "docs", "--extra"}, nil)
	})
	if code != 0 || !strings.Contains(stdout, "Removed folder docs --extra") {
		t.Fatalf("remove with -- failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}
