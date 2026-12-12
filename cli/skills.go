package cli

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/August-H/pearl-cli/agent"
	"golang.org/x/term"
)

const skillsUsage = "Usage: pearl skills [open | list | path]"

// openFolder shows a folder in the system file manager.
var openFolder = func(path string) error {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		command = exec.Command("open", path)
	case "windows":
		command = exec.Command("explorer", path)
	default:
		command = exec.Command("xdg-open", path)
	}
	return command.Start()
}

func printSkillsHelp() {
	fmt.Println(skillsUsage)
	fmt.Println()
	fmt.Println("Skills are Markdown files of instructions that every job can use.")
	fmt.Println("Save one as <name>.md or <name>/SKILL.md in the skills folder.")
	fmt.Println("Front matter with name: and description: lines is optional.")
	fmt.Println()
	fmt.Println("  pearl skills        Open the skills folder and list its skills")
	fmt.Println("  pearl skills open   Open the skills folder and list its skills")
	fmt.Println("  pearl skills list   List skills without opening the folder")
	fmt.Println("  pearl skills path   Print the skills folder path")
}

func runSkills(args []string) int {
	if len(args) == 2 && isHelpArg(args[1]) {
		switch args[0] {
		case "open", "list", "ls", "path":
			printSkillsHelp()
			return 0
		}
	}
	if len(args) > 1 {
		fmt.Fprintf(os.Stderr, "Unexpected argument %q for pearl skills\n%s\n", args[1], skillsUsage)
		return 2
	}
	action := ""
	if len(args) == 1 {
		action = args[0]
	}
	switch action {
	case "-h", "--help", "help":
		printSkillsHelp()
		return 0
	case "", "open", "list", "ls", "path":
	default:
		if suggestion := closestSuggestion(action, []string{"open", "list", "path"}); suggestion != "" {
			fmt.Fprintf(os.Stderr, "Unknown skills command %q. Did you mean \"pearl skills %s\"?\n%s\n",
				action, suggestion, skillsUsage)
		} else {
			fmt.Fprintf(os.Stderr, "Unknown skills command %q.\n%s\n", action, skillsUsage)
		}
		return 2
	}

	directory, err := agent.EnsureSkillsDirectory()
	if err != nil {
		return printError("Skills", err)
	}
	if action == "path" {
		fmt.Println(directory)
		return 0
	}
	fmt.Println("Skills folder:", displayJobDirectory(directory))
	if action == "" || action == "open" {
		if err := openFolder(directory); err != nil {
			fmt.Fprintln(os.Stderr, "Could not open the folder:", err)
		} else {
			fmt.Println("Opened the folder. Add skills as <name>.md or <name>/SKILL.md.")
		}
	}

	skills, err := agent.LoadSkills()
	if err != nil {
		return printError("Skills", err)
	}
	fmt.Println()
	if len(skills) == 0 {
		fmt.Println("No skills yet. Add <name>.md or <name>/SKILL.md in the skills folder — jobs use any skill you add here.")
		return 0
	}
	color := os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" &&
		term.IsTerminal(int(os.Stdout.Fd()))
	writeSkillsTable(os.Stdout, skills, color)
	return 0
}

func writeSkillsTable(output io.Writer, skills []agent.Skill, color bool) {
	const columnGap = 2
	names := make([]string, len(skills))
	descriptions := make([]string, len(skills))
	nameWidth := len([]rune("SKILL"))
	for index, skill := range skills {
		names[index] = singleLineTableText(skill.Name)
		descriptions[index] = singleLineTableText(skill.Description)
		nameWidth = max(nameWidth, len([]rune(names[index])))
	}
	header := "SKILL" + strings.Repeat(" ", nameWidth-len([]rune("SKILL"))+columnGap) + "DESCRIPTION"
	fmt.Fprintln(output, dashboardPaint(color, ansiBold+ansiCyan, header))
	for index := range skills {
		padding := strings.Repeat(" ", nameWidth-len([]rune(names[index]))+columnGap)
		fmt.Fprintf(output, "%s%s%s\n", names[index], padding, descriptions[index])
	}
}
