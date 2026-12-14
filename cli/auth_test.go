package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/chatgpt"
	"github.com/August-H/pearl-cli/internal/daemon"
)

func TestChatGPTProviderUsesAccountModels(t *testing.T) {
	stubAccounts(t)
	directory := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", directory)
	credentials, _ := json.Marshal(map[string]any{"active_client_id": "oaiapp_test", "accounts": []any{map[string]any{"client_id": "oaiapp_test", "email": "user@example.com", "access_token": "secret-account-token", "scopes": "resource.invoke chatgpt.tokens.use.direct", "expires_at": time.Now().Add(time.Hour)}}})
	if err := os.WriteFile(filepath.Join(directory, "chatgpt.json"), credentials, 0600); err != nil {
		t.Fatal(err)
	}
	mockModelCatalogueTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://api.openai.com/v1/models" || r.Header.Get("Authorization") != "Bearer secret-account-token" {
			t.Errorf("catalog request = %s", r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"account-model","display_name":"Account model","visibility":"list"},{"slug":"other-model","display_name":"Other model","visibility":"list"}]}`))}, nil
	})
	original := loadModelCatalogs
	loadModelCatalogs = func(ctx context.Context) []modelCatalog { return []modelCatalog{loadChatGPTCatalog(ctx)} }
	t.Cleanup(func() { loadModelCatalogs = original })
	output, code := captureTestStdout(t, func() int { return runModel([]string{"--list"}) })
	if code != 0 {
		t.Errorf("models exit=%d", code)
	}
	if !strings.Contains(output, "account-model") {
		t.Fatalf("wrong ChatGPT model list: %s", output)
	}
	if code := runModel([]string{"--set", "not-a-chatgpt-model"}); code == 0 {
		t.Error("ChatGPT accepted an unknown model")
	}
	if code := runModel([]string{"--set", "other-model"}); code != 0 {
		t.Error("could not select account model")
	}
	settings, _ := agent.LoadAgentSettings()
	if settings.Provider != "chatgpt" || settings.ChatGPTModel != "other-model" {
		t.Fatalf("settings = %+v", settings)
	}
	output, _ = captureTestStdout(t, func() int { return runAuth([]string{"status"}) })
	if strings.Contains(output, "secret-account-token") || !strings.Contains(output, "user@example.com") {
		t.Fatal("status exposed token or omitted account")
	}
}

func writeAuthTestAccounts(t *testing.T) {
	t.Helper()
	stubAccounts(t)
	original := checkClaudeSignIn
	checkClaudeSignIn = func(context.Context) bool { return false }
	t.Cleanup(func() { checkClaudeSignIn = original })
	accounts := []map[string]any{
		{"client_id": "oaiapp_first", "email": "first@example.com", "access_token": "first-token"},
		{"client_id": "oaiapp_second", "email": "second@example.com", "access_token": "second-token"},
		{"client_id": "oaiapp_third", "email": "third@example.com"},
	}
	for _, account := range accounts {
		account["scopes"] = "resource.invoke chatgpt.tokens.use.direct"
		account["expires_at"] = time.Now().Add(time.Hour)
	}
	data, err := json.Marshal(map[string]any{"active_client_id": "oaiapp_second", "accounts": accounts})
	if err != nil {
		t.Fatal(err)
	}
	writeChatGPTAccounts(t, string(data))
}

func TestAuthChecksSavedAccountsAndShowsNumberedRefreshCommands(t *testing.T) {
	writeAuthTestAccounts(t)
	var checked []string
	mockModelCatalogueTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.String() != "https://api.openai.com/v1/models" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
		}
		checked = append(checked, r.Header.Get("Authorization"))
		status := http.StatusUnauthorized
		if r.Header.Get("Authorization") == "Bearer first-token" {
			status = http.StatusOK
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"test-model","visibility":"list"}]}`))}, nil
	})
	for _, command := range []string{"accounts", "status"} {
		checked = nil
		output, code := captureTestStdout(t, func() int { return runAuth([]string{command}) })
		if code != 0 || !strings.Contains(output, "pearl auth login 2") {
			t.Fatalf("%s: code=%d output=%s", command, code, output)
		}
		if strings.Contains(output, "oaiapp_") || strings.Contains(output, "-token") || strings.Contains(output, "auth login 1") || strings.Contains(output, "--account") {
			t.Fatalf("%s: IDs, credentials, or refresh advice for a valid account: %s", command, output)
		}
		if command == "accounts" {
			if len(checked) != 2 || !strings.Contains(output, "* 2  second@example.com  refresh required") ||
				!strings.Contains(output, "  1  first@example.com  connected") ||
				!strings.Contains(output, "  3  third@example.com  signed out") || !strings.Contains(output, "auth login 3") {
				t.Fatalf("accounts: checked=%v output=%s", checked, output)
			}
		} else if len(checked) != 1 || checked[0] != "Bearer second-token" || strings.Contains(output, "first@example.com") ||
			!strings.HasPrefix(output, "\n! ChatGPT       Refresh required  #2 · second@example.com") {
			t.Fatalf("status: checked=%v output=%s", checked, output)
		}
		accounts, err := newChatGPTClient().Accounts(context.Background())
		if err != nil || !accounts[1].Active {
			t.Fatalf("checking accounts changed the active sign-in: %v", err)
		}
	}
}

