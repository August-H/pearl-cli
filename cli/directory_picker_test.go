package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/August-H/pearl-cli/internal/store"
)

func mapGetenv(values map[string]string) func(string) string {
	return func(key string) string {
		return values[key]
	}
}

func TestChooseJobDirectoryUsesNativeMacPicker(t *testing.T) {
	initial := t.TempDir()
	selected := t.TempDir()
	called := false
	got, err := chooseJobDirectoryForOSEnv(
		"darwin",
		initial,
		mapGetenv(nil),
		func(name string, args ...string) (directoryPickerResult, error) {
			called = true
			if name != "osascript" || len(args) < 3 || args[len(args)-1] != initial {
				t.Fatalf("picker command = %q %#v", name, args)
			}
			return directoryPickerResult{stdout: []byte(selected + "\n")}, nil
		},
	)
	if err != nil || !called || got != selected {
		t.Fatalf("selected directory = %q, called=%v, err=%v", got, called, err)
	}
}

func TestChooseJobDirectoryFallsBackToKDialog(t *testing.T) {
	initial := t.TempDir()
	selected := t.TempDir()
	got, err := chooseJobDirectoryForOSEnv(
		"linux",
		initial,
		mapGetenv(map[string]string{"DISPLAY": ":0"}),
		func(name string, _ ...string) (directoryPickerResult, error) {
			if name == "zenity" {
				return directoryPickerResult{}, exec.ErrNotFound
			}
			if name != "kdialog" {
				t.Fatalf("unexpected picker %q", name)
			}
			return directoryPickerResult{stdout: []byte(selected)}, nil
		},
	)
	if err != nil || got != selected {
		t.Fatalf("selected directory = %q, err=%v", got, err)
	}
}

func TestChooseJobDirectoryUsesWindowsFolderBrowser(t *testing.T) {
	initial := t.TempDir()
	selected := t.TempDir()
	got, err := chooseJobDirectoryForOSEnv(
		"windows",
		initial,
		mapGetenv(nil),
		func(name string, args ...string) (directoryPickerResult, error) {
			if name != "powershell.exe" {
				t.Fatalf("picker executable = %q", name)
			}
			arguments := strings.Join(args, "\x00")
			if !strings.Contains(arguments, "System.Windows.Forms.FolderBrowserDialog") ||
				!strings.Contains(arguments, "\x00-STA\x00") || args[len(args)-1] != initial {
				t.Fatalf("PowerShell arguments = %#v", args)
			}
			return directoryPickerResult{stdout: []byte(selected)}, nil
		},
	)
	if err != nil || got != selected {
		t.Fatalf("selected directory = %q, err=%v", got, err)
	}
}

func TestChooseJobDirectoryFallsBackToPowerShellSeven(t *testing.T) {
	initial := t.TempDir()
	selected := t.TempDir()
	got, err := chooseJobDirectoryForOSEnv(
		"windows",
		initial,
		mapGetenv(nil),
		func(name string, _ ...string) (directoryPickerResult, error) {
			if name == "powershell.exe" {
				return directoryPickerResult{}, exec.ErrNotFound
			}
			if name != "pwsh.exe" {
				t.Fatalf("unexpected picker %q", name)
			}
			return directoryPickerResult{stdout: []byte(selected)}, nil
		},
	)
	if err != nil || got != selected {
		t.Fatalf("selected directory = %q, err=%v", got, err)
	}
}

func TestChooseJobDirectoryHandlesCancellationAndRejectsFiles(t *testing.T) {
	initial := t.TempDir()
	_, err := chooseJobDirectoryForOSEnv(
		"darwin",
		initial,
		mapGetenv(nil),
		func(string, ...string) (directoryPickerResult, error) {
			return directoryPickerResult{
				stderr:   []byte("execution error: User canceled. (-128)"),
				exitCode: 1,
			}, errors.New("exit status 1")
		},
	)
	if !errors.Is(err, errDirectoryPickerCancelled) {
		t.Fatalf("cancel error = %v", err)
	}

	file := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := validateJobDirectory(file); err == nil {
		t.Fatal("file was accepted as a job directory")
	}
}

