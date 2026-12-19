package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/August-H/pearl-cli/internal/resource"
	"github.com/August-H/pearl-cli/internal/store"
)

func autonomousStatusError(err error, asJSON bool) int {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		err = fmt.Errorf("cannot reach the Pearl daemon. Try \"pearl daemon start\" (%w)", err)
	}
	if asJSON {
		_ = json.NewEncoder(os.Stderr).Encode(map[string]string{"error": err.Error()})
		return 1
	}
	return printError("Autonomous", err)
}

func runAutonomousStatus(sessionID string, asJSON bool) int {
	client, err := newDaemonClient()
	if err != nil {
		return autonomousStatusError(err, asJSON)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if sessionID == "" {
		session, err := client.latestAutonomousSession(ctx)
		if err != nil {
			return autonomousStatusError(err, asJSON)
		}
		sessionID = session.ID
	}
	details, err := client.autonomousDetails(ctx, sessionID)
	if err != nil {
		return autonomousStatusError(err, asJSON)
	}
	if asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(autonomousStatusSnapshot(details)); err != nil {
			return autonomousStatusError(err, true)
		}
	} else {
		fmt.Print(autonomousStatusText(details, time.Now()))
	}
	return 0
}

// Keep prompts, job results and orchestrator reasoning out of status logs.
type autonomousStatusJob struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Question string `json:"question,omitempty"`
}

type autonomousStatus struct {
	ID            string                `json:"id"`
	Status        string                `json:"status"`
	Goal          string                `json:"goal"`
	WorkspaceRoot string                `json:"workspace_root"`
	CreatedAt     time.Time             `json:"created_at"`
	FinishedAt    *time.Time            `json:"finished_at,omitempty"`
	Summary       string                `json:"summary,omitempty"`
	Error         string                `json:"error,omitempty"`
	Usage         resource.Usage        `json:"usage"`
	Jobs          []autonomousStatusJob `json:"jobs"`
}

func autonomousStatusSnapshot(details store.AutonomousDetails) autonomousStatus {
	session := details.Session
	snapshot := autonomousStatus{
		ID: session.ID, Status: session.Status, Goal: session.Goal, WorkspaceRoot: session.WorkspaceRoot,
		CreatedAt: session.CreatedAt, FinishedAt: session.FinishedAt, Summary: session.Summary, Error: session.Error,
		Usage: details.Usage, Jobs: make([]autonomousStatusJob, len(details.Jobs)),
	}
	for i, job := range details.Jobs {
		snapshot.Jobs[i] = autonomousStatusJob{ID: job.ID, Status: job.Status}
		if job.Status == store.JobWaitingInput {
			snapshot.Jobs[i].Question = job.Question
		}
	}
	return snapshot
}

func autonomousStatusText(details store.AutonomousDetails, now time.Time) string {
	session := details.Session
	var out strings.Builder
	fmt.Fprintf(&out, "Session %s  %s\n", dashboardText(session.ID), dashboardText(session.Status))
	fmt.Fprintf(&out, "Goal: %s\nWorkspace: %s\n", dashboardText(session.Goal), singleLineTableText(session.WorkspaceRoot))
	fmt.Fprintln(&out, autonomousStats(details, now))
	if details.Usage.Tokens > 0 || details.Usage.CostUSD > 0 {
		fmt.Fprintln(&out, "Recorded usage:", formatRecordedUsage(float64(details.Usage.Tokens), details.Usage.CostUSD))
	}
	if !session.Terminal() && session.Status != store.AutonomousWaitingInput {
		fmt.Fprintln(&out, dashboardText(autonomousOrchestratorStatus(details, now)))
	}
	for _, job := range details.Jobs {
		if job.Status == store.JobWaitingInput {
			fmt.Fprintf(&out, "Needs input: %s  %s\n", dashboardText(job.ID), dashboardText(job.Question))
		}
	}
	if session.Error != "" {
		fmt.Fprintln(&out, "Error:", dashboardText(session.Error))
	} else if session.Summary != "" {
		fmt.Fprintln(&out, "Summary:", dashboardText(session.Summary))
	}
	fmt.Fprintln(&out, "Resume: pearl autonomous --resume", dashboardText(session.ID))
	return out.String()
}