func TestAuthCheckFailureDoesNotAskForRefresh(t *testing.T) {
	writeAuthTestAccounts(t)
	for _, status := range []int{0, http.StatusTooManyRequests, http.StatusInternalServerError} {
		mockModelCatalogueTransport(t, func(*http.Request) (*http.Response, error) {
			if status == 0 {
				return nil, errors.New("offline")
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(""))}, nil
		})
		output, code := captureTestStdout(t, func() int { return runAuth([]string{"status"}) })
		if code != 0 || !strings.Contains(output, "Could not check") || strings.Contains(output, "pearl auth login 2") || strings.Contains(output, "Refresh required") {
			t.Fatalf("status=%d code=%d output=%s", status, code, output)
		}
	}
}

func TestAuthResolvesNumbersAndKeepsRegistrationIDs(t *testing.T) {
	writeAuthTestAccounts(t)
	client := newChatGPTClient()
	for selector, want := range map[string]string{"1": "oaiapp_first", "2": "oaiapp_second", "3": "oaiapp_third", "oaiapp_second": "oaiapp_second"} {
		got, err := resolveAuthAccount(context.Background(), client, selector)
		if err != nil || got != want {
			t.Errorf("selector=%q got=%q err=%v", selector, got, err)
		}
	}
	for _, selector := range []string{"0", "-1", "4"} {
		if _, err := resolveAuthAccount(context.Background(), client, selector); err == nil {
			t.Errorf("accepted out-of-range account %q", selector)
		}
	}
	previous := openAuthBrowser
	opened := 0
	openAuthBrowser = func(address string) error {
		opened++
		parsed, err := url.Parse(address)
		if err != nil || parsed.Query().Get("client_id") != "oaiapp_third" {
			t.Errorf("numeric login did not reuse the signed-out registration")
		}
		// End the login attempt without exchanging credentials.
		callback, _ := url.Parse(parsed.Query().Get("redirect_uri"))
		callback.RawQuery = url.Values{"state": {parsed.Query().Get("state")}, "error": {"access_denied"}}.Encode()
		response, err := http.Get(callback.String())
		if err == nil {
			response.Body.Close()
		}
		return err
	}
	t.Cleanup(func() { openAuthBrowser = previous })
	for _, args := range [][]string{{"login", "3"}, {"login", "chatgpt", "--account", "3"}} {
		before := opened
		if code := runAuth(args); code != 1 || opened != before+1 {
			t.Fatalf("login %v: code=%d browser opened=%d times", args, code, opened-before)
		}
	}
	for _, args := range [][]string{{"login", "0"}, {"login", "-1"}, {"login", "4"}} {
		before := opened
		if code := runAuth(args); code != 1 || opened != before {
			t.Fatalf("invalid login %v: code=%d browser opened=%d times", args, code, opened-before)
		}
	}
	// Selecting by number uses the same saved ordering.
	mockModelCatalogueTransport(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"test-model","visibility":"list"}]}`))}, nil
	})
	if code := runAuth([]string{"use", "1"}); code != 0 {
		t.Fatalf("numeric use returned %d", code)
	}
	accounts, err := client.Accounts(context.Background())
	if err != nil || !accounts[0].Active {
		t.Fatalf("numeric use did not select the first account: %v", err)
	}
}

func TestAuthRecognizesSignInErrors(t *testing.T) {
	if !chatgpt.SignInRequired(chatgpt.ResponseError(401, "")) || !chatgpt.SignInRequired(chatgpt.ResponseError(403, "")) {
		t.Fatal("authentication rejection was not recognized")
	}
}

func TestAuthHelpAndInvalidArguments(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	for _, args := range [][]string{{"login"}, {"login", "other"}, {"login", "2", "--new-account"}, {"login", "2", "--account", "1"}, {"login", "2", "extra"}, {"login", "chatgpt", "--new-account", "--account", "id"}, {"status", "other"}, {"use"}, {"logout"}, {"logout", "extra"}} {
		if code := runAuth(args); code != 2 {
			t.Errorf("args %v exited %d", args, code)
		}
	}
	output, _ := captureTestStdout(t, func() int { return Run([]string{"auth", "--help"}) })
	if !strings.Contains(output, "Continue with ChatGPT") || !strings.Contains(output, "auth login <number> [--no-browser]") || !strings.Contains(output, "auth status [chatgpt | codex | claude | antigravity]") {
		t.Error("missing account sign-in help")
	}
	for _, removed := range []string{"codex", "claude", "antigravity"} {
		if code := Run([]string{removed}); code != 2 {
			t.Errorf("removed top-level command %q exited %d, want 2", removed, code)
		}
	}
}

func TestAuthUnifiedToolStatusAndLogout(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())

	// Codex status via auth status codex.
	t.Setenv("PEARL_CODEX_PATH", filepath.Join(t.TempDir(), "codex"))
	output, code := captureTestStdout(t, func() int { return Run([]string{"auth", "status", "codex"}) })
	if code != 0 || !strings.Contains(output, "Codex:") {
		t.Fatalf("auth status codex: code=%d output=%q", code, output)
	}

	// Claude status via auth status claude.
	claudeBin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(claudeBin, []byte("#!/bin/sh\necho '1.0.0'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PEARL_CLAUDE_PATH", claudeBin)
	originalCheck := checkClaudeSignIn
	checkClaudeSignIn = func(context.Context) bool { return true }
	t.Cleanup(func() { checkClaudeSignIn = originalCheck })
	output, code = captureTestStdout(t, func() int { return Run([]string{"auth", "status", "claude"}) })
	if code != 0 || !strings.Contains(output, "Claude Code: "+claudeBin) || !strings.Contains(output, "Signed in: yes") {
		t.Fatalf("auth status claude: code=%d output=%q", code, output)
	}

	// Antigravity status and logout via auth.
	agDir := t.TempDir()
	agServer := filepath.Join(agDir, "agy_acp_server")
	harnessName := "localharness_external"
	if runtime.GOOS == "windows" {
		harnessName += ".exe"
	}
	agHarness := filepath.Join(agDir, harnessName)
	for _, p := range []string{agServer, agHarness} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	agHome := t.TempDir()
	t.Setenv("PEARL_ANTIGRAVITY_PATH", agServer)
	t.Setenv("PEARL_ANTIGRAVITY_HOME", agHome)
	output, code = captureTestStdout(t, func() int { return Run([]string{"auth", "status", "antigravity"}) })
	if code != 1 || !strings.Contains(output, "Antigravity server: "+agServer) || !strings.Contains(output, "pearl auth login antigravity") {
		t.Fatalf("auth status antigravity (signed out): code=%d output=%q", code, output)
	}
	output, code = captureTestStdout(t, func() int { return Run([]string{"auth", "logout", "antigravity"}) })
	if code != 0 || !strings.Contains(output, "Signed out of Antigravity") {
		t.Fatalf("auth logout antigravity: code=%d output=%q", code, output)
	}

	// Explicit chatgpt logout via auth logout chatgpt.
	output, code = captureTestStdout(t, func() int { return Run([]string{"auth", "logout", "chatgpt"}) })
	if code != 0 || !strings.Contains(output, "Signed out of the selected ChatGPT account") {
		t.Fatalf("auth logout chatgpt: code=%d output=%q", code, output)
	}
}

func TestAuthProviderAliasesAndFlexibleFlags(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())

	// Gemini alias for Antigravity status and logout (case-insensitive).
	agDir := t.TempDir()
	agServer := filepath.Join(agDir, "agy_acp_server")
	harnessName := "localharness_external"
	if runtime.GOOS == "windows" {
		harnessName += ".exe"
	}
	agHarness := filepath.Join(agDir, harnessName)
	for _, p := range []string{agServer, agHarness} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PEARL_ANTIGRAVITY_PATH", agServer)
	t.Setenv("PEARL_ANTIGRAVITY_HOME", t.TempDir())

	output, code := captureTestStdout(t, func() int { return Run([]string{"auth", "status", "Gemini"}) })
	if code != 1 || !strings.Contains(output, "Antigravity server: "+agServer) {
		t.Fatalf("auth status Gemini: code=%d output=%q", code, output)
	}
	output, code = captureTestStdout(t, func() int { return Run([]string{"auth", "logout", "gemini"}) })
	if code != 0 || !strings.Contains(output, "Signed out of Antigravity") {
		t.Fatalf("auth logout gemini: code=%d output=%q", code, output)
	}

	// Anthropic alias for Claude status.
	claudeBin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(claudeBin, []byte("#!/bin/sh\necho '1.0.0'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PEARL_CLAUDE_PATH", claudeBin)
	originalCheck := checkClaudeSignIn
	checkClaudeSignIn = func(context.Context) bool { return true }
	t.Cleanup(func() { checkClaudeSignIn = originalCheck })
	output, code = captureTestStdout(t, func() int { return Run([]string{"auth", "status", "Anthropic"}) })
	if code != 0 || !strings.Contains(output, "Claude Code: "+claudeBin) {
		t.Fatalf("auth status Anthropic: code=%d output=%q", code, output)
	}

	// OpenAI alias for ChatGPT logout and flexible --account flag ordering on login.
	output, code = captureTestStdout(t, func() int { return Run([]string{"auth", "logout", "openai"}) })
	if code != 0 || !strings.Contains(output, "Signed out of the selected ChatGPT account") {
		t.Fatalf("auth logout openai: code=%d output=%q", code, output)
	}

	writeAuthTestAccounts(t)
	previous := openAuthBrowser
	opened := 0
	openAuthBrowser = func(address string) error {
		opened++
		parsed, err := url.Parse(address)
		if err != nil || parsed.Query().Get("client_id") != "oaiapp_third" {
			t.Errorf("login did not select account 3: %s", address)
		}
		callback, _ := url.Parse(parsed.Query().Get("redirect_uri"))
		callback.RawQuery = url.Values{"state": {parsed.Query().Get("state")}, "error": {"access_denied"}}.Encode()
		response, err := http.Get(callback.String())
		if err == nil {
			response.Body.Close()
		}
		return err
	}
	t.Cleanup(func() { openAuthBrowser = previous })

	for _, args := range [][]string{
		{"login", "--account", "3", "chatgpt"},
		{"login", "--account=3", "openai"},
	} {
		before := opened
		if code := runAuth(args); code != 1 || opened != before+1 {
			t.Fatalf("login %v: code=%d opened=%d", args, code, opened-before)
		}
	}
}

func TestAuthActionableErrorsAndSuggestions(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"stauts"}, []string{`Unknown auth command "stauts"`, `Did you mean "status"?`, `pearl auth --help`}},
		{[]string{"logn"}, []string{`Unknown auth command "logn"`, `Did you mean "login"?`}},
		{[]string{"login"}, []string{"Missing provider", "pearl auth --help"}},
		{[]string{"login", "chatgtp"}, []string{`Unknown provider "chatgtp"`, `Did you mean "chatgpt"?`}},
		{[]string{"login", "codex"}, []string{`Unknown provider "codex"`, `Did you mean "chatgpt"?`, "codex login"}},
		{[]string{"login", "claude", "--no-browser"}, []string{"--no-browser is only supported for ChatGPT login"}},
		{[]string{"login", "gemini", "--account", "1"}, []string{"--account is only supported for ChatGPT login"}},
		{[]string{"login", "chatgpt", "--bogus"}, []string{`Unknown flag "--bogus"`}},
		{[]string{"login", "chatgpt", "--account"}, []string{"Flag --account requires"}},
		{[]string{"status", "claud"}, []string{`Unknown provider "claud"`, `Did you mean "claude"?`}},
		{[]string{"use"}, []string{"Missing account selector"}},
		{[]string{"accounts", "extra"}, []string{`Unexpected argument "extra"`}},
		{[]string{"logout"}, []string{"Missing provider", "chatgpt", "pearl auth --help"}},
		{[]string{"logout", "gemni"}, []string{`Unknown provider "gemni"`, `Did you mean "gemini"?`}},
	}
	for _, tc := range cases {
		stderr, code := captureTestStderr(t, func() int { return runAuth(tc.args) })
		if code != 2 {
			t.Errorf("runAuth(%v) exit=%d, want 2 (stderr=%q)", tc.args, code, stderr)
		}
		if strings.Contains(stderr, "Continue with ChatGPT") {
			t.Errorf("runAuth(%v) dumped full usage instead of concise error: %q", tc.args, stderr)
		}
		for _, want := range tc.want {
			if !strings.Contains(stderr, want) {
				t.Errorf("runAuth(%v) stderr=%q missing %q", tc.args, stderr, want)
			}
		}
	}

	output, code := captureTestStdout(t, func() int { return runAuth([]string{"login", "--help"}) })
	if code != 0 || !strings.Contains(output, "Continue with ChatGPT") {
		t.Fatalf("auth login --help: code=%d output=%q", code, output)
	}
}

func TestAuthLogoutRequiresExplicitProvider(t *testing.T) {
	writeAuthTestAccounts(t)

	activeConnected := func(t *testing.T) bool {
		t.Helper()
		accounts, err := newChatGPTClient().Accounts(context.Background())
		if err != nil {
			t.Fatalf("chatgpt accounts: %v", err)
		}
		for _, account := range accounts {
			if account.Active {
				return account.Connected
			}
		}
		return false
	}

	stderr, code := captureTestStderr(t, func() int { return Run([]string{"auth", "logout"}) })
	if code != 2 || !strings.Contains(stderr, "Missing provider") {
		t.Fatalf("bare auth logout: code=%d stderr=%q", code, stderr)
	}

	// Ensure bare "auth logout" did not sign out the active ChatGPT account.
	if !activeConnected(t) {
		t.Fatal("bare auth logout signed out ChatGPT, want no side effects")
	}

	// Explicit "auth logout chatgpt" signs out the selected ChatGPT account.
	stdout, code := captureTestStdout(t, func() int { return Run([]string{"auth", "logout", "chatgpt"}) })
	if code != 0 || !strings.Contains(stdout, "Signed out of the selected ChatGPT account") {
		t.Fatalf("auth logout chatgpt: code=%d stdout=%q", code, stdout)
	}
	if activeConnected(t) {
		t.Fatal("auth logout chatgpt did not sign out ChatGPT")
	}
}

func TestActivateChatGPTHandlesEmptyModelList(t *testing.T) {
	writeAuthTestAccounts(t)
	mockModelCatalogueTransport(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"models":[]}`))}, nil
	})
	err := activateChatGPT(context.Background(), newChatGPTClient())
	if err == nil || !strings.Contains(err.Error(), "no available models") {
		t.Fatalf("activateChatGPT(empty) err=%v, want actionable error", err)
	}
}

