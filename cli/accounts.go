package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/daemon"
	"github.com/August-H/pearl-cli/internal/store"
)

const (
	accountsUsage     = "Usage: pearl accounts"
	apiLimitsNote     = "Billed per token, so there are no plan limits to show."
	limitsUnavailable = "Limits unavailable: "
)

// accountEntry is one sign-in and what to say about its limits.
type accountEntry struct {
	title string
	usage daemon.Usage
	// tags follow the title, and note replaces the limits when they can't be shown.
	tags  []string
	note  string
	inUse bool
}

func runAccounts(args []string) int {
	switch {
	case len(args) == 0:
	case len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help"):
		fmt.Println(accountsUsage)
		fmt.Println()
		fmt.Println("  Shows how much quota is left on each signed-in account.")
		fmt.Println("  It asks each provider directly and uses no tokens.")
		fmt.Println("  Use \"pearl usage <provider>\" for one provider, or \"pearl auth status\" to manage sign-ins.")
		return 0
	default:
		if len(args) == 1 {
			if _, ok := normalizeUsageProvider(args[0]); ok {
				fmt.Fprintf(os.Stderr, "Unexpected argument %q. Did you mean \"pearl usage %s\"?\n", args[0], strings.ToLower(strings.TrimSpace(args[0])))
			} else if suggestion := suggestClosestOption(args[0], []string{"chatgpt", "claude", "antigravity", "gemini", "openai", "codex", "anthropic"}); suggestion != "" {
				fmt.Fprintf(os.Stderr, "Unexpected argument %q. Did you mean \"pearl usage %s\"?\n", args[0], suggestion)
			} else {
				fmt.Fprintf(os.Stderr, "Unexpected argument %q.\n", args[0])
			}
		} else {
			fmt.Fprintln(os.Stderr, "Unexpected arguments.")
		}
		fmt.Fprintln(os.Stderr, accountsUsage)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	clearStatus := showUsageTTYStatus(os.Stderr, "Checking accounts...")
	defer clearStatus()
	selected := currentProvider()
	// Ask every provider at once, then show them in a fixed order as they're ready.
	readers := []func(context.Context, string) []accountEntry{
		chatGPTAccountEntries, claudeAccountEntries, antigravityAccountEntries,
	}
	results := make([]chan []accountEntry, len(readers))
	for index, read := range readers {
		results[index] = make(chan []accountEntry, 1)
		go func() { results[index] <- read(ctx, selected) }()
	}
	shown := 0
	for _, result := range results {
		for _, entry := range <-result {
			clearStatus()
			if shown > 0 {
				fmt.Println()
			}
			printAccountEntry(os.Stdout, entry, time.Now())
			shown++
		}
	}
	clearStatus()
	if shown == 0 {
		fmt.Println("No accounts are signed in. Run `pearl auth login chatgpt`, `claude` or `antigravity`.")
	}
	return 0
}

func printAccountEntry(output io.Writer, entry accountEntry, now time.Time) {
	printAccountEntryWithColor(output, entry, now, usageWriterSupportsColor(output))
}

func printAccountEntryWithColor(output io.Writer, entry accountEntry, now time.Time, color bool) {
	parts := []string{dashboardPaint(color, ansiBold, entry.title)}
	if entry.usage.Account != "" {
		parts = append(parts, dashboardText(entry.usage.Account))
	}
	for _, tag := range entry.tags {
		parts = append(parts, dashboardPaint(color, ansiDim, tag))
	}
	if entry.inUse {
		parts = append(parts, dashboardPaint(color, ansiGreen, "in use"))
	}
	fmt.Fprintln(output, strings.Join(parts, " · "))
	if entry.note != "" {
		note := "  " + dashboardText(entry.note)
		if strings.HasPrefix(entry.note, limitsUnavailable) {
			fmt.Fprintln(output, dashboardPaint(color, ansiYellow, note))
		} else {
			fmt.Fprintln(output, dashboardPaint(color, ansiDim, note))
		}
		return
	}
	printUsageWindowsWithColor(output, entry.usage, now, color)
}

// accountEntryFromUsage covers a provider with one sign-in.
func accountEntryFromUsage(provider, harness string, usage daemon.Usage, err error, inUse bool) accountEntry {
	entry := accountEntry{title: usageTitle(provider, usage), usage: usage, inUse: inUse}
	switch {
	case errors.Is(err, daemon.ErrNoPlanLimits):
		entry.title = billingLabel(daemon.BillingAPI) + " (" + harness + ")"
		entry.note = apiLimitsNote
	case err != nil:
		entry.note = limitsUnavailable + err.Error()
	}
	return entry
}

func claudeAccountEntries(ctx context.Context, selected string) []accountEntry {
	usage, err := readClaudeUsage(ctx)
	if errors.Is(err, daemon.ErrClaudeSignedOut) {
		return nil
	}
	return []accountEntry{accountEntryFromUsage(
		agent.ProviderClaude, harnessLabel(store.HarnessClaude), usage, err,
		selected == agent.ProviderClaude,
	)}
}

func antigravityAccountEntries(ctx context.Context, selected string) []accountEntry {
	usage, err := readAntigravityUsage(ctx)
	if errors.Is(err, daemon.ErrAntigravitySignIn) {
		return nil
	}
	return []accountEntry{accountEntryFromUsage(
		agent.ProviderAntigravity, harnessLabel(store.HarnessAntigravity), usage, err,
		selected == agent.ProviderAntigravity,
	)}
}

func chatGPTLimitsNote(email string, usage daemon.Usage, err error) string {
	switch {
	case errors.Is(err, daemon.ErrNoPlanLimits):
		return limitsUnavailable + "Pearl reads ChatGPT limits from Codex, which is using an API key."
	case err != nil:
		return limitsUnavailable + err.Error()
	case usage.Account == "":
		return limitsUnavailable + "Pearl reads ChatGPT limits from Codex, which is signed in to another account."
	case !strings.EqualFold(email, usage.Account):
		return limitsUnavailable + "Pearl reads ChatGPT limits from Codex, which is signed in to " + usage.Account + "."
	}
	return ""
}

// chatGPTAccountEntries lists Pearl's ChatGPT sign-ins. OpenAI gives their limits
// only to Codex's own login, so only the account Codex is signed in to has any to
// show. That login gets its own entry when Pearl isn't signed in to it.
func chatGPTAccountEntries(ctx context.Context, selected string) []accountEntry {
	provider := agent.ProviderChatGPT
	accounts, listErr := newChatGPTClient().Accounts(ctx)
	usage, err := readCodexUsage(ctx)
	var entries []accountEntry
	matched := false
	for _, account := range accounts {
		if !account.Connected {
			continue
		}
		entry := accountEntry{
			title: billingLabel(provider),
			usage: daemon.Usage{Account: account.Email},
			inUse: account.Active && selected == provider,
		}
		entry.note = chatGPTLimitsNote(account.Email, usage, err)
		if entry.note == "" {
			entry.usage = usage
			entry.title = usageTitle(provider, usage)
			matched = true
		}
		entries = append(entries, entry)
	}
	if listErr != nil {
		entries = append(entries, accountEntry{title: billingLabel(provider), note: "Couldn't read Pearl's sign-ins: " + listErr.Error()})
	}
	switch {
	case err == nil && !matched:
		entries = append(entries, accountEntry{title: usageTitle(provider, usage), usage: usage, tags: []string{"Codex sign-in only"}})
	case len(entries) > 0 || errors.Is(err, daemon.ErrCodexNotInstalled) || errors.Is(err, daemon.ErrCodexSignedOut):
	default:
		// Nothing else would show this sign-in.
		entries = append(entries, accountEntryFromUsage(provider, harnessLabel(store.HarnessCodex), usage, err, false))
	}
	return entries
}
