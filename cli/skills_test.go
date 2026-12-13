package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/August-H/pearl-cli/agent"
)

func TestSkillsCommandCreatesAndOpensTheFolder(t *testing.T) {
	configDirectory := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", configDirectory)
	var opened []string
	original := openFolder
	openFolder = func(path string) error {
		opened = append(opened, path)
		return nil
	}
	t.Cleanup(func() { openFolder = original })
	directory := filepath.Join(configDirectory, "skills")

	output, code := captureTestStdout(t, func() int { return Run([]string{"skills"}) })
	if code != 0 || len(opened) != 1 || opened[0] != directory {
		t.Fatalf("code = %d, opened = %q", code, opened)
	}
	if info, err := os.Stat(directory); err != nil || !info.IsDir() {
		t.Fatalf("skills folder was not created: %v", err)
	}
	if !strings.Contains(output, "No skills yet") {
		t.Fatalf("output = %q", output)
	}

	if err := os.WriteFile(filepath.Join(directory, "deploy.md"), []byte("Deploy with make ship.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output, code = captureTestStdout(t, func() int { return Run([]string{"skills", "list"}) })
	if code != 0 || len(opened) != 1 || !strings.Contains(output, "deploy") ||
		!strings.Contains(output, "Deploy with make ship.") {
		t.Fatalf("list code = %d, opened = %q, output = %q", code, opened, output)
	}
	output, code = captureTestStdout(t, func() int { return Run([]string{"skills", "path"}) })
	if code != 0 || strings.TrimSpace(output) != directory {
		t.Fatalf("path output = %q", output)
	}
	if code := Run([]string{"skills", "bogus"}); code != 2 {
		t.Fatalf("bad argument exit code = %d", code)
	}
}

func TestSkillsSubcommandHelpSuggestionsAndTableFormatting(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	for _, args := range [][]string{
		{"skills", "--help"},
		{"skills", "list", "--help"},
		{"skills", "ls", "-h"},
		{"skills", "path", "--help"},
		{"skills", "open", "--help"},
	} {
		stdout, stderr, code := captureUpdateOutput(t, func() int { return Run(args) })
		if code != 0 || stderr != "" || !strings.Contains(stdout, "pearl skills open") || !strings.Contains(stdout, "Usage: pearl skills [open | list | path]") {
			t.Fatalf("%v: code=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}

	stdout, stderr, code := captureUpdateOutput(t, func() int { return Run([]string{"skills", "lst"}) })
	if code != 2 || stdout != "" || !strings.Contains(stderr, `Did you mean "pearl skills list"?`) {
		t.Fatalf("skills typo: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	stdout, _, code = captureUpdateOutput(t, func() int { return Run([]string{"skills", "list"}) })
	if code != 0 || !strings.Contains(stdout, "<name>.md or <name>/SKILL.md") {
		t.Fatalf("empty skills list missing format hint: code=%d stdout=%q", code, stdout)
	}

	skills := []agent.Skill{
		{Name: "deploy\tprod", Description: "Line one\nLine two\x1b[31m"},
		{Name: "release-checklist", Description: "Verify release artifacts."},
	}
	var plain, colored bytes.Buffer
	writeSkillsTable(&plain, skills, false)
	if strings.Contains(plain.String(), "\x1b") || strings.Contains(plain.String(), "Line one\nLine two") {
		t.Fatalf("plain skills table leaked control chars: %q", plain.String())
	}
	if !strings.Contains(plain.String(), "deploy prod") || !strings.Contains(plain.String(), "Line one Line two") {
		t.Fatalf("plain skills table missing sanitized text: %q", plain.String())
	}
	writeSkillsTable(&colored, skills, true)
	if !strings.Contains(colored.String(), ansiBold+ansiCyan) {
		t.Fatalf("colored skills table missing ANSI header style: %q", colored.String())
	}
	stripped := strings.ReplaceAll(strings.ReplaceAll(colored.String(), ansiBold+ansiCyan, ""), ansiReset, "")
	if stripped != plain.String() {
		t.Fatalf("colored skills table misaligned vs plain:\ncolored(stripped)=%q\nplain=%q", stripped, plain.String())
	}
}