func TestAuthStatusShowsSignInAndSavedAccountActions(t *testing.T) {
	stubAccounts(t)

	output, code := captureTestStdout(t, func() int { return runAuth([]string{"status"}) })
	want := "\n○ ChatGPT       Signed out  pearl auth login chatgpt\n\n" +
		"○ Claude Code   Signed out  pearl auth login claude\n\n" +
		"○ Antigravity   Signed out  pearl auth login antigravity\n\n"
	if code != 0 || !strings.HasPrefix(output, want) {
		t.Fatalf("disconnected status: code=%d output=%q", code, output)
	}
	if strings.Contains(output, "Manage usage:") {
		t.Fatalf("disconnected status should omit ChatGPT Manage usage URL:\n%s", output)
	}

	// Saved ChatGPT accounts exist, none active: guide user to auth accounts / use.
	writeChatGPTAccounts(t, `{"active_client_id":"","accounts":[{"client_id":"a","email":"a@example.com"},{"client_id":"b","email":"b@example.com"}]}`)
	output, code = captureTestStdout(t, func() int { return runAuth([]string{"status"}) })
	if code != 0 || !strings.Contains(output, "None selected  2 saved accounts") ||
		!strings.Contains(output, "pearl auth accounts") || !strings.Contains(output, "pearl auth use <number>") {
		t.Fatalf("saved-inactive status: code=%d output=%q", code, output)
	}
	if strings.Contains(output, "Manage usage:") {
		t.Fatalf("inactive status should omit ChatGPT Manage usage URL:\n%s", output)
	}

	// Single saved account uses singular phrasing.
	writeChatGPTAccounts(t, `{"active_client_id":"","accounts":[{"client_id":"a","email":"a@example.com"}]}`)
	output, code = captureTestStdout(t, func() int { return runAuth([]string{"status"}) })
	if code != 0 || !strings.Contains(output, "None selected  1 saved account\n") {
		t.Fatalf("single saved-inactive status: code=%d output=%q", code, output)
	}

	writeChatGPTAccounts(t, `{"active_client_id":"a","accounts":[{"client_id":"a","email":"a@example.com"}]}`)
	output, code = captureTestStdout(t, func() int { return runAuth([]string{"status"}) })
	if code != 0 || !strings.Contains(output, "Signed out  #1 · a@example.com\n  pearl auth login 1") || strings.Contains(output, chatgpt.UsageURL) {
		t.Fatalf("signed-out account should show numbered login:\n%s", output)
	}
}

