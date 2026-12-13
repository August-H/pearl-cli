package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/August-H/pearl-cli/agent_functions"
	"github.com/August-H/pearl-cli/internal/pearlpaths"
	"github.com/August-H/pearl-cli/internal/workspacepath"
)

const (
	readSkillTool = "read_skill"
	// maxSkillBytes caps one skill file; a skill is instructions, not data.
	maxSkillBytes          = 256 << 10
	maxSkillNameLen        = 128
	maxSkillDescriptionLen = 200
)

// Skill is a Markdown file of instructions in Pearl's skills folder. A skill
// is either skills/<name>.md or skills/<name>/SKILL.md.
type Skill struct {
	Name        string
	Description string
	Path        string
}

// SkillsDirectory returns the folder Pearl loads skills from.
func SkillsDirectory() (string, error) {
	paths, err := pearlpaths.Resolve()
	if err != nil {
		return "", err
	}
	return filepath.Join(paths.Directory, "skills"), nil
}

// EnsureSkillsDirectory creates the skills folder if needed and returns it.
func EnsureSkillsDirectory() (string, error) {
	paths, err := pearlpaths.Resolve()
	if err != nil {
		return "", err
	}
	if err := pearlpaths.Ensure(paths); err != nil {
		return "", err
	}
	directory := filepath.Join(paths.Directory, "skills")
	if err := os.Mkdir(directory, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("create skills folder: %w", err)
	}
	if err := checkSkillDirectory(directory); err != nil {
		return "", err
	}
	return directory, nil
}

func checkSkillDirectory(directory string) error {
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	if workspacepath.IsLink(info) || !info.IsDir() {
		return fmt.Errorf("expected a directory without links: %s", directory)
	}
	return nil
}

func openSkillConfig(directory string) (*os.Root, error) {
	config := filepath.Dir(directory)
	if err := checkSkillDirectory(config); err != nil {
		return nil, err
	}
	if err := checkSkillDirectory(directory); err != nil {
		return nil, err
	}
	return os.OpenRoot(config)
}

// LoadSkills lists the skills in the skills folder, sorted by name. A missing
// folder means no skills.
func LoadSkills() ([]Skill, error) {
	directory, err := SkillsDirectory()
	if err != nil {
		return nil, err
	}
	root, err := openSkillConfig(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), "skills")
	if err != nil {
		return nil, fmt.Errorf("read skills folder: %w", err)
	}
	var skills []Skill
	seen := make(map[string]bool)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		path := filepath.Join("skills", name)
		fallback := strings.TrimSuffix(name, filepath.Ext(name))
		switch {
		case entry.IsDir():
			path = skillFileInFolder(root, path)
			fallback = name
			if path == "" {
				continue
			}
		case !strings.EqualFold(filepath.Ext(name), ".md") || strings.EqualFold(name, "README.md"):
			continue
		}
		contents, err := readSkillFile(root, path)
		if err != nil {
			continue
		}
		skill, err := readSkill(filepath.Join(root.Name(), path), fallback, contents)
		if err != nil || seen[strings.ToLower(skill.Name)] {
			continue
		}
		seen[strings.ToLower(skill.Name)] = true
		skills = append(skills, skill)
	}
	sort.Slice(skills, func(i, j int) bool {
		return strings.ToLower(skills[i].Name) < strings.ToLower(skills[j].Name)
	})
	return skills, nil
}

func skillFileInFolder(root *os.Root, folder string) string {
	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(folder))
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.EqualFold(entry.Name(), "SKILL.md") {
			return filepath.Join(folder, entry.Name())
		}
	}
	return ""
}

