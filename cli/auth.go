package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/chatgpt"
	"github.com/August-H/pearl-cli/internal/daemon"
)

const authUsage = `Usage:
  pearl auth login <number> [--no-browser]
  pearl auth login chatgpt [--no-browser] [--new-account | --account <number-or-id>]
  pearl auth login claude
  pearl auth login antigravity
  pearl auth status [chatgpt | codex | claude | antigravity]
  pearl auth accounts
  pearl auth use <number-or-id>
  pearl auth logout <chatgpt | claude | antigravity>

Each sign-in adds its models to pearl model: GPT from ChatGPT, Claude from your
installed Claude Code, and Gemini from Antigravity (downloaded automatically on
login if not installed).
Use pearl auth status to see sign-ins and live plan limits.
Use pearl auth status <codex|claude|antigravity> to check the local CLI or server
that Pearl runs. Use the account numbers shown by pearl auth accounts to select
or refresh a ChatGPT sign-in.

Continue with ChatGPT to use an eligible ChatGPT plan in Pearl.
Login uses your browser and stores credentials in Pearl's config directory.
Use --no-browser to open the printed URL yourself on this machine. For SSH,
forward the callback port shown in redirect_uri to the machine running Pearl.
Manage app usage and access at https://chatgpt.com/#settings/Usage`

var newChatGPTClient = chatgpt.NewClient
var openAuthBrowser = func(address string) error {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		command = exec.Command("open", address)
	case "windows":
		command = exec.Command("rundll32", "url.dll,FileProtocolHandler", address)
	default:
		command = exec.Command("xdg-open", address)
	}
	return command.Run()
}

func runAuth(args []string) int {
	if len(args) == 0 || isAuthHelpArg(args[0]) {
		if len(args) > 2 {
			return printAuthUsageError(fmt.Sprintf("Unexpected argument %q.", args[2]))
		}
		fmt.Println(authUsage)
		return 0
	}
	for _, arg := range args[1:] {
		if arg == "-h" || arg == "--help" {
			fmt.Println(authUsage)
			return 0
		}
	}

	subcommand := strings.ToLower(strings.TrimSpace(args[0]))
	switch subcommand {
	case "login":
		return runAuthLogin(args[1:])
	case "status":
		if len(args) > 2 {
			return printAuthUsageError(fmt.Sprintf("Unexpected argument %q.", args[2]))
		}
		if len(args) == 2 {
			target := strings.ToLower(strings.TrimSpace(args[1]))
			if target == "codex" {
				return printCodexStatus()
			}
			provider, ok := normalizeProviderName(target)
			if !ok {
				return printUnknownProviderError(args[1], []string{"chatgpt", "codex", "claude", "antigravity", "gemini"})
			}
			switch provider {
			case agent.ProviderClaude:
				return printClaudeStatus()
			case agent.ProviderAntigravity:
				return printAntigravityStatus()
			}
		}
		ctx, cancel := authCommandContext()
		defer cancel()
		return printAuthStatus(ctx, newChatGPTClient())
	case "accounts":
		if len(args) != 1 {
			return printAuthUsageError(fmt.Sprintf("Unexpected argument %q.", args[1]))
		}
		ctx, cancel := authCommandContext()
		defer cancel()
		return printAuthAccounts(ctx, newChatGPTClient(), true)
	case "use":
		if len(args) < 2 {
			return printAuthUsageError("Missing account selector. Use an account number or ID from `pearl auth accounts`.")
		}
		if len(args) > 2 {
			return printAuthUsageError(fmt.Sprintf("Unexpected argument %q.", args[2]))
		}
		ctx, cancel := authCommandContext()
		defer cancel()
		client := newChatGPTClient()
		accountID, err := resolveAuthAccount(ctx, client, args[1])
		if err != nil {
			return printError("ChatGPT", err)
		}
		if err := client.Select(ctx, accountID); err != nil {
			return printError("ChatGPT", err)
		}
		forgetModelCatalogs()
		if err := activateChatGPT(ctx, client); err != nil {
			return printError("ChatGPT", err)
		}
		return printAuthAccounts(ctx, client, false)
	case "logout":
		if len(args) < 2 {
			return printAuthUsageError("Missing provider. Specify chatgpt, claude, or antigravity (or gemini).")
		}
		if len(args) > 2 {
			return printAuthUsageError(fmt.Sprintf("Unexpected argument %q.", args[2]))
		}
		provider, ok := normalizeProviderName(args[1])
		if !ok {
			return printUnknownProviderError(args[1], []string{"chatgpt", "claude", "antigravity", "gemini"})
		}
		switch provider {
		case agent.ProviderClaude:
			return claudeAuthCommand("logout")
		case agent.ProviderAntigravity:
			return antigravityLogout()
		}
		ctx, cancel := authCommandContext()
		defer cancel()
		if err := newChatGPTClient().Logout(ctx); err != nil {
			return printError("ChatGPT", err)
		}
		forgetModelCatalogs()
		fmt.Println("Signed out of the selected ChatGPT account. Run `pearl auth login chatgpt` to reconnect.")
		return 0
	default:
		suggestion := suggestClosestOption(args[0], []string{"login", "logout", "status", "accounts", "use", "help"})
		if suggestion != "" {
			return printAuthUsageError(fmt.Sprintf("Unknown auth command %q. Did you mean %q?", args[0], suggestion))
		}
		return printAuthUsageError(fmt.Sprintf("Unknown auth command %q.", args[0]))
	}
}

