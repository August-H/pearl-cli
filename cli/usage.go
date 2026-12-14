package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/daemon"
	"golang.org/x/term"
)

const (
	usageCommandHelp = "Usage: pearl usage [chatgpt|claude|antigravity]"
	usageBarWidth    = 20
)

// The readers are variables so tests don't need real accounts.
var (
	readClaudeUsage      = daemon.ClaudeUsage
	readCodexUsage       = daemon.CodexUsage
	readAntigravityUsage = daemon.AntigravityUsage
)

func normalizeUsageProvider(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case agent.ProviderChatGPT, "openai", "codex":
		return agent.ProviderChatGPT, true
	case agent.ProviderClaude, "anthropic":
		return agent.ProviderClaude, true
	case agent.ProviderAntigravity, "gemini":
		return agent.ProviderAntigravity, true
	default:
		return "", false
	}
}

func runUsage(args []string) int {
	for _, arg := range args {
		if arg == "-h" || arg == "--help" {
			printUsageHelp()
			return 0
		}
	}
	if len(args) == 1 && args[0] == "help" {
		printUsageHelp()
		return 0
	}
	if len(args) > 1 {
		fmt.Fprintf(os.Stderr, "Unexpected argument %q.\n%s\n", args[1], usageCommandHelp)
		return 2
	}

	provider := ""
	if len(args) == 1 {
		normalized, ok := normalizeUsageProvider(args[0])
		if !ok {
			if suggestion := suggestClosestOption(args[0], []string{"chatgpt", "claude", "antigravity", "gemini", "openai", "codex", "anthropic"}); suggestion != "" {
				fmt.Fprintf(os.Stderr, "Unknown provider %q. Did you mean %q?\n%s\n", args[0], suggestion, usageCommandHelp)
			} else {
				fmt.Fprintf(os.Stderr, "Unknown provider %q. Supported providers: chatgpt, claude, antigravity (or gemini).\n%s\n", args[0], usageCommandHelp)
			}
			return 2
		}
		provider = normalized
	} else {
		settings, _ := agent.LoadAgentSettings()
		selectedProvider := strings.TrimSpace(settings.Provider)
		if selectedProvider == "" && agent.AgentModel(settings) == "" {
			fmt.Fprintln(os.Stderr, `No model is selected yet. Run "pearl auth login chatgpt|claude|antigravity" and "pearl model", or specify a provider: pearl usage <chatgpt|claude|antigravity>.`)
			return 1
		}
		provider = agent.AgentProvider(settings)
		if normalized, ok := normalizeUsageProvider(provider); ok {
			provider = normalized
		} else {
			fmt.Fprintln(os.Stderr, `No model is selected yet. Run "pearl auth login chatgpt|claude|antigravity" and "pearl model", or specify a provider: pearl usage <chatgpt|claude|antigravity>.`)
			return 1
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	clearStatus := showUsageTTYStatus(os.Stderr, "Checking usage...")
	defer clearStatus()
	var (
		usage daemon.Usage
		err   error
	)
	switch provider {
	case agent.ProviderClaude:
		usage, err = readClaudeUsage(ctx)
	case agent.ProviderChatGPT:
		usage, err = readCodexUsage(ctx)
	case agent.ProviderAntigravity:
		usage, err = readAntigravityUsage(ctx)
	default:
		clearStatus()
		fmt.Fprintln(os.Stderr, usageCommandHelp)
		return 2
	}
	clearStatus()
	if errors.Is(err, daemon.ErrNoPlanLimits) {
		color := usageWriterSupportsColor(os.Stdout)
		fmt.Println(dashboardPaint(color, ansiBold, "API"))
		fmt.Println(dashboardPaint(color, ansiDim, "  Billed per token, so there are no plan limits to show."))
		return 0
	}
	if err != nil {
		return printError("Usage", err)
	}
	printUsage(os.Stdout, provider, usage, time.Now())
	if provider == agent.ProviderChatGPT {
		warnIfOtherChatGPTAccount(ctx, usage.Account)
	}
	return 0
}

func printUsageHelp() {
	fmt.Println(usageCommandHelp)
	fmt.Println()
	fmt.Println("  Shows how much quota is left. With no name, shows the plan for the selected model.")
	fmt.Println("  Aliases: openai/codex (chatgpt), anthropic (claude), gemini (antigravity).")
}

func printUsage(output io.Writer, provider string, usage daemon.Usage, now time.Time) {
	printUsageWithColor(output, provider, usage, now, usageWriterSupportsColor(output))
}

func printUsageWithColor(output io.Writer, provider string, usage daemon.Usage, now time.Time, color bool) {
	fmt.Fprintln(output, dashboardPaint(color, ansiBold, usageTitle(provider, usage)))
	printUsageWindowsWithColor(output, usage, now, color)
}

func usageTitle(provider string, usage daemon.Usage) string {
	title := billingLabel(provider)
	if plan := usagePlanName(usage.Plan); plan != "" {
		title += " (" + plan + ")"
	}
	return title
}

func printUsageWindows(output io.Writer, usage daemon.Usage, now time.Time) {
	printUsageWindowsWithColor(output, usage, now, usageWriterSupportsColor(output))
}

func printUsageWindowsWithColor(output io.Writer, usage daemon.Usage, now time.Time, color bool) {
	if len(usage.Windows) == 0 {
		fmt.Fprintln(output, dashboardPaint(color, ansiDim, "  No limits reported."))
		return
	}
	labelWidth, resetWidth := 0, 0
	for _, window := range usage.Windows {
		labelWidth = max(labelWidth, len([]rune(dashboardText(window.Label))))
		if reset := usageResetText(window.ResetsAt, now); reset != "" {
			resetWidth = max(resetWidth, 2+len(reset))
		}
	}
	barWidth := usageBarWidth
	if file, ok := output.(*os.File); ok {
		const spacing = 2 + 2 + 2
		available := dashboardWidth(file) - labelWidth - resetWidth - spacing - len("100% left")
		barWidth = min(usageBarWidth, max(10, available))
	}
	for _, window := range usage.Windows {
		prefix := fmt.Sprintf("  %-*s  ", labelWidth, dashboardText(window.Label))
		if window.Unreported {
			fmt.Fprintln(output, prefix+dashboardPaint(color, ansiDim, "Not reported"))
			continue
		}
		remaining := 100 - window.UsedPercent
		barColor := usageBarColor(remaining)
		bar := dashboardPaint(color, barColor, usageBar(remaining, barWidth))
		pct := fmt.Sprintf("%3.0f%% left", remaining)
		if barColor != ansiGreen {
			pct = dashboardPaint(color, barColor, pct)
		}
		line := prefix + bar + "  " + pct
		if reset := usageResetText(window.ResetsAt, now); reset != "" {
			line += "  " + dashboardPaint(color, ansiDim, reset)
		}
		fmt.Fprintln(output, line)
	}
}

func usageBarColor(remaining float64) string {
	switch {
	case remaining <= 10:
		return ansiRed
	case remaining <= 30:
		return ansiYellow
	default:
		return ansiGreen
	}
}

func usageWriterSupportsColor(output io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	file, ok := output.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(file.Fd()))
}

// showUsageTTYStatus prints a transient status line to output when it is a
// terminal and returns an idempotent cleanup function that clears that line.
func showUsageTTYStatus(output io.Writer, message string) func() {
	if os.Getenv("TERM") == "dumb" {
		return func() {}
	}
	file, ok := output.(*os.File)
	if !ok || !term.IsTerminal(int(file.Fd())) {
		return func() {}
	}
	return startUsageTransientStatus(output, message)
}

func startUsageTransientStatus(output io.Writer, message string) func() {
	fmt.Fprint(output, message)
	cleared := false
	return func() {
		if cleared {
			return
		}
		cleared = true
		fmt.Fprint(output, "\r\x1b[2K")
	}
}

// warnIfOtherChatGPTAccount says when the limits shown belong to a different
// account from the one Pearl's jobs use.
func warnIfOtherChatGPTAccount(ctx context.Context, codexAccount string) {
	accounts, err := newChatGPTClient().Accounts(ctx)
	if err != nil || codexAccount == "" {
		return
	}
	for _, account := range accounts {
		if account.Active && account.Email != "" && !strings.EqualFold(account.Email, codexAccount) {
			fmt.Printf("Note: these limits are for %s, the account Codex is signed in to. Pearl's jobs use %s.\n",
				dashboardText(codexAccount), dashboardText(account.Email))
		}
	}
}

func usagePlanName(plan string) string {
	plan = strings.TrimSpace(plan)
	if plan == "" {
		return ""
	}
	return strings.ToUpper(plan[:1]) + plan[1:]
}

func usageBar(remaining float64, width int) string {
	filled := int(math.Round(remaining / 100 * float64(width)))
	filled = min(max(0, filled), width)
	return strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
}

func usageResetText(resetsAt, now time.Time) string {
	if resetsAt.IsZero() {
		return ""
	}
	wait := resetsAt.Sub(now)
	if wait <= 0 {
		return "resetting now"
	}
	minutes := int(math.Ceil(wait.Minutes()))
	switch {
	case minutes < 60:
		return fmt.Sprintf("resets in %dm", minutes)
	case minutes < 24*60:
		return fmt.Sprintf("resets in %dh %dm", minutes/60, minutes%60)
	}
	return fmt.Sprintf("resets in %dd %dh", minutes/(24*60), minutes/60%24)
}