// readSkill reads a skill's name and description from its front matter, or
// falls back to the file name and the first line of text.
func readSkill(path, fallbackName, contents string) (Skill, error) {
	skill := Skill{Name: fallbackName, Path: path}
	body := contents
	if frontMatter, rest, found := splitFrontMatter(contents); found {
		body = rest
		for _, line := range strings.Split(frontMatter, "\n") {
			key, value, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			value = strings.Trim(strings.TrimSpace(value), `"'`)
			switch strings.ToLower(strings.TrimSpace(key)) {
			case "name":
				if value != "" {
					skill.Name = value
				}
			case "description":
				skill.Description = value
			}
		}
	}
	if utf8.RuneCountInString(skill.Name) > maxSkillNameLen || strings.IndexFunc(skill.Name, unicode.IsControl) >= 0 {
		return Skill{}, errors.New("invalid skill name")
	}
	if skill.Description == "" {
		scanner := bufio.NewScanner(strings.NewReader(body))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line != "" && !strings.HasPrefix(line, "#") {
				skill.Description = line
				break
			}
		}
	}
	if runes := []rune(skill.Description); len(runes) > maxSkillDescriptionLen {
		skill.Description = string(runes[:maxSkillDescriptionLen-3]) + "..."
	}
	return skill, nil
}

func (skill Skill) Read() (string, error) {
	directory, err := SkillsDirectory()
	if err != nil {
		return "", err
	}
	name, err := filepath.Rel(directory, skill.Path)
	if err != nil || !filepath.IsLocal(name) {
		return "", errors.New("skill is outside the skills folder")
	}
	root, err := openSkillConfig(directory)
	if err != nil {
		return "", err
	}
	defer root.Close()
	return readSkillFile(root, filepath.Join("skills", name))
}

func readSkillFile(root *os.Root, path string) (string, error) {
	contents, err := agent_functions.ReadFileIn(root, path, maxSkillBytes)
	if err != nil {
		return "", err
	}
	return strings.ReplaceAll(contents, "\r\n", "\n"), nil
}

func splitFrontMatter(contents string) (frontMatter, body string, found bool) {
	if !strings.HasPrefix(contents, "---\n") {
		return "", contents, false
	}
	rest := contents[len("---\n"):]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return "", contents, false
	}
	body = rest[end+len("\n---"):]
	body = strings.TrimPrefix(strings.TrimPrefix(body, "\r"), "\n")
	return rest[:end], body, true
}

// skillsSystemPrompt tells the agent which skills exist. The agent loads a
// skill's full text with read_skill only when it is relevant.
func skillsSystemPrompt(skills []Skill) string {
	if len(skills) == 0 {
		return ""
	}
	var prompt strings.Builder
	prompt.WriteString("The user saved these skills: instructions for specific kinds of tasks. ")
	prompt.WriteString("When a skill fits the task, call " + readSkillTool + " with its name before you start, then follow it.\n")
	for _, skill := range skills {
		prompt.WriteString("- " + skill.Name)
		if skill.Description != "" {
			prompt.WriteString(": " + skill.Description)
		}
		prompt.WriteString("\n")
	}
	return strings.TrimSuffix(prompt.String(), "\n")
}

func readSkillToolDefinition() map[string]any {
	return newAgentTool(
		readSkillTool,
		"Load the full instructions of one of the user's saved skills.",
		map[string]any{
			"name": map[string]any{
				"type":        "string",
				"description": "The skill name from the list of available skills",
			},
		},
		"name",
	)
}

func runReadSkillTool(_ context.Context, call agentToolCall) agentToolResult {
	var arguments struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(call.Function.Arguments), &arguments); err != nil {
		return agentToolResult{Error: "decode arguments: " + err.Error()}
	}
	skills, err := LoadSkills()
	if err != nil {
		return agentToolResult{Error: err.Error()}
	}
	name := strings.TrimSpace(arguments.Name)
	for _, skill := range skills {
		if strings.EqualFold(skill.Name, name) {
			contents, err := skill.Read()
			if err != nil {
				return agentToolResult{Error: err.Error()}
			}
			return agentToolResult{Success: true, Result: contents}
		}
	}
	names := make([]string, 0, len(skills))
	for _, skill := range skills {
		names = append(names, skill.Name)
	}
	if len(names) == 0 {
		return agentToolResult{Error: "no skills are saved"}
	}
	return agentToolResult{Error: fmt.Sprintf("no skill named %q; available skills: %s", name, strings.Join(names, ", "))}
}