func authCommandContext() (context.Context, context.CancelFunc) {
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	ctx, timeout := context.WithTimeout(sigCtx, 5*time.Minute)
	return ctx, func() {
		timeout()
		stop()
	}
}

func runAuthLogin(args []string) int {
	if len(args) == 0 {
		return printAuthUsageError("Missing provider. Specify chatgpt, claude, antigravity (or gemini), or an account number.")
	}
	var (
		target        string
		isNumber      bool
		noBrowser     bool
		newAccount    bool
		flagAccountID string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--no-browser":
			noBrowser = true
		case arg == "--new-account":
			newAccount = true
		case arg == "--account":
			if i+1 >= len(args) {
				return printAuthUsageError("Flag --account requires an account number or ID.")
			}
			i++
			flagAccountID = args[i]
		case strings.HasPrefix(arg, "--account="):
			val := strings.TrimPrefix(arg, "--account=")
			if val == "" {
				return printAuthUsageError("Flag --account requires an account number or ID.")
			}
			flagAccountID = val
		default:
			if _, err := strconv.Atoi(arg); err == nil {
				if target != "" {
					return printAuthUsageError(fmt.Sprintf("Unexpected argument %q.", arg))
				}
				target = arg
				isNumber = true
				continue
			}
			if strings.HasPrefix(arg, "-") {
				return printAuthUsageError(fmt.Sprintf("Unknown flag %q.", arg))
			}
			if target != "" {
				return printAuthUsageError(fmt.Sprintf("Unexpected argument %q.", arg))
			}
			target = arg
		}
	}
	if target == "" {
		return printAuthUsageError("Missing provider. Specify chatgpt, claude, antigravity (or gemini), or an account number.")
	}

	provider := agent.ProviderChatGPT
	if !isNumber {
		normalized, ok := normalizeProviderName(target)
		if !ok {
			if strings.EqualFold(strings.TrimSpace(target), "codex") {
				return printAuthUsageError(`Unknown provider "codex". Did you mean "chatgpt"? (For the Codex CLI itself, run "codex login".)`)
			}
			return printUnknownProviderError(target, []string{"chatgpt", "claude", "antigravity", "gemini"})
		}
		provider = normalized
	}

	if provider == agent.ProviderClaude || provider == agent.ProviderAntigravity {
		switch {
		case noBrowser:
			return printAuthUsageError("Flag --no-browser is only supported for ChatGPT login.")
		case newAccount:
			return printAuthUsageError("Flag --new-account is only supported for ChatGPT login.")
		case flagAccountID != "":
			return printAuthUsageError("Flag --account is only supported for ChatGPT login.")
		}
		if provider == agent.ProviderClaude {
			return claudeAuthCommand("login")
		}
		return antigravityLogin()
	}

	accountID := ""
	if isNumber {
		if newAccount {
			return printAuthUsageError("Cannot use --new-account with an account number; use `pearl auth login chatgpt --new-account`.")
		}
		if flagAccountID != "" {
			return printAuthUsageError("Cannot use --account with an account number; use `pearl auth login <number>` or `pearl auth login chatgpt --account <id>`.")
		}
		accountID = target
	} else {
		if newAccount && flagAccountID != "" {
			fmt.Fprintln(os.Stderr, "Use either --new-account or --account")
			return 2
		}
		accountID = flagAccountID
	}

	ctx, cancel := authCommandContext()
	defer cancel()
	client := newChatGPTClient()
	if !newAccount && accountID == "" {
		accounts, err := client.Accounts(ctx)
		if err != nil {
			return printError("ChatGPT", err)
		}
		for _, a := range accounts {
			if a.Active {
				accountID = a.ClientID
			}
		}
	} else if accountID != "" {
		var err error
		accountID, err = resolveAuthAccount(ctx, client, accountID)
		if err != nil {
			return printError("ChatGPT", err)
		}
	}
	fmt.Println("Continue with ChatGPT. Allow Pearl to use your ChatGPT plan in the browser.")
	fmt.Println("Your plan's usage limits apply. Manage usage:", chatgpt.UsageURL)
	err := client.Login(ctx, accountID, func(address string) error {
		fmt.Println("Open this URL to sign in:\n" + address)
		if !noBrowser {
			if err := openAuthBrowser(address); err != nil {
				fmt.Println("Could not open a browser. Open the URL above manually.")
			}
		}
		return nil
	})
	if err != nil {
		return printError("ChatGPT", err)
	}
	forgetModelCatalogs()
	if err := activateChatGPT(ctx, client); err != nil {
		return printError("ChatGPT linked; provider setup", err)
	}
	fmt.Println("ChatGPT connected. Pearl now uses your ChatGPT plan.")
	return printAuthAccounts(ctx, client, false)
}

