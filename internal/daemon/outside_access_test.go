package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/August-H/pearl-cli/internal/store"
)

func TestWorkerOutsideAccessRequiresHumanApproval(t *testing.T) {
	writeCodexTestConfig(t, `{"provider":"chatgpt","chatgpt_model":"test","outside_access":"ask"}`)
	ctx := context.Background()
	state, err := store.Open(filepath.Join(t.TempDir(), "pearl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	session, err := state.CreateAutonomousSession(ctx, store.AutonomousConfig{Goal: "read notes", WorkspaceRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	job, err := state.CreateAutonomousJob(ctx, session.ID, "read notes", "", "")
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(target, []byte("sample notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	call := func(id, name string, args map[string]string) map[string]any {
		data, _ := json.Marshal(args)
		return map[string]any{"id": id, "type": "function", "function": map[string]string{"name": name, "arguments": string(data)}}
	}
	transcript, err := json.Marshal([]any{
		map[string]string{"role": "user", "content": job.Prompt},
		map[string]any{"role": "assistant", "tool_calls": []any{
			call("access", "request_outside_access", map[string]string{"path": target, "access": "read", "reason": "read the requested notes"}),
			call("read", "read_file_contents", map[string]string{"relative_path": target}),
			call("question", "request_user_input", map[string]string{"question": "Which format?"}),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := state.SaveTranscript(ctx, job.ID, transcript); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(state, PearlRunner{})
	runUntilPaused := func() store.Job {
		t.Helper()
		claimed, found, err := state.ClaimNextJob(ctx)
		if err != nil || !found {
			t.Fatalf("claim = %v, %v", found, err)
		}
		manager.runJob(ctx, claimed)
		waiting, err := state.GetJob(ctx, job.ID)
		if err != nil || waiting.Status != store.JobWaitingInput {
			t.Fatalf("waiting = %+v, %v", waiting, err)
		}
		return waiting
	}
	waiting := runUntilPaused()
	if !waiting.HumanOnly || !strings.Contains(waiting.Question, "notes.txt") || waiting.InputToolCallID == "access" {
		t.Fatalf("approval = %+v", waiting)
	}
	if _, _, err := state.RespondToAutonomousJob(ctx, session.ID, job.ID, waiting.InputToolCallID, "yes"); err == nil || !strings.Contains(err.Error(), "human approval") {
		t.Fatalf("automated approval = %v", err)
	}
	if _, found, err := state.LoadToolResult(ctx, job.ID, "access"); err != nil || found {
		t.Fatalf("premature decision = %v, %v", found, err)
	}
	if _, _, err := state.RespondToJob(ctx, job.ID, "yes"); err != nil {
		t.Fatal(err)
	}
	waiting = runUntilPaused()
	if waiting.HumanOnly || waiting.InputToolCallID != "question" {
		t.Fatalf("ordinary question = %+v", waiting)
	}
	if data, found, err := state.LoadToolResult(ctx, job.ID, "read"); err != nil || !found || !strings.Contains(string(data), "sample notes") {
		t.Fatalf("approved read = %s, %v, %v", data, found, err)
	}
	if _, _, err := state.RespondToAutonomousJob(ctx, session.ID, job.ID, "question", "plain text"); err != nil {
		t.Fatalf("ordinary response: %v", err)
	}
}
