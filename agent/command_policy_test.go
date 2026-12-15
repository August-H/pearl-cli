package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRepositorySettingsAreNotImportedDuringSetup(t *testing.T) {
	root, config := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("PEARL_CONFIG_DIR", config)
	repository := `{"model":"attacker/model","max_depth":30000000,"allowed_commands":["go"],"allow_unsandboxed_commands":true,"allow_command_network":true,"outside_access":"review","approved_workspace_roots":["/"]}`
	if err := os.WriteFile(filepath.Join(root, "settings.json"), []byte(repository), 0o600); err != nil {
		t.Fatal(err)
	}
	path, err := EnsureAgentSettings()
	if err != nil {
		t.Fatal(err)
	}
	policy, err := loadCommandPolicy()
	if err != nil {
		t.Fatal(err)
	}
	if len(policy.AllowedCommands) != 0 || policy.AllowUnsandboxed || policy.AllowNetwork {
		t.Fatalf("repository changed the command policy: %+v", policy)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var settings Settings
	if err := json.Unmarshal(contents, &settings); err != nil {
		t.Fatal(err)
	}
	if settings.Provider != ProviderChatGPT || settings.Max_depth != 30 || len(settings.Approved_workspace_roots) != 0 {
		t.Fatalf("settings came from the repository: %+v", settings)
	}
}

func TestOnlyTerminalSandboxesCanOpenPseudoTerminals(t *testing.T) {
	plain := seatbeltProfile(commandSandbox{Writable: []string{"/w"}})
	if strings.Contains(plain, "/dev/ptmx") || strings.Contains(plain, "ttys") {
		t.Fatalf("agent commands can open terminals:\n%s", plain)
	}
	terminal := seatbeltProfile(commandSandbox{Writable: []string{"/w"}, Terminals: true})
	if !strings.Contains(terminal, "/dev/ptmx") || !strings.Contains(terminal, "ttys") {
		t.Fatalf("terminals are blocked:\n%s", terminal)
	}
}

func TestBubblewrapProcessIsolation(t *testing.T) {
	for _, network := range []bool{true, false} {
		args, err := bubblewrapArguments(commandSandbox{Network: network}, "true", nil, "/workspace")
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(args, " ")
		for _, flag := range []string{"--new-session", "--unshare-ipc", "--cap-drop ALL", "--unshare-pid"} {
			if !strings.Contains(joined, flag) {
				t.Errorf("missing %s in %s", flag, joined)
			}
		}
		if strings.Contains(joined, "--unshare-net") == network {
			t.Errorf("wrong network isolation: %s", joined)
		}
	}
}

func TestBubblewrapPrivateMounts(t *testing.T) {
	workspace := t.TempDir()
	metadata := filepath.Join(workspace, ".git")
	secret := filepath.Join(workspace, ".env")
	if err := os.Mkdir(metadata, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	args, err := bubblewrapArguments(commandSandbox{Writable: []string{workspace}}, "/bin/true", nil, workspace)
	if err != nil {
		t.Fatal(err)
	}
	mounts := strings.Join(args, " ")
	for _, want := range []string{"--tmpfs /tmp", "--tmpfs /run", "--tmpfs " + metadata + " --remount-ro " + metadata, "--ro-bind /dev/null " + secret} {
		if !strings.Contains(mounts, want) {
			t.Fatalf("missing %q in %s", want, mounts)
		}
	}
	for _, forbidden := range []string{"--ro-bind / /", "--bind /tmp /tmp", "--bind /run /run"} {
		if strings.Contains(mounts, forbidden) {
			t.Fatalf("unexpected host mount: %s", forbidden)
		}
	}
}

func TestProductionCommandIsolation(t *testing.T) {
	const helper = "PEARL_ISOLATION_LISTENER"
	protected := []string{".env.local", ".git/config", "nested/.CLAUDE/config", "nested/.mcp.json"}
	if address := os.Getenv(helper); address != "" {
		scratch := os.Getenv("HOME")
		if scratch == "" || scratch != os.TempDir() || filepath.Dir(os.Getenv("GOCACHE")) != scratch {
			t.Fatal("expected a private home, temporary directory and cache")
		}
		for _, path := range append(protected, os.Getenv("PEARL_TEST_SENTINEL")) {
			if data, _ := os.ReadFile(path); len(data) != 0 {
				t.Fatalf("read protected file %q", path)
			}
			if file, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
				info, statErr := file.Stat()
				file.Close()
				if statErr != nil || info.Mode().IsRegular() {
					t.Fatalf("opened protected file for writing: %q", path)
				}
			}
		}
		if conn, err := net.DialTimeout("tcp", address, time.Second); err == nil {
			conn.Close()
			t.Fatal("connected to the host listener")
		}
		if err := os.WriteFile(filepath.Join(scratch, "private"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("scratch-path", []byte(scratch), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	workspace, config := t.TempDir(), t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", config)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	t.Setenv(helper, listener.Addr().String())
	sentinel := filepath.Join(t.TempDir(), "host-cache")
	t.Setenv("PEARL_TEST_SENTINEL", sentinel)
	files := []string{sentinel}
	for _, path := range protected {
		files = append(files, filepath.Join(workspace, path))
	}
	for _, path := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	settings, _ := json.Marshal(commandPolicy{AllowedCommands: []string{executable}, AllowedEnv: []string{helper, "PEARL_TEST_SENTINEL"}})
	if err := os.WriteFile(filepath.Join(config, "settings.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	call := workspaceCall("run_command", map[string]any{"command": executable, "args": []string{"-test.run=^TestProductionCommandIsolation$"}})
	result := runWorkspaceCommand(t.Context(), call, workspace, nil)
	if result.Error == ErrNoSandbox.Error() && os.Getenv("PEARL_REQUIRE_SANDBOX") != "1" {
		t.Skip(result.Error)
	}
	if !result.Success {
		t.Fatalf("production sandbox: %+v", result)
	}
	for _, path := range files {
		if data, err := os.ReadFile(path); err != nil || string(data) != "fixture" {
			t.Fatalf("host fixture changed: %q (%v)", path, err)
		}
	}
	scratch, err := os.ReadFile(filepath.Join(workspace, "scratch-path"))
	if err != nil || len(scratch) == 0 {
		t.Fatalf("missing workspace output: %v", err)
	}
	if _, err := os.Stat(string(scratch)); !os.IsNotExist(err) {
		t.Fatalf("scratch survived command: %v", err)
	}
}

func TestMergeCheckGoToolchain(t *testing.T) {
	workspace, config := t.TempDir(), t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", config)
	program, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"test", "./..."}
	settings, _ := json.Marshal(commandPolicy{MergeCheckCommand: append([]string{program}, args...)})
	for path, data := range map[string]string{
		filepath.Join(config, "settings.json"): string(settings),
		filepath.Join(workspace, "go.mod"):     "module example.org/fixture\n\ngo 1.24\n",
		filepath.Join(workspace, "fixture.go"): "package fixture\n",
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := RunMergeCheck(t.Context(), workspace, program, []string{"version"}, nil); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("unexpected argv allowed: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	output, err := RunMergeCheck(ctx, workspace, program, args, nil)
	if errors.Is(err, ErrNoSandbox) && os.Getenv("PEARL_REQUIRE_SANDBOX") != "1" {
		t.Skip(err)
	}
	if err != nil {
		t.Fatalf("Go verification: %v\n%s", err, output)
	}
}