func activateChatGPT(ctx context.Context, client *chatgpt.Client) error {
	models, err := client.Models(ctx)
	if err != nil {
		return err
	}
	if len(models) == 0 {
		return errors.New("this ChatGPT account has no available models; check your plan eligibility or sign in with another account via `pearl auth login chatgpt --new-account`")
	}
	settings, _ := agent.LoadAgentSettings()
	chosen := models[0].ID
	for _, m := range models {
		if m.ID == settings.ChatGPTModel {
			chosen = m.ID
		}
	}
	if _, err := agent.ConfigureChatGPTModel(chosen); err != nil {
		return err
	}
	_, err = agent.ConfigureProvider(agent.ProviderChatGPT)
	return err
}

func printAuthAccounts(ctx context.Context, client *chatgpt.Client, all bool) int {
	clearStatus := showUsageTTYStatus(os.Stderr, "Checking accounts...")
	defer clearStatus()
	accounts, err := client.Accounts(ctx)
	if err != nil {
		clearStatus()
		return printError("ChatGPT", err)
	}
	found := false
	for index, account := range accounts {
		if !all && !account.Active {
			continue
		}
		found = true
		marker := " "
		if account.Active {
			marker = "*"
		}
		status := "signed out"
		var checkErr error
		if account.Connected {
			checkErr = client.CheckAccount(ctx, account.ClientID)
			switch {
			case checkErr == nil:
				status = "connected"
			case chatgpt.SignInRequired(checkErr):
				status = "refresh required"
			default:
				status = "could not check"
			}
		}
		clearStatus()
		fmt.Printf("%s %d  %s  %s\n", marker, index+1, dashboardText(account.Email), status)
		switch {
		case !account.Connected || chatgpt.SignInRequired(checkErr):
			fmt.Printf("  To refresh this account, run `pearl auth login %d`.\n", index+1)
		case checkErr != nil:
			fmt.Println("  " + dashboardText(checkErr.Error()))
		case account.PlanUsage:
			fmt.Println("  ChatGPT plan usage is enabled.")
		}
	}
	claudeSignedIn := checkClaudeSignIn(ctx)
	clearStatus()
	if !found {
		if len(accounts) > 0 {
			label := "accounts"
			if len(accounts) == 1 {
				label = "account"
			}
			fmt.Printf("No active ChatGPT account (%d saved %s). Run `pearl auth accounts` to list or `pearl auth use <number>` to select one.\n", len(accounts), label)
		} else {
			fmt.Println("ChatGPT is not connected. Run `pearl auth login chatgpt`.")
		}
	}
	fmt.Println("Claude Code:", connectionStatus(claudeSignedIn, "claude"))
	fmt.Println("Antigravity:", connectionStatus(daemon.AntigravitySignedIn(), "antigravity"))
	settings, _ := agent.LoadAgentSettings()
	fmt.Println("Billing:", billingLabel(daemon.BillingFor(agent.AgentProvider(settings))))
	if model := agent.AgentModel(settings); model != "" {
		fmt.Println("Model:", modelLabel(model))
	}
	if found {
		fmt.Println("Manage usage:", chatgpt.UsageURL)
	}
	return 0
}