func TestChooseJobDirectoryIgnoresNoisyStderrOnSelectionAndCancel(t *testing.T) {
	initial := t.TempDir()
	selected := t.TempDir()

	// Linux zenity prints GTK warnings to stderr even when selection succeeds.
	got, err := chooseJobDirectoryForOSEnv(
		"linux",
		initial,
		mapGetenv(map[string]string{"WAYLAND_DISPLAY": "wayland-0"}),
		func(string, ...string) (directoryPickerResult, error) {
			return directoryPickerResult{
				stdout: []byte(selected + "\n"),
				stderr: []byte("Gtk-Message: 12:00:00.000: GtkDialog mapped without a transient parent.\n"),
			}, nil
		},
	)
	if err != nil || got != selected {
		t.Fatalf("noisy GTK stderr broke valid selection: got=%q err=%v", got, err)
	}

	// Linux zenity/kdialog exit 1 with empty stdout + GTK stderr warnings is cancellation.
	_, err = chooseJobDirectoryForOSEnv(
		"linux",
		initial,
		mapGetenv(map[string]string{"DISPLAY": ":0"}),
		func(string, ...string) (directoryPickerResult, error) {
			return directoryPickerResult{
				stderr:   []byte("Gtk-Message: GtkDialog mapped without a transient parent.\n"),
				exitCode: 1,
			}, errors.New("exit status 1")
		},
	)
	if !errors.Is(err, errDirectoryPickerCancelled) {
		t.Fatalf("Linux cancel with GTK stderr = %v, want cancelled", err)
	}

	// Windows PowerShell exit 2 with empty stdout + noisy stderr is cancellation.
	_, err = chooseJobDirectoryForOSEnv(
		"windows",
		initial,
		mapGetenv(nil),
		func(string, ...string) (directoryPickerResult, error) {
			return directoryPickerResult{
				stderr:   []byte("WARNING: profile warning\n"),
				exitCode: 2,
			}, errors.New("exit status 2")
		},
	)
	if !errors.Is(err, errDirectoryPickerCancelled) {
		t.Fatalf("Windows cancel with stderr = %v, want cancelled", err)
	}

	// Non-cancel Linux error with stderr is surfaced, not swallowed as cancelled.
	_, err = chooseJobDirectoryForOSEnv(
		"linux",
		initial,
		mapGetenv(map[string]string{"DISPLAY": ":0"}),
		func(string, ...string) (directoryPickerResult, error) {
			return directoryPickerResult{
				stderr:   []byte("zenity: unexpected failure"),
				exitCode: 5,
			}, errors.New("exit status 5")
		},
	)
	if err == nil || errors.Is(err, errDirectoryPickerCancelled) || !strings.Contains(err.Error(), "unexpected failure") {
		t.Fatalf("unexpected Linux error = %v", err)
	}
}

func TestChooseJobDirectoryFailsFastInHeadlessAndSSHEnvironments(t *testing.T) {
	initial := t.TempDir()

	// Headless Linux without DISPLAY or WAYLAND_DISPLAY must not invoke picker.
	called := false
	_, err := chooseJobDirectoryForOSEnv(
		"linux",
		initial,
		mapGetenv(nil),
		func(string, ...string) (directoryPickerResult, error) {
			called = true
			return directoryPickerResult{}, nil
		},
	)
	if called || err == nil || !strings.Contains(err.Error(), "--workspace") {
		t.Fatalf("headless Linux: called=%v err=%v", called, err)
	}

	// macOS over SSH (SSH_CONNECTION or SSH_TTY) must not invoke osascript.
	for _, envKey := range []string{"SSH_CONNECTION", "SSH_TTY"} {
		called = false
		_, err = chooseJobDirectoryForOSEnv(
			"darwin",
			initial,
			mapGetenv(map[string]string{envKey: "1"}),
			func(string, ...string) (directoryPickerResult, error) {
				called = true
				return directoryPickerResult{}, nil
			},
		)
		if called || err == nil || !strings.Contains(err.Error(), "--workspace") {
			t.Fatalf("macOS %s: called=%v err=%v", envKey, called, err)
		}
	}

	// macOS osascript -1713 "No user interaction allowed" gives actionable --workspace hint.
	_, err = chooseJobDirectoryForOSEnv(
		"darwin",
		initial,
		mapGetenv(nil),
		func(string, ...string) (directoryPickerResult, error) {
			return directoryPickerResult{
				stderr:   []byte("execution error: No user interaction allowed. (-1713)"),
				exitCode: 1,
			}, errors.New("exit status 1")
		},
	)
	if err == nil || errors.Is(err, errDirectoryPickerCancelled) || !strings.Contains(err.Error(), "--workspace") {
		t.Fatalf("macOS -1713 error = %v", err)
	}

	// Linux display open failure on stderr gives actionable --workspace hint.
	_, err = chooseJobDirectoryForOSEnv(
		"linux",
		initial,
		mapGetenv(map[string]string{"DISPLAY": ":99"}),
		func(string, ...string) (directoryPickerResult, error) {
			return directoryPickerResult{
				stderr:   []byte("Gtk-WARNING **: cannot open display: :99"),
				exitCode: 1,
			}, errors.New("exit status 1")
		},
	)
	if err == nil || errors.Is(err, errDirectoryPickerCancelled) || !strings.Contains(err.Error(), "--workspace") {
		t.Fatalf("Linux cannot open display error = %v", err)
	}
}

func TestValidateJobDirectoryExpandsTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	repo := filepath.Join(home, "projects", "demo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}

	gotHome, err := validateJobDirectory("~")
	if err != nil || gotHome != filepath.Clean(home) {
		t.Fatalf("validateJobDirectory(~) = %q, %v; want %q", gotHome, err, home)
	}

	gotRepo, err := validateJobDirectory("~/projects/demo")
	if err != nil || gotRepo != filepath.Clean(repo) {
		t.Fatalf("validateJobDirectory(~/projects/demo) = %q, %v; want %q", gotRepo, err, repo)
	}

	if _, err := validateJobDirectory("~/does-not-exist"); err == nil {
		t.Fatal("missing tilde path was accepted")
	}

	file := filepath.Join(home, "plain.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := validateJobDirectory("~/plain.txt"); err == nil {
		t.Fatal("tilde file path was accepted as directory")
	}

	// ~otheruser must not be rewritten to the current user's home.
	if _, err := validateJobDirectory("~otheruser/projects/demo"); err == nil {
		t.Fatal("~otheruser path was unexpectedly accepted")
	}
}

func TestSplitTrailingJobFlagsAcceptsFlagsAfterPrompt(t *testing.T) {
	for _, test := range []struct {
		args     []string
		rest     []string
		trailing trailingJobFlags
	}{
		{[]string{"-n", "docs", "update the docs", "--directory"}, []string{"-n", "docs", "update the docs"}, trailingJobFlags{chooseDirectory: true}},
		{[]string{"update", "the", "docs", "-d"}, []string{"update", "the", "docs"}, trailingJobFlags{chooseDirectory: true}},
		{[]string{"update the docs", "--workspace", "/tmp/repo"}, []string{"update the docs"}, trailingJobFlags{workspace: "/tmp/repo"}},
		{[]string{"update the docs", "--workspace=/tmp/repo"}, []string{"update the docs"}, trailingJobFlags{workspace: "/tmp/repo"}},
		{[]string{"update the docs", "-n", "docs"}, []string{"update the docs"}, trailingJobFlags{name: "docs"}},
		{[]string{"update the docs", "--name=docs", "-d"}, []string{"update the docs"}, trailingJobFlags{name: "docs", chooseDirectory: true}},
		{[]string{"update", "the", "docs", "--directory", "-n", "fix docs"}, []string{"update", "the", "docs"}, trailingJobFlags{name: "fix docs", chooseDirectory: true}},
		{[]string{"--directory", "-n", "docs", "update the docs"}, []string{"--directory", "-n", "docs", "update the docs"}, trailingJobFlags{}},
		{[]string{"explain --directory flags"}, []string{"explain --directory flags"}, trailingJobFlags{}},
		{[]string{"explain", "-n"}, []string{"explain", "-n"}, trailingJobFlags{}},
	} {
		rest, trailing := splitTrailingJobFlags(test.args)
		if strings.Join(rest, "|") != strings.Join(test.rest, "|") || trailing != test.trailing {
			t.Fatalf("splitTrailingJobFlags(%q) = %q, %+v", test.args, rest, trailing)
		}
	}
}

func TestJobDirectoryPickerAssignsWorkspace(t *testing.T) {
	client := startTestDaemon(t, answerRunner{})
	selected := t.TempDir()
	pickerCalled := false
	output, exitCode := captureTestStdout(t, func() int {
		return createJobWithDirectoryPicker(
			[]string{"update", "the", "docs", "-n", "docs", "--directory"},
			func(initial string) (string, error) {
				pickerCalled = true
				if _, err := validateJobDirectory(initial); err != nil {
					t.Fatalf("initial directory = %q, err=%v", initial, err)
				}
				return selected, nil
			},
		)
	})
	if exitCode != 0 || !pickerCalled || !strings.Contains(output, "Directory:") {
		t.Fatalf("job exit=%d pickerCalled=%v output=%q", exitCode, pickerCalled, output)
	}
	job, err := client.job(context.Background(), "docs")
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != store.JobPending || job.WorkspaceRoot != selected {
		t.Fatalf("created job = %#v", job)
	}
}
