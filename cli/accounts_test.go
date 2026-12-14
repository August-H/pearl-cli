package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/internal/daemon"
)

// stubAccounts replaces every provider. Each reader starts out signed out.
func stubAccounts(t *testing.T) {
	t.Helper()
	claude, codex, antigravity := readClaudeUsage, readCodexUsage, readAntigravityUsage
	readClaudeUsage = func(context.Context) (daemon.Usage, error) { return daemon.Usage{}, daemon.ErrClaudeSignedOut }
	readCodexUsage = func(context.Context) (daemon.Usage, error) { return daemon.Usage{}, daemon.ErrCodexSignedOut }
	readAntigravityUsage = func(context.Context) (daemon.Usage, error) { return daemon.Usage{}, daemon.ErrAntigravitySignIn }
	t.Cleanup(func() { readClaudeUsage, readCodexUsage, readAntigravityUsage = claude, codex, antigravity })
	t.Setenv("HOME", t.TempDir())
	writeModelTestSettings(t, `{"provider":"claude","claude_model":"opus"}`)
}

func usageFor(account, plan string, used float64) func(context.Context) (daemon.Usage, error) {
	return func(context.Context) (daemon.Usage, error) {
		return daemon.Usage{Account: account, Plan: plan, Windows: []daemon.UsageWindow{{Label: "Weekly", UsedPercent: used}}}, nil
	}
}

func TestAccountsSaysSoWhenNothingIsSignedIn(t *testing.T) {
	stubAccounts(t)
	output, exitCode := captureTestStdout(t, func() int { return Run([]string{"accounts"}) })
	if exitCode != 0 || !strings.HasPrefix(output, "No accounts are signed in.") {
		t.Fatalf("exit=%d output=%q", exitCode, output)
	}
}

func TestAccountsListsEveryProviderInOrderAndMarksTheOneInUse(t *testing.T) {
	stubAccounts(t)
	readClaudeUsage = usageFor("claude@example.com", "pro", 10)
	readCodexUsage = usageFor("codex@example.com", "plus", 20)
	readAntigravityUsage = usageFor("google@example.com", "", 30)
	output, exitCode := captureTestStdout(t, func() int { return Run([]string{"accounts"}) })
	if exitCode != 0 {
		t.Fatalf("exit=%d", exitCode)
	}
	for _, want := range []string{
		"ChatGPT subscription (Plus) · codex@example.com · Codex sign-in only\n",
		"Claude subscription (Pro) · claude@example.com · in use\n",
		"Gemini subscription · google@example.com\n",
		" 80% left", " 90% left", " 70% left",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q in:\n%s", want, output)
		}
	}
	if strings.Index(output, "ChatGPT") > strings.Index(output, "Claude") || strings.Index(output, "Claude") > strings.Index(output, "Gemini") {
		t.Errorf("order changed:\n%s", output)
	}
}

func TestAccountsShowsAProblemWithOneProviderAndStillTheOthers(t *testing.T) {
	stubAccounts(t)
	readClaudeUsage = func(context.Context) (daemon.Usage, error) {
		return daemon.Usage{Account: "claude@example.com"}, errors.New("it broke")
	}
	readAntigravityUsage = usageFor("google@example.com", "", 30)
	output, exitCode := captureTestStdout(t, func() int { return Run([]string{"accounts"}) })
	if exitCode != 0 || !strings.Contains(output, "claude@example.com") || !strings.Contains(output, "Limits unavailable: it broke") ||
		!strings.Contains(output, " 70% left") {
		t.Fatalf("exit=%d output:\n%s", exitCode, output)
	}
}

func TestAccountsLabelsAPIKeys(t *testing.T) {
	stubAccounts(t)
	readClaudeUsage = func(context.Context) (daemon.Usage, error) {
		return daemon.Usage{Account: "claude@example.com"}, daemon.ErrNoPlanLimits
	}
	output, _ := captureTestStdout(t, func() int { return Run([]string{"accounts"}) })
	for _, want := range []string{"API (Claude Code) · claude@example.com", apiLimitsNote} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q in:\n%s", want, output)
		}
	}
}

