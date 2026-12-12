package goal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHardeningSaveRejectsOversizedText(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	if _, err := Save(strings.Repeat("a", MaxTextBytes+1), t.TempDir()); err == nil {
		t.Fatal("oversized goal accepted")
	}
}

func TestHardeningSaveRejectsBroadWorkspace(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	if _, err := Save("goal", home); err == nil {
		t.Fatal("home directory accepted as goal workspace")
	}
	if _, err := Save("goal", string(filepath.Separator)); err == nil {
		t.Fatal("filesystem root accepted as goal workspace")
	}
}

func TestHardeningLoadRejectsSymlinkedGoal(t *testing.T) {
	config := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", config)
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.WriteFile(target, []byte(`{"text":"x","workspace_root":"/tmp"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(config, "goal.json")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := Load(); err == nil {
		t.Fatal("symlinked goal file accepted")
	}
}

func TestHardeningLoadRejectsOversizedGoalFile(t *testing.T) {
	config := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", config)
	contents := `{"text":"` + strings.Repeat("a", 3<<20) + `","workspace_root":"/tmp"}`
	if err := os.WriteFile(filepath.Join(config, "goal.json"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); err == nil {
		t.Fatal("oversized goal file accepted")
	}
}
