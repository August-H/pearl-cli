package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/August-H/pearl-cli/internal/chatgpt"
	"github.com/August-H/pearl-cli/internal/daemon"
)

// ProviderBridge exposes the same provider clients as the worker to the Rust
// frontend. Only public account information crosses the process boundary.
// In particular, don't serialize the underlying Account or even its client ID.
func ProviderBridge(args []string) int {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	var result any
	switch {
	case len(args) == 1 && args[0] == "models":
		var catalogs []bridgeCatalog
		for _, c := range loadModelCatalogs(ctx) {
			entry := bridgeCatalog{savedModelCatalog: savedModelCatalog{
				Lab: c.lab, Provider: c.provider, Login: c.login, Connected: c.connected, Models: c.models,
			}}
			if c.err != nil {
				entry.Error = c.err.Error()
				entry.Retryable = !isCatalogSignInError(c.err)
			}
			catalogs = append(catalogs, entry)
		}
		result = catalogs
	case len(args) == 1 && (args[0] == "accounts" || args[0] == "auth-accounts" || args[0] == "auth-status"):
		result = queryProviders(ctx, args[0], "")
	case len(args) == 2 && args[0] == "usage" && (args[1] == "chatgpt" || args[1] == "claude" || args[1] == "antigravity"):
		result = queryProviders(ctx, args[0], args[1])
	default:
		fmt.Fprintln(os.Stderr, "invalid provider request")
		return 2
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

type bridgeCatalog struct {
	savedModelCatalog
	Retryable bool `json:"retryable,omitempty"`
}

type bridgeAccount struct {
	Email                        string
	Active, Connected, PlanUsage bool
	Refresh                      bool
	Error                        string
}

type bridgeUsage struct {
	daemon.Usage
	Status string
	Error  string
}

type providerReport struct {
	Accounts                     []bridgeAccount
	AccountsError                string
	ChatGPT, Claude, Antigravity bridgeUsage
}

func readLimits(ctx context.Context, read func(context.Context) (daemon.Usage, error)) bridgeUsage {
	usage, err := read(ctx)
	result := bridgeUsage{Usage: usage, Status: "ok"}
	switch {
	case err == nil:
		return result
	case errors.Is(err, daemon.ErrNoPlanLimits):
		result.Status = "api"
	case errors.Is(err, daemon.ErrClaudeSignedOut), errors.Is(err, daemon.ErrCodexSignedOut),
		errors.Is(err, daemon.ErrCodexNotInstalled), errors.Is(err, daemon.ErrAntigravitySignIn):
		result.Status = "signed_out"
	case errors.Is(err, daemon.ErrSubscriptionInvalid):
		result.Status = "refresh"
	default:
		result.Status = "error"
	}
	result.Error = err.Error()
	return result
}

func queryProviders(ctx context.Context, action, provider string) providerReport {
	var report providerReport
	var wait sync.WaitGroup
	if provider == "" || provider == "claude" {
		wait.Go(func() {
			if action == "auth-accounts" {
				report.Claude.Status = signInState(checkClaudeSignIn(ctx))
			} else {
				report.Claude = readLimits(ctx, readClaudeUsage)
			}
		})
	}
	if provider == "" || provider == "antigravity" {
		wait.Go(func() {
			if action == "auth-accounts" {
				report.Antigravity.Status = signInState(daemon.AntigravitySignedIn())
			} else {
				report.Antigravity = readLimits(ctx, readAntigravityUsage)
			}
		})
	}
	if provider == "" || provider == "chatgpt" {
		client := newChatGPTClient()
		accounts, err := client.Accounts(ctx)
		if err != nil {
			report.AccountsError = err.Error()
		}
		loadUsage := action == "usage" || action == "accounts"
		for _, a := range accounts {
			info := bridgeAccount{Email: a.Email, Active: a.Active, Connected: a.Connected, PlanUsage: a.PlanUsage}
			if a.Connected && (action == "auth-accounts" || action == "auth-status" && a.Active) {
				if err := client.CheckAccount(ctx, a.ClientID); err != nil {
					info.Refresh, info.Error = chatgpt.SignInRequired(err), err.Error()
				} else if a.Active && action == "auth-status" {
					loadUsage = true
				}
			}
			report.Accounts = append(report.Accounts, info)
		}
		if loadUsage {
			report.ChatGPT = readLimits(ctx, readCodexUsage)
		}
	}
	wait.Wait()
	return report
}

func signInState(connected bool) string {
	if connected {
		return "ok"
	}
	return "signed_out"
}