// Only the login Codex holds can read limits, so each Pearl account says whether it
// has them. These tests use saved credentials the way Pearl stores them.
func writeChatGPTAccounts(t *testing.T, contents string) {
	t.Helper()
	settings := os.Getenv("PEARL_CONFIG_DIR")
	if settings == "" {
		t.Fatal("the test settings didn't set PEARL_CONFIG_DIR")
	}
	if err := os.WriteFile(filepath.Join(settings, "chatgpt.json"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

const twoChatGPTAccounts = `{"active_client_id":"a","accounts":[
	{"client_id":"a","email":"first@example.com","access_token":"t"},
	{"client_id":"b","email":"second@example.com","access_token":"t"},
	{"client_id":"c","email":"gone@example.com"}]}`

func TestAccountsMatchesChatGPTAccountsToCodexsLogin(t *testing.T) {
	stubAccounts(t)
	writeModelTestSettings(t, `{"provider":"chatgpt","chatgpt_model":"gpt-6.1-sol"}`)
	writeChatGPTAccounts(t, twoChatGPTAccounts)
	readCodexUsage = usageFor("SECOND@example.com", "pro", 40)
	output, _ := captureTestStdout(t, func() int { return Run([]string{"accounts"}) })
	for _, want := range []string{
		"ChatGPT subscription · first@example.com · in use\n  Limits unavailable: Pearl reads ChatGPT limits from Codex, which is signed in to SECOND@example.com.",
		"ChatGPT subscription (Pro) · SECOND@example.com\n",
		" 60% left",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q in:\n%s", want, output)
		}
	}
	if strings.Contains(output, "gone@example.com") {
		t.Errorf("a signed-out account was listed:\n%s", output)
	}
	if strings.Contains(output, "Codex sign-in only") {
		t.Errorf("the matching login was listed twice:\n%s", output)
	}
}

func TestAccountsExplainsWhenCodexCantReadLimits(t *testing.T) {
	stubAccounts(t)
	writeChatGPTAccounts(t, twoChatGPTAccounts)
	for _, test := range []struct {
		err  error
		want string
	}{
		{daemon.ErrCodexSignedOut, "codex login"},
		{daemon.ErrCodexNotInstalled, "npm install -g @openai/codex"},
		{daemon.ErrNoPlanLimits, "which is using an API key"},
	} {
		readCodexUsage = func(context.Context) (daemon.Usage, error) { return daemon.Usage{}, test.err }
		output, _ := captureTestStdout(t, func() int { return Run([]string{"accounts"}) })
		if !strings.Contains(output, "first@example.com") || !strings.Contains(output, test.want) {
			t.Errorf("%v: output:\n%s", test.err, output)
		}
	}
}

func TestAccountsHidesAMissingCodexWhenPearlHasNoChatGPTAccount(t *testing.T) {
	stubAccounts(t)
	readClaudeUsage = usageFor("claude@example.com", "pro", 10)
	for _, err := range []error{daemon.ErrCodexSignedOut, daemon.ErrCodexNotInstalled} {
		readCodexUsage = func(context.Context) (daemon.Usage, error) { return daemon.Usage{}, err }
		output, _ := captureTestStdout(t, func() int { return Run([]string{"accounts"}) })
		if strings.Contains(output, "ChatGPT") {
			t.Errorf("%v: output:\n%s", err, output)
		}
	}
	readCodexUsage = func(context.Context) (daemon.Usage, error) { return daemon.Usage{}, errors.New("it broke") }
	output, _ := captureTestStdout(t, func() int { return Run([]string{"accounts"}) })
	if !strings.Contains(output, "ChatGPT subscription\n  Limits unavailable: it broke") {
		t.Errorf("a failed read must still show:\n%s", output)
	}
}

func TestAccountsRejectsArgumentsAndShowsHelp(t *testing.T) {
	stubAccounts(t)
	if exitCode := runAccounts([]string{"claude"}); exitCode != 2 {
		t.Errorf("exit = %d", exitCode)
	}
	output, exitCode := captureTestStdout(t, func() int { return Run([]string{"help", "accounts"}) })
	if exitCode != 0 || !strings.Contains(output, accountsUsage) {
		t.Errorf("exit=%d output=%q", exitCode, output)
	}
	if _, known := dashboardCommandDescriptions["accounts"]; !known {
		t.Error("the dashboard rejects accounts")
	}
}

func TestPrintAccountEntryCleansWhatItShows(t *testing.T) {
	var output bytes.Buffer
	printAccountEntry(&output, accountEntry{
		title: "T", usage: daemon.Usage{Account: "a\x1b[31m@example.com"}, note: "bad\x1b[2Jnote",
	}, time.Now())
	if strings.Contains(output.String(), "\x1b") {
		t.Errorf("escape codes got through: %q", output.String())
	}
}

func TestAuthStatusChecksCodexConnection(t *testing.T) {
	t.Setenv("PEARL_CODEX_PATH", filepath.Join(t.TempDir(), "codex"))
	output, exitCode := captureTestStdout(t, func() int { return Run([]string{"auth", "status", "codex"}) })
	if exitCode != 0 || !strings.Contains(output, "Codex:") {
		t.Errorf("exit=%d output=%q", exitCode, output)
	}
}

func TestAccountsSuggestsUsageForProviderArgument(t *testing.T) {
	stubAccounts(t)
	stderr, code := captureTestStderr(t, func() int { return runAccounts([]string{"claude"}) })
	if code != 2 || !strings.Contains(stderr, `Did you mean "pearl usage claude"?`) || !strings.Contains(stderr, accountsUsage) {
		t.Fatalf("accounts claude: code=%d stderr=%q", code, stderr)
	}
	stderr, code = captureTestStderr(t, func() int { return runAccounts([]string{"claud"}) })
	if code != 2 || !strings.Contains(stderr, `Did you mean "pearl usage claude"?`) {
		t.Fatalf("accounts typo: code=%d stderr=%q", code, stderr)
	}
	stderr, code = captureTestStderr(t, func() int { return runAccounts([]string{"bogus"}) })
	if code != 2 || !strings.Contains(stderr, `Unexpected argument "bogus".`) || strings.Contains(stderr, "Did you mean") {
		t.Fatalf("accounts bogus: code=%d stderr=%q", code, stderr)
	}
}

func TestPrintAccountEntryColorStyling(t *testing.T) {
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	var colored bytes.Buffer
	printAccountEntryWithColor(&colored, accountEntry{
		title: "Claude subscription (Pro)",
		usage: daemon.Usage{
			Account: "claude@example.com",
			Windows: []daemon.UsageWindow{{Label: "Weekly", UsedPercent: 92, ResetsAt: now.Add(2 * time.Hour)}},
		},
		tags:  []string{"Codex sign-in only"},
		inUse: true,
	}, now, true)
	out := colored.String()
	for _, want := range []string{
		ansiBold + "Claude subscription (Pro)" + ansiReset,
		ansiDim + "Codex sign-in only" + ansiReset,
		ansiGreen + "in use" + ansiReset,
		ansiRed + usageBar(8, usageBarWidth) + ansiReset,
		ansiDim + "resets in 2h 0m" + ansiReset,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("colored account entry missing %q:\n%q", want, out)
		}
	}

	var noteBuf bytes.Buffer
	printAccountEntryWithColor(&noteBuf, accountEntry{
		title: "ChatGPT subscription",
		note:  limitsUnavailable + "codex signed out",
	}, now, true)
	if !strings.Contains(noteBuf.String(), ansiYellow+"  Limits unavailable: codex signed out"+ansiReset) {
		t.Errorf("unavailable note not highlighted yellow: %q", noteBuf.String())
	}

	var plain bytes.Buffer
	printAccountEntryWithColor(&plain, accountEntry{
		title: "Claude subscription (Pro)",
		usage: daemon.Usage{Account: "claude@example.com", Windows: []daemon.UsageWindow{{Label: "Weekly", UsedPercent: 92}}},
		inUse: true,
	}, now, false)
	if strings.Contains(plain.String(), "\x1b") {
		t.Fatalf("plain account entry contained ANSI codes: %q", plain.String())
	}
}
