package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/daemon"
)

// checkClaudeSignIn is replaced in tests, which must not depend on this machine.
var checkClaudeSignIn = daemon.ClaudeSignedIn

var providerVersionTimeout = 5 * time.Second

func probeProviderVersion(path string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), providerVersionTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, path, "--version")
	command.Dir = os.TempDir()
	command.Env = agent.ProviderEnvironment()
	command.WaitDelay = time.Second
	stdout, err := command.StdoutPipe()
	if err != nil {
		return "", false
	}
	stop, err := agent.StartProcessGroup(command)
	if err != nil {
		return "", false
	}
	defer stop()
	output, readErr := io.ReadAll(io.LimitReader(stdout, 4096))
	if len(output) == 4096 {
		stop()
		_ = command.Wait()
		return "", false
	}
	waitErr := command.Wait()
	if readErr != nil || waitErr != nil || ctx.Err() != nil {
		return "", false
	}
	version := strings.TrimSpace(string(output))
	return version, version != ""
}

func printCodexStatus() int {
	path, err := daemon.FindCodex()
	if err != nil {
		fmt.Println(err)
		return 1
	}
	fmt.Println("Codex:", path)
	if version, ok := probeProviderVersion(path); ok {
		fmt.Println("Version:", version)
	}
	return 0
}

func printClaudeStatus() int {
	path, err := daemon.FindClaude()
	if err != nil {
		fmt.Println(err)
		return 1
	}
	fmt.Println("Claude Code:", path)
	if version, ok := probeProviderVersion(path); ok {
		fmt.Println("Version:", version)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if !checkClaudeSignIn(ctx) {
		fmt.Println("Signed in: no. Run \"pearl auth login claude\" to sign in.")
		return 1
	}
	fmt.Println("Signed in: yes")
	return 0
}

// claudeAuthCommand runs the installed CLI's own sign-in, in this terminal.
func claudeAuthCommand(action string) int {
	path, err := daemon.FindClaude()
	if err != nil {
		return printError("Claude Code", err)
	}
	command := exec.Command(path, "auth", action)
	command.Env = daemon.ClaudeEnvironment()
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		return printError("Claude Code", err)
	}
	forgetModelCatalogs()
	if action == "login" {
		fmt.Println("Choose a Claude model with: pearl model")
	}
	return 0
}

func printAntigravityStatus() int {
	install, err := daemon.FindAntigravity()
	if err != nil {
		fmt.Println(err)
		return 1
	}
	fmt.Println("Antigravity server:", install.Server)
	signedIn := daemon.AntigravitySignedIn()
	if signedIn {
		fmt.Println("Signed in: yes")
	} else {
		fmt.Println("Signed in: no. Run \"pearl auth login antigravity\" to sign in.")
	}
	if !signedIn {
		return 1
	}
	return 0
}

func antigravityLogin() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := daemon.AntigravityLoginInteractive(ctx, os.Stdin, os.Stdout, openAuthBrowser); err != nil {
		return printError("Antigravity", err)
	}
	forgetModelCatalogs()
	fmt.Println("Signed in to Antigravity. Choose a Google model with: pearl model")
	return 0
}

func antigravityLogout() int {
	if err := daemon.AntigravityLogout(); err != nil {
		return printError("Antigravity", err)
	}
	forgetModelCatalogs()
	fmt.Println("Signed out of Antigravity in Pearl.")
	return 0
}
