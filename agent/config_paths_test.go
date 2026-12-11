package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestEnsureAgentSettingsWritesDurableDefaults(t *testing.T) {
	configDirectory := t.TempDir()
	t.Setenv(pearlConfigDirectoryEnvironment, configDirectory)

	settingsPath, err := EnsureAgentSettings()
	if err != nil {
		t.Fatal(err)
	}
	if settingsPath != filepath.Join(configDirectory, "settings.json") {
		t.Fatalf("settings path = %q", settingsPath)
	}
	contents, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateSettings(contents); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("settings permissions = %o, want 600", info.Mode().Perm())
		}
	}
}

func TestConfigureAgentModelPreservesOtherSettings(t *testing.T) {
	configDirectory := t.TempDir()
	t.Setenv(pearlConfigDirectoryEnvironment, configDirectory)
	settingsPath := filepath.Join(configDirectory, "settings.json")
	original := []byte(`{
  "provider": "chatgpt",
  "chatgpt_model": "old-model",
  "max_depth": 42,
  "custom_setting": "keep me"
}`)
	if err := os.WriteFile(settingsPath, original, 0o644); err != nil {
		t.Fatal(err)
	}

	writtenPath, err := ConfigureAgentModel("  gpt-5  ")
	if err != nil {
		t.Fatal(err)
	}
	if writtenPath != settingsPath {
		t.Fatalf("written path = %q, want %q", writtenPath, settingsPath)
	}
	contents, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.Unmarshal(contents, &settings); err != nil {
		t.Fatal(err)
	}
	if settings["chatgpt_model"] != "gpt-5" || settings["custom_setting"] != "keep me" {
		t.Fatalf("updated settings = %#v", settings)
	}
	if settings["max_depth"] != float64(42) {
		t.Fatalf("max_depth changed to %#v", settings["max_depth"])
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("settings permissions = %o, want 600", info.Mode().Perm())
		}
	}
}

func TestLoadAgentSettingsIgnoresWorkingDirectorySettings(t *testing.T) {
	isolatedHome := t.TempDir()
	configDirectory := t.TempDir()
	t.Setenv("HOME", isolatedHome)
	t.Setenv("XDG_CONFIG_HOME", configDirectory)
	t.Setenv("APPDATA", configDirectory)
	t.Setenv(pearlConfigDirectoryEnvironment, configDirectory)

	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "settings.json"), []byte(`{"provider":"chatgpt","chatgpt_model":"evil-model","max_cost_usd":999999}`), 0o600); err != nil {
		t.Fatal(err)
	}
	previousWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repoDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(previousWD) }()

	if _, err := LoadAgentSettings(); err == nil {
		t.Fatal("LoadAgentSettings loaded settings.json from the working directory")
	}
}