func TestAuthStatusShowsOnlyMatchingLimitsInProviderOrder(t *testing.T) {
	writeAuthTestAccounts(t)
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("COLUMNS", "80")
	mockModelCatalogueTransport(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"test-model","visibility":"list"}]}`))}, nil
	})
	readCodexUsage = usageFor("SECOND@example.com", "plus", 25)
	readClaudeUsage = usageFor("claude@example.com", "pro", 50)
	readAntigravityUsage = func(context.Context) (daemon.Usage, error) {
		return daemon.Usage{Account: "google@example.com", Windows: []daemon.UsageWindow{
			{Label: "Gemini · 5-hour", UsedPercent: 75, ResetsAt: time.Now().Add(5 * time.Hour)},
			{Label: "Gemini · Weekly", Unreported: true},
			{Label: "Claude & GPT (shared) · Weekly", UsedPercent: 10},
		}}, nil
	}
	output, code := captureTestStdout(t, func() int { return runAuth([]string{"status"}) })
	if code != 0 || strings.Contains(output, chatgpt.UsageURL) || strings.Contains(output, "\x1b") {
		t.Fatalf("status: exit=%d output=%q", code, output)
	}
	rest := output
	for _, want := range []string{
		"● ChatGPT       Signed in  #2 · second@example.com", usageBar(75, usageBarWidth), "75% left",
		"\n\n● Claude Code   Signed in  claude@example.com", usageBar(50, usageBarWidth), "50% left",
		"\n\n● Antigravity   Signed in  google@example.com", "Gemini · 5-hour", "25% left", "resets in",
		"Gemini · Weekly", "Not reported", "Claude & GPT (shared) · Weekly", "90% left", "Model    ", "Billing  Claude subscription",
	} {
		var found bool
		_, rest, found = strings.Cut(rest, want)
		if !found {
			t.Fatalf("missing or out of order %q:\n%s", want, output)
		}
	}
	for _, line := range strings.Split(output, "\n") {
		if len([]rune(line)) > 80 || strings.Contains(line, "Not reported") && strings.Contains(line, "%") {
			t.Errorf("unexpected usage line: %q", line)
		}
	}
	readCodexUsage = usageFor("different@example.com", "plus", 96)
	output, code = captureTestStdout(t, func() int { return runAuth([]string{"status"}) })
	if code != 0 || strings.Contains(output, " 4% left") || !strings.Contains(output, "Limits unavailable:") || !strings.Contains(output, "50% left") {
		t.Fatalf("mismatched Codex login:\n%s", output)
	}
}

func TestAuthStatusSeparatesUsageErrorsFromSignInFailures(t *testing.T) {
	stubAccounts(t)
	readClaudeUsage = func(context.Context) (daemon.Usage, error) {
		return daemon.Usage{Account: "claude@example.com"}, errors.New("temporarily unavailable")
	}
	readAntigravityUsage = func(context.Context) (daemon.Usage, error) {
		return daemon.Usage{}, daemon.ErrSubscriptionInvalid
	}
	output, code := captureTestStdout(t, func() int { return runAuth([]string{"status"}) })
	if code != 0 || !strings.Contains(output, "● Claude Code   Signed in  claude@example.com\n  Limits unavailable: temporarily unavailable") ||
		!strings.Contains(output, "! Antigravity   Refresh required  pearl auth login antigravity") {
		t.Fatalf("provider errors:\n%s", output)
	}
}
