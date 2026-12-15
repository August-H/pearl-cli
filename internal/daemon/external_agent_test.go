package daemon

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/August-H/pearl-cli/agent"
)

func TestReadProviderLine(t *testing.T) {
	long := strings.Repeat("long", 40)
	reader := bufio.NewReaderSize(strings.NewReader("short\n"+long+"\n"+long), 32)
	for _, want := range []string{"short\n", long + "\n", long} {
		var wantErr error
		if want == long {
			wantErr = io.EOF
		}
		if line, err := readProviderLine(reader); string(line) != want || err != wantErr {
			t.Fatalf("got %q, %v; want %q, %v", line, err, want, wantErr)
		}
	}
}

func BenchmarkReadProviderLine(b *testing.B) {
	for _, size := range []int{1024, 1 << 20} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			line := strings.Repeat("x", size-1) + "\n"
			source := strings.NewReader(line)
			reader := bufio.NewReaderSize(source, 64<<10)
			b.ReportAllocs()
			for b.Loop() {
				source.Reset(line)
				reader.Reset(source)
				if data, err := readProviderLine(reader); err != nil || len(data) != size {
					b.Fatalf("read %d bytes: %v", len(data), err)
				}
			}
		})
	}
}

func TestExternalFilePermissionsEnforceWorkspaceOnlyReadsAndProtectedChecks(t *testing.T) {
	config := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", config)
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	skillsDir, err := agent.EnsureSkillsDirectory()
	if err != nil {
		t.Fatal(err)
	}
	skillFile := filepath.Join(skillsDir, "ship.md")
	nestedSkill := filepath.Join(skillsDir, "deploy", "SKILL.md")
	skillNonMD := filepath.Join(skillsDir, "notes.txt")
	skillProtected := filepath.Join(skillsDir, ".env.md")
	if err := os.MkdirAll(filepath.Dir(nestedSkill), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{skillFile, nestedSkill, skillNonMD, skillProtected, filepath.Join(workspace, "a.go"), filepath.Join(other, "ordinary.txt")} {
		if err := os.WriteFile(file, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	readCases := []struct {
		name      string
		path      string
		recursive bool
		allowed   bool
	}{
		{"workspace relative file", "a.go", false, true},
		{"workspace absolute file", filepath.Join(workspace, "a.go"), false, true},
		{"workspace root recursive", ".", true, true},
		{"workspace non-existent file", "sub/new.go", false, true},
		{"outside ordinary file", filepath.Join(other, "ordinary.txt"), false, false},
		{"outside parent escape", "../ordinary.txt", false, false},
		{"outside recursive search", other, true, false},
		{"pearl skill markdown", skillFile, false, true},
		{"pearl nested skill markdown", nestedSkill, false, true},
		{"pearl skill recursive denied", skillsDir, true, false},
		{"pearl skill file recursive denied", skillFile, true, false},
		{"pearl skill non-markdown denied", skillNonMD, false, false},
		{"pearl skill protected name denied", skillProtected, false, false},
		{"pearl config settings denied", filepath.Join(config, "settings.json"), false, false},
		{"workspace .git/config denied", ".git/config", false, false},
		{"workspace .claude/settings.json denied", ".claude/settings.json", false, false},
		{"workspace .mcp.json denied", ".mcp.json", false, false},
		{"workspace .env denied", ".env", false, false},
		{"workspace .env.local denied", ".env.local", false, false},
		{"workspace nested .env denied", filepath.Join("sub", ".env.prod"), false, false},
		{"empty path denied", "   ", false, false},
	}
	for _, tc := range readCases {
		t.Run("read/"+tc.name, func(t *testing.T) {
			err := agentMayRead(workspace, tc.path, tc.recursive)
			if (err == nil) != tc.allowed {
				t.Fatalf("agentMayRead(%q, recursive=%v) = %v, want allowed=%v", tc.path, tc.recursive, err, tc.allowed)
			}
		})
	}

	writeCases := []struct {
		name    string
		path    string
		allowed bool
	}{
		{"workspace relative file", "a.go", true},
		{"workspace nested new file", "sub/new.go", true},
		{"workspace root itself denied", ".", false},
		{"workspace root absolute denied", workspace, false},
		{"outside ordinary file denied", filepath.Join(other, "ordinary.txt"), false},
		{"outside parent escape denied", "../ordinary.txt", false},
		{"pearl skill write denied", skillFile, false},
		{"workspace .git hook denied", ".git/hooks/post-checkout", false},
		{"workspace .claude settings denied", ".claude/settings.json", false},
		{"workspace .mcp.json denied", ".mcp.json", false},
		{"workspace .env denied", ".env", false},
		{"workspace .env.local denied", ".env.local", false},
		{"workspace nested .env denied", filepath.Join("sub", ".env"), false},
		{"empty path denied", "", false},
	}
	for _, tc := range writeCases {
		t.Run("write/"+tc.name, func(t *testing.T) {
			err := agentMayWrite(workspace, tc.path)
			if (err == nil) != tc.allowed {
				t.Fatalf("agentMayWrite(%q) = %v, want allowed=%v", tc.path, err, tc.allowed)
			}
		})
	}

	if runtime.GOOS == "windows" {
		return
	}

	wsLinkOutside := filepath.Join(workspace, "link-out.txt")
	wsLinkInside := filepath.Join(workspace, "link-in.go")
	wsLinkSkill := filepath.Join(workspace, "link-skill.md")
	wsLinkDanglingEnv := filepath.Join(workspace, "link-env")
	wsSelfLink := filepath.Join(workspace, "self")
	outsideAliasWS := filepath.Join(other, "ws-alias")
	outsideAliasSkills := filepath.Join(other, "skills-alias")
	skillLinkOutside := filepath.Join(skillsDir, "escape.md")
	skillLinkInside := filepath.Join(skillsDir, "alias.md")
	outsideProtectedAliasDir := filepath.Join(other, ".git")
	if err := os.MkdirAll(outsideProtectedAliasDir, 0o700); err != nil {
		t.Fatal(err)
	}
	outsideProtectedAlias := filepath.Join(outsideProtectedAliasDir, "ws")

	for link, target := range map[string]string{
		wsLinkOutside:         filepath.Join(other, "ordinary.txt"),
		wsLinkInside:          filepath.Join(workspace, "a.go"),
		wsLinkSkill:           skillFile,
		wsLinkDanglingEnv:     filepath.Join(workspace, ".env.dangling"),
		wsSelfLink:            workspace,
		outsideAliasWS:        workspace,
		outsideAliasSkills:    skillsDir,
		skillLinkOutside:      filepath.Join(other, "ordinary.txt"),
		skillLinkInside:       skillFile,
		outsideProtectedAlias: workspace,
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}

	deniedLinks := []struct {
		name string
		path string
	}{
		{"workspace symlink to outside", wsLinkOutside},
		{"workspace symlink to inside", wsLinkInside},
		{"workspace symlink to skill", wsLinkSkill},
		{"workspace dangling symlink to .env", wsLinkDanglingEnv},
		{"workspace self-symlink", filepath.Join(wsSelfLink, "a.go")},
		{"outside alias to workspace", filepath.Join(outsideAliasWS, "a.go")},
		{"outside alias to skills", filepath.Join(outsideAliasSkills, "ship.md")},
		{"skill symlink to outside", skillLinkOutside},
		{"skill symlink to inside skill", skillLinkInside},
		{"outside protected alias to workspace", filepath.Join(outsideProtectedAlias, "a.go")},
	}
	for _, tc := range deniedLinks {
		t.Run("link/read/"+tc.name, func(t *testing.T) {
			if err := agentMayRead(workspace, tc.path, false); err == nil {
				t.Fatalf("agentMayRead(%q) succeeded, want error", tc.path)
			}
		})
		t.Run("link/write/"+tc.name, func(t *testing.T) {
			if err := agentMayWrite(workspace, tc.path); err == nil {
				t.Fatalf("agentMayWrite(%q) succeeded, want error", tc.path)
			}
		})
	}
}
