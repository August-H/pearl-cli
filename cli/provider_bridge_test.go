package cli

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/August-H/pearl-cli/internal/daemon"
)

func TestProviderBridgeAccountBoundary(t *testing.T) {
	writeAuthTestAccounts(t)
	readCodexUsage = usageFor("second@example.com", "pro", 30)
	data, code := captureTestStdout(t, func() int { return ProviderBridge([]string{"accounts"}) })
	var report providerReport
	if code != 0 || json.Unmarshal([]byte(data), &report) != nil || len(report.Accounts) != 3 {
		t.Fatal("invalid account response")
	}
	if strings.Contains(data, "oaiapp_") || strings.Contains(data, "-token") {
		t.Fatal("provider response contains a client ID or credentials")
	}
	if !report.Accounts[1].Active || report.ChatGPT.Status != "ok" || report.Claude.Status != "signed_out" ||
		report.ChatGPT.Account != report.Accounts[1].Email || len(report.ChatGPT.Windows) != 1 {
		t.Fatal("sign-in state or plan limits missing")
	}
}

func TestProviderBridgeCatalogRefresh(t *testing.T) {
	catalogs := testModelCatalogs()
	catalogs[0].models, catalogs[0].err = nil, daemon.ErrSubscriptionInvalid
	catalogs[1].models, catalogs[1].err = nil, errors.New("offline")
	useTestModelCatalogs(t, catalogs)
	data, code := captureTestStdout(t, func() int { return ProviderBridge([]string{"models"}) })
	var response []bridgeCatalog
	if code != 0 || json.Unmarshal([]byte(data), &response) != nil || len(response) != 3 {
		t.Fatal("invalid model response")
	}
	if response[0].Retryable || !response[1].Retryable || len(response[2].Models) != 1 {
		t.Fatal("catalog lost its models or failed to distinguish expired sign-ins from temporary errors")
	}
}

func TestProviderBridgeNamedUsage(t *testing.T) {
	stubAccounts(t)
	readClaudeUsage = func(context.Context) (daemon.Usage, error) {
		return daemon.Usage{}, daemon.ErrNoPlanLimits
	}
	data, code := captureTestStdout(t, func() int { return ProviderBridge([]string{"usage", "claude"}) })
	var report providerReport
	if code != 0 || json.Unmarshal([]byte(data), &report) != nil || report.Claude.Status != "api" ||
		report.ChatGPT.Status != "" || report.Antigravity.Status != "" {
		t.Fatal("unexpected providers or billing status")
	}
}
