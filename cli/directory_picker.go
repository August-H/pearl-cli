package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

var errDirectoryPickerCancelled = errors.New("directory selection cancelled")

type directoryPickerResult struct {
	stdout   []byte
	stderr   []byte
	exitCode int
}

type directoryPickerRunner func(name string, args ...string) (directoryPickerResult, error)

func runDirectoryPickerCommand(name string, args ...string) (directoryPickerResult, error) {
	command := exec.Command(name, args...)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	result := directoryPickerResult{
		stdout: stdout.Bytes(),
		stderr: stderr.Bytes(),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			result.exitCode = exitErr.ExitCode()
		}
	}
	return result, err
}

func chooseJobDirectory(initialDirectory string) (string, error) {
	return chooseJobDirectoryForOSEnv(
		runtime.GOOS,
		initialDirectory,
		os.Getenv,
		runDirectoryPickerCommand,
	)
}

func chooseJobDirectoryForOS(
	goos string,
	initialDirectory string,
	run directoryPickerRunner,
) (string, error) {
	return chooseJobDirectoryForOSEnv(goos, initialDirectory, os.Getenv, run)
}

func chooseJobDirectoryForOSEnv(
	goos string,
	initialDirectory string,
	getenv func(string) string,
	run directoryPickerRunner,
) (string, error) {
	initialDirectory, err := validateJobDirectory(initialDirectory)
	if err != nil {
		return "", err
	}
	if getenv == nil {
		getenv = os.Getenv
	}

	var result directoryPickerResult
	switch goos {
	case "darwin":
		if strings.TrimSpace(getenv("SSH_CONNECTION")) != "" || strings.TrimSpace(getenv("SSH_TTY")) != "" {
			return "", errors.New("directory picker is unavailable over SSH; pass --workspace <path> instead")
		}
		const script = `on run argv
set startFolder to POSIX file (item 1 of argv)
set selectedFolder to choose folder with prompt "Choose a directory for this Pearl job" default location startFolder
return POSIX path of selectedFolder
end run`
		result, err = run("osascript", "-e", script, initialDirectory)
	case "linux":
		if strings.TrimSpace(getenv("DISPLAY")) == "" && strings.TrimSpace(getenv("WAYLAND_DISPLAY")) == "" {
			return "", errors.New("directory picker requires a graphical display (DISPLAY or WAYLAND_DISPLAY is not set); pass --workspace <path> instead")
		}
		result, err = run(
			"zenity", "--file-selection", "--directory",
			"--filename", initialDirectory+string(os.PathSeparator),
			"--title", "Choose a directory for this Pearl job",
		)
		if errors.Is(err, exec.ErrNotFound) {
			result, err = run(
				"kdialog", "--getexistingdirectory", initialDirectory,
				"--title", "Choose a directory for this Pearl job",
			)
		}
		if errors.Is(err, exec.ErrNotFound) {
			return "", errors.New("directory picker requires zenity or kdialog on Linux; pass --workspace <path> instead")
		}
	case "windows":
		const script = `$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Windows.Forms
$dialog = New-Object System.Windows.Forms.FolderBrowserDialog
$dialog.Description = 'Choose a directory for this Pearl job'
$dialog.SelectedPath = $args[0]
$dialog.ShowNewFolderButton = $true
if ($dialog.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) {
    [Console]::Out.Write($dialog.SelectedPath)
    exit 0
}
exit 2`
		arguments := []string{
			"-NoProfile", "-NonInteractive", "-STA", "-Command", script, initialDirectory,
		}
		result, err = run("powershell.exe", arguments...)
		if errors.Is(err, exec.ErrNotFound) {
			result, err = run("pwsh.exe", arguments...)
		}
		if errors.Is(err, exec.ErrNotFound) {
			return "", errors.New("directory picker requires Windows PowerShell; pass --workspace <path> instead")
		}
	default:
		return "", fmt.Errorf("directory picker is not supported on %s; pass --workspace <path> instead", goos)
	}

	selected := strings.TrimSpace(string(result.stdout))
	errText := strings.TrimSpace(string(result.stderr))
	if err != nil {
		exitCode := result.exitCode
		if exitCode == 0 {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exitCode = exitErr.ExitCode()
			}
		}
		detail := errText
		if detail == "" {
			detail = selected
		}
		lowerDetail := strings.ToLower(detail)
		switch goos {
		case "darwin":
			if strings.Contains(lowerDetail, "user canceled") || strings.Contains(lowerDetail, "(-128)") {
				return "", errDirectoryPickerCancelled
			}
			if strings.Contains(lowerDetail, "no user interaction allowed") || strings.Contains(lowerDetail, "(-1713)") {
				return "", errors.New("directory picker is unavailable without a graphical session; pass --workspace <path> instead")
			}
			if detail == "" {
				return "", errDirectoryPickerCancelled
			}
		case "linux":
			if strings.Contains(lowerDetail, "cannot open display") ||
				strings.Contains(lowerDetail, "could not connect to display") ||
				strings.Contains(lowerDetail, "no display") {
				return "", errors.New("directory picker could not open a graphical display; pass --workspace <path> instead")
			}
			if selected == "" && (exitCode == 1 || errText == "") {
				return "", errDirectoryPickerCancelled
			}
		case "windows":
			if selected == "" && (exitCode == 2 || errText == "") {
				return "", errDirectoryPickerCancelled
			}
		}
		if detail == "" {
			return "", fmt.Errorf("open directory picker: %w", err)
		}
		return "", fmt.Errorf("open directory picker: %w: %s", err, detail)
	}
	if selected == "" {
		return "", errDirectoryPickerCancelled
	}
	return validateJobDirectory(selected)
}

func expandJobDirectoryHome(directory string) (string, error) {
	if directory != "~" && !strings.HasPrefix(directory, "~/") && !strings.HasPrefix(directory, `~\`) {
		return directory, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	if directory == "~" {
		return home, nil
	}
	return filepath.Join(home, directory[2:]), nil
}

func validateJobDirectory(directory string) (string, error) {
	directory = strings.TrimSpace(directory)
	if directory == "" {
		return "", errors.New("job directory cannot be empty")
	}
	var err error
	directory, err = expandJobDirectoryHome(directory)
	if err != nil {
		return "", err
	}
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return "", fmt.Errorf("resolve job directory: %w", err)
	}
	absolute = filepath.Clean(absolute)
	info, err := os.Stat(absolute)
	if err != nil {
		return "", fmt.Errorf("inspect job directory: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("job directory %q is not a directory", absolute)
	}
	return absolute, nil
}

func displayJobDirectory(directory string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return directory
	}
	relative, err := filepath.Rel(filepath.Clean(home), filepath.Clean(directory))
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return directory
	}
	if relative == "." {
		return "~"
	}
	return filepath.Join("~", relative)
}
