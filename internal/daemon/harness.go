package daemon

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/store"
)

// HarnessRunner sends each job to the runner for the selected model's harness.
type HarnessRunner struct {
	Pearl       AgentRunner
	Codex       AgentRunner
	Claude      AgentRunner
	Antigravity AgentRunner
}

type harnessRecorder interface {
	SetJobHarness(ctx context.Context, id, harness string) error
}

func (r HarnessRunner) Run(
	ctx context.Context,
	job store.Job,
	events agent.EventSink,
	state agent.CheckpointStore,
) (string, error) {
	if harness := resolveJobHarness(job); harness != job.Harness {
		job.Harness = harness
		if recorder, ok := state.(harnessRecorder); ok {
			if err := recorder.SetJobHarness(ctx, job.ID, job.Harness); err != nil {
				return "", fmt.Errorf("record job harness: %w", err)
			}
		}
	}
	switch job.Harness {
	case store.HarnessCodex:
		return r.Codex.Run(ctx, job, events, state)
	case store.HarnessClaude:
		return r.Claude.Run(ctx, job, events, state)
	case store.HarnessAntigravity:
		return r.Antigravity.Run(ctx, job, events, state)
	}
	return r.Pearl.Run(ctx, job, events, state)
}

// harnessBilling returns the provider and model to show for a run. Claude Code
// and Antigravity use their own sign-in, not Pearl's selected provider.
func harnessBilling(harness string, settings agent.Settings) (provider, model string) {
	switch harness {
	case store.HarnessClaude:
		return BillingFor(agent.ProviderClaude), strings.TrimSpace(settings.ClaudeModel)
	case store.HarnessAntigravity:
		return agent.ProviderAntigravity, strings.TrimSpace(settings.AntigravityModel)
	}
	return agent.AgentProvider(settings), agent.AgentModel(settings)
}

// BillingAPI marks a run paid for with an API key instead of a subscription.
const BillingAPI = "api"

// BillingFor returns how a provider's usage is paid for here. Claude Code prefers
// an API key over the sign-in when it finds one.
func BillingFor(provider string) string {
	if provider == agent.ProviderClaude && strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")) != "" {
		return BillingAPI
	}
	return provider
}

// DefaultHarness returns the harness for the selected model.
func DefaultHarness() string {
	settings, err := agent.LoadAgentSettings()
	if err != nil {
		return store.HarnessPearl
	}
	return harnessForProvider(agent.AgentProvider(settings))
}

// harnessForProvider is the one place that says which harness runs which models.
func harnessForProvider(provider string) string {
	switch provider {
	case agent.ProviderChatGPT:
		return store.HarnessCodex
	case agent.ProviderClaude:
		return store.HarnessClaude
	case agent.ProviderAntigravity:
		return store.HarnessAntigravity
	}
	return store.HarnessPearl
}

// resolveJobHarness picks the harness for a job about to start: the selected
// model's, including for retries. Answering a question or following up continues
// the conversation in the harness that holds it, if it can still run.
func resolveJobHarness(job store.Job) string {
	if job.AssignedProvider != "" {
		return harnessForProvider(job.AssignedProvider)
	}
	selected := DefaultHarness()
	if job.Harness == "" || job.InputToolCallID == "" {
		return selected
	}
	switch job.Harness {
	case store.HarnessClaude, store.HarnessAntigravity:
		// These use their own sign-in, whichever model is selected now.
		return job.Harness
	case store.HarnessPearl, store.HarnessCodex:
		if selected == store.HarnessPearl || selected == store.HarnessCodex {
			return job.Harness
		}
	}
	return selected
}

func harnessPolicy(harness string) string {
	if harness == store.HarnessCodex {
		return "Codex workspace profile requested; tools offline, no escalation or fallback"
	}
	permissions, err := agent.LoadCommandPermissions()
	if err != nil {
		return "Cannot load command permissions"
	}
	if harness == store.HarnessClaude {
		web := "disabled"
		if permissions.AllowNetwork {
			web = "enabled"
		}
		return "Claude file requests: workspace and read-only skills; no shell or delegation; web tools " + web
	}
	sandbox := "sandbox required"
	if permissions.AllowUnsandboxed {
		sandbox = "unsandboxed fallback allowed"
	}
	if harness == store.HarnessAntigravity {
		if !permissions.AllowNetwork {
			return "Antigravity blocked: requires allow_command_network"
		}
		return "Antigravity: workspace and private sign-in; tool network enabled, execution requests denied; " + sandbox
	}
	return fmt.Sprintf("Workspace tools; outside access: %s; command network: %t; %s", permissions.OutsideAccess, permissions.AllowNetwork, sandbox)
}