func resolveAuthAccount(ctx context.Context, client *chatgpt.Client, selector string) (string, error) {
	number, err := strconv.Atoi(selector)
	if err != nil {
		return selector, nil
	}
	accounts, err := client.Accounts(ctx)
	if err != nil {
		return "", err
	}
	if number < 1 || number > len(accounts) {
		return "", fmt.Errorf("ChatGPT account %d not found; run `pearl auth accounts`", number)
	}
	return accounts[number-1].ClientID, nil
}

func connectionStatus(signedIn bool, login string) string {
	if signedIn {
		return "signed in"
	}
	return "not signed in. Run `pearl auth login " + login + "`."
}

func isAuthHelpArg(arg string) bool {
	return arg == "--help" || arg == "-h" || arg == "help"
}

func normalizeProviderName(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case agent.ProviderChatGPT, "openai":
		return agent.ProviderChatGPT, true
	case agent.ProviderClaude, "anthropic":
		return agent.ProviderClaude, true
	case agent.ProviderAntigravity, "gemini":
		return agent.ProviderAntigravity, true
	default:
		return "", false
	}
}

func printAuthUsageError(message string) int {
	fmt.Fprintf(os.Stderr, "%s Run \"pearl auth --help\" for usage.\n", message)
	return 2
}

func printUnknownProviderError(raw string, candidates []string) int {
	if suggestion := suggestClosestOption(raw, candidates); suggestion != "" {
		return printAuthUsageError(fmt.Sprintf("Unknown provider %q. Did you mean %q?", raw, suggestion))
	}
	return printAuthUsageError(fmt.Sprintf("Unknown provider %q. Supported providers: %s.", raw, strings.Join(candidates, ", ")))
}

// suggestClosestOption returns the nearest candidate within edit distance 2
// (using Damerau-Levenshtein distance so adjacent transpositions count as 1 edit).
func suggestClosestOption(input string, candidates []string) string {
	needle := strings.ToLower(strings.TrimSpace(input))
	if needle == "" {
		return ""
	}
	best := ""
	bestDistance := 3
	for _, candidate := range candidates {
		distance := authEditDistance(needle, strings.ToLower(candidate))
		if distance < bestDistance {
			bestDistance = distance
			best = candidate
		}
	}
	if best != "" && len([]rune(needle)) <= 2 && bestDistance > 1 {
		return ""
	}
	return best
}

func authEditDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	la, lb := len(ra), len(rb)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	dp := make([][]int, la+1)
	for i := range dp {
		dp[i] = make([]int, lb+1)
		dp[i][0] = i
	}
	for j := 0; j <= lb; j++ {
		dp[0][j] = j
	}
	for i := 1; i <= la; i++ {
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			val := min(dp[i-1][j]+1, min(dp[i][j-1]+1, dp[i-1][j-1]+cost))
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				val = min(val, dp[i-2][j-2]+1)
			}
			dp[i][j] = val
		}
	}
	return dp[la][lb]
}
