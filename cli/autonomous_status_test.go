package cli

import (
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
)

func TestAutonomousStatusWithoutTerminal(t *testing.T) {
	dir := socketTempDir(t, "pearl-status-")
	socket := filepath.Join(dir, "test.sock")
	t.Setenv("PEARL_CONFIG_DIR", dir)
	t.Setenv("PEARL_SOCKET", socket)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var requests []string
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		details := autonomousTestDetails()
		switch r.URL.Path {
		case "/v1/autonomous":
			_ = json.NewEncoder(w).Encode(details.Session)
		case "/v1/autonomous/auto_1":
			details.Session.Goal = "ship\nthis\x1b[2J"
			details.Session.Status = store.AutonomousWaitingInput
			details.Jobs = []store.Job{
				{ID: "a", Status: store.JobWaitingInput, Question: "Which\nfile?"},
				{ID: "b", Status: store.JobWaitingInput, Question: "Which branch?"},
			}
			_ = json.NewEncoder(w).Encode(details)
		case "/v1/autonomous/auto_2":
			details.Session.ID = "auto_2"
			details.Session.Plan = "private plan"
			details.Usage.Tokens = 42
			details.Jobs = []store.Job{
				{ID: "a", Status: store.JobCompleted, Prompt: "private prompt", Result: "private result", Question: "private old question"},
				{ID: "b", Status: store.JobWaitingInput, Question: "Ready?"},
			}
			details.Turns = []store.AutonomousTurn{{Reasoning: "private reasoning"}}
			_ = json.NewEncoder(w).Encode(details)
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "session not found"})
		}
	})}
	go server.Serve(listener)
	t.Cleanup(func() { _ = server.Close() })

	out, stderr, code := captureUpdateOutput(t, func() int { return Run([]string{"autonomous", "--status"}) })
	if code != 0 || stderr != "" || strings.Contains(out, "\x1b") {
		t.Fatalf("status code=%d out=%q stderr=%q", code, out, stderr)
	}
	for _, want := range []string{"waiting_input", "Goal: ship this", "Workspace: /work/pearl", "2 need your answer", "Which file?", "Which branch?", "pearl autonomous --resume auto_1"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
	for _, args := range [][]string{
		{"autonomous", "--status", "--resume", "auto_2", "--json"},
		{"--json", "autonomous", "--resume", "auto_2", "--status"},
	} {
		out, stderr, code = captureUpdateOutput(t, func() int { return Run(args) })
		var snapshot autonomousStatus
		if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &snapshot) != nil || strings.Contains(out, "private") ||
			snapshot.ID != "auto_2" || snapshot.Usage.Tokens != 42 || len(snapshot.Jobs) != 2 || snapshot.Jobs[1].Question != "Ready?" {
			t.Fatalf("%v code=%d out=%q stderr=%q", args, code, out, stderr)
		}
	}
	out, stderr, code = captureUpdateOutput(t, func() int {
		return Run([]string{"autonomous", "--status", "--resume", "missing", "--json"})
	})
	var failure map[string]string
	if code != 1 || out != "" || json.Unmarshal([]byte(stderr), &failure) != nil || failure["error"] != "session not found" {
		t.Fatalf("missing session code=%d out=%q stderr=%q", code, out, stderr)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"GET /v1/autonomous", "GET /v1/autonomous/auto_1", "GET /v1/autonomous/auto_2", "GET /v1/autonomous/auto_2", "GET /v1/autonomous/missing"}
	if !slices.Equal(requests, want) {
		t.Fatalf("requests = %v, want %v", requests, want)
	}
}

func TestAutonomousStatusFinished(t *testing.T) {
	details := autonomousTestDetails()
	details.Usage.Tokens = 1234
	finished := autonomousTestTime.Add(5 * time.Second)
	details.Session.FinishedAt = &finished
	details.Session.Status = store.AutonomousCompleted
	details.Session.Summary = "Shipped."
	text := autonomousStatusText(details, finished.Add(time.Hour))
	if !strings.Contains(text, "Elapsed 5s") || !strings.Contains(text, "Summary: Shipped.") || !strings.Contains(text, "1,234 tokens") {
		t.Fatalf("completed status = %q", text)
	}
	details.Session.Status = store.AutonomousFailed
	details.Session.Error = "Build failed"
	text = autonomousStatusText(details, finished)
	if !strings.Contains(text, "Error: Build failed") || strings.Contains(text, "Shipped.") {
		t.Fatalf("failed status = %q", text)
	}
}

func TestAutonomousStatusStoppedDaemon(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", socketTempDir(t, "pearl-status-"))
	t.Setenv("PEARL_SOCKET", "")
	out, stderr, code := captureUpdateOutput(t, func() int { return Run([]string{"autonomous", "--status"}) })
	if code != 1 || out != "" || !strings.Contains(stderr, "pearl daemon start") {
		t.Fatalf("stopped daemon code=%d out=%q stderr=%q", code, out, stderr)
	}
}

func TestAutonomousStatusArguments(t *testing.T) {
	for _, args := range [][]string{
		{"--status", "new goal"}, {"--status", "--max-jobs", "0"}, {"--status", "--workspace", "."},
		{"--status", "--latest", "--resume", "auto_1"}, {"--status", "--resume", " "}, {"--json"},
	} {
		out, stderr, code := captureUpdateOutput(t, func() int { return Run(append([]string{"autonomous"}, args...)) })
		if code == 0 || out != "" || !strings.Contains(stderr, "pearl autonomous --status") {
			t.Errorf("%v code=%d out=%q stderr=%q", args, code, out, stderr)
		}
	}
	for _, args := range [][]string{{"help"}, {"help", "autonomous"}} {
		out, stderr, code := captureUpdateOutput(t, func() int { return Run(args) })
		if code != 0 || stderr != "" || !strings.Contains(out, "pearl autonomous --status") {
			t.Errorf("%v code=%d out=%q stderr=%q", args, code, out, stderr)
		}
	}
}
