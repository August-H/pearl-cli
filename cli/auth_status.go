package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/chatgpt"
	"github.com/August-H/pearl-cli/internal/daemon"
)

const (
	authSignedIn  = "Signed in"
	authSignedOut = "Signed out"
	authRefresh   = "Refresh required"
)

type authProviderRow struct {
	name, state, detail string
	commands            []string
	usage               daemon.Usage
	note                string
}

func printAuthStatus(ctx context.Context, client *chatgpt.Client) int {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	clearStatus := showUsageTTYStatus(os.Stderr, "Checking sign-ins and usage...")
	defer clearStatus()
	var claude, antigravity authProviderRow
	var wait sync.WaitGroup
	wait.Go(func() {
		usage, err := readClaudeUsage(ctx)
		claude = authUsageRow("Claude Code", "claude", usage, err)
	})
	wait.Go(func() {
		usage, err := readAntigravityUsage(ctx)
		antigravity = authUsageRow("Antigravity", "antigravity", usage, err)
	})
	chat, err := chatGPTAuthRow(ctx, client)
	wait.Wait()
	clearStatus()
	color := usageWriterSupportsColor(os.Stdout)
	now := time.Now()
	fmt.Println()
	for _, row := range []authProviderRow{chat, claude, antigravity} {
		printAuthRow(os.Stdout, row, now, color)
		fmt.Println()
	}
	settings, _ := agent.LoadAgentSettings()
	if model := agent.AgentModel(settings); model != "" {
		fmt.Println(dashboardPaint(color, ansiDim, "Model   "), dashboardText(modelLabel(model)))
	}
	fmt.Println(dashboardPaint(color, ansiDim, "Billing "), billingLabel(daemon.BillingFor(agent.AgentProvider(settings))))
	if err != nil {
		return 1
	}
	return 0
}

func chatGPTAuthRow(ctx context.Context, client *chatgpt.Client) (authProviderRow, error) {
	row := authProviderRow{name: "ChatGPT"}
	accounts, err := client.Accounts(ctx)
	if err != nil {
		row.state, row.note = "Could not check", err.Error()
		return row, err
	}
	for index, account := range accounts {
		if !account.Active {
			continue
		}
		row.detail = fmt.Sprintf("#%d", index+1)
		if account.Email != "" {
			row.detail += " · " + account.Email
		}
		if account.Connected {
			err = client.CheckAccount(ctx, account.ClientID)
		}
		switch {
		case !account.Connected || chatgpt.SignInRequired(err):
			row.state = authSignedOut
			if account.Connected {
				row.state = authRefresh
			}
			row.commands = []string{fmt.Sprintf("pearl auth login %d", index+1)}
		case err != nil:
			row.state, row.note = "Could not check", err.Error()
		default:
			row.state = authSignedIn
			usage, usageErr := readCodexUsage(ctx)
			row.note = chatGPTLimitsNote(account.Email, usage, usageErr)
			if row.note == "" {
				row.usage = usage
			}
		}
		return row, nil
	}
	if len(accounts) == 0 {
		row.state = authSignedOut
		row.commands = []string{"pearl auth login chatgpt"}
	} else {
		row.state = "None selected"
		row.detail = fmt.Sprintf("%d saved account", len(accounts))
		if len(accounts) != 1 {
			row.detail += "s"
		}
		row.commands = []string{"pearl auth accounts", "pearl auth use <number>"}
	}
	return row, nil
}

func authUsageRow(name, provider string, usage daemon.Usage, err error) authProviderRow {
	row := authProviderRow{name: name, state: authSignedIn, detail: usage.Account, usage: usage}
	switch {
	case errors.Is(err, daemon.ErrClaudeSignedOut), errors.Is(err, daemon.ErrAntigravitySignIn):
		row.state = authSignedOut
	case errors.Is(err, daemon.ErrSubscriptionInvalid):
		row.state = authRefresh
	case errors.Is(err, daemon.ErrNoPlanLimits):
		row.note = apiLimitsNote
	case err != nil:
		row.note = limitsUnavailable + err.Error()
	}
	if row.state != authSignedIn {
		row.commands = []string{"pearl auth login " + provider}
	}
	return row
}

func printAuthRow(output io.Writer, row authProviderRow, now time.Time, color bool) {
	marker, style := "!", ansiYellow
	switch row.state {
	case authSignedIn:
		marker, style = "●", ansiGreen
	case authSignedOut:
		marker, style = "○", ansiDim
	}
	fmt.Fprintf(output, "%s %s%s", dashboardPaint(color, style, marker),
		dashboardPaint(color, ansiBold, fmt.Sprintf("%-14s", row.name)), dashboardPaint(color, style, row.state))
	if row.detail != "" {
		fmt.Fprint(output, "  ", dashboardText(row.detail))
	}
	for _, command := range row.commands {
		separator := "  "
		if row.detail != "" {
			separator = "\n  "
		}
		fmt.Fprint(output, separator, dashboardPaint(color, ansiCyan, command))
	}
	fmt.Fprintln(output)
	if row.note != "" {
		style := ansiYellow
		if !strings.HasPrefix(row.note, limitsUnavailable) && row.state == authSignedIn {
			style = ansiDim
		}
		fmt.Fprintln(output, "  "+dashboardPaint(color, style, dashboardText(row.note)))
	} else if row.state == authSignedIn {
		printUsageWindowsWithColor(output, row.usage, now, color)
	}
}
