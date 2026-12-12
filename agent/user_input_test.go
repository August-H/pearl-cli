package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

type userInputCheckpoint struct {
	response          string
	responseAvailable bool
	transcript        []byte
	toolResult        []byte
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Header.Get("Content-Encoding") == "zstd" {
		decoder, err := zstd.NewReader(request.Body)
		if err != nil {
			return nil, err
		}
		defer decoder.Close()
		request = request.Clone(request.Context())
		request.Body = decoder.IOReadCloser()
	}
	return f(request)
}

func (s *userInputCheckpoint) LoadTranscript(context.Context, string) ([]byte, error) {
	return s.transcript, nil
}

func (s *userInputCheckpoint) SaveTranscript(_ context.Context, _ string, transcript []byte) error {
	s.transcript = append([]byte(nil), transcript...)
	return nil
}

func (s *userInputCheckpoint) LoadUserInputResponse(
	_ context.Context,
	_, _ string,
) (string, bool, error) {
	return s.response, s.responseAvailable, nil
}

func (s *userInputCheckpoint) LoadToolResult(
	_ context.Context,
	_, _ string,
) ([]byte, bool, error) {
	if s.toolResult == nil {
		return nil, false, nil
	}
	return s.toolResult, true, nil
}

func (s *userInputCheckpoint) SaveToolResult(
	_ context.Context,
	_, _, _, _ string,
	result []byte,
) error {
	s.toolResult = append([]byte(nil), result...)
	return nil
}

func TestRequestUserInputPausesAndResumesPendingTranscript(t *testing.T) {
	call := agentToolCall{ID: "call-input", Type: "function"}
	call.Function.Name = requestUserInputTool
	call.Function.Arguments = `{"question":"Which deployment region should I use?"}`
	state := &userInputCheckpoint{}
	options := RunOptions{JobID: "job-1", State: state}

	_, err := executeAgentTool(context.Background(), call, options, t.TempDir(), 1<<20)
	var inputRequired *UserInputRequiredError
	if !errors.As(err, &inputRequired) {
		t.Fatalf("request error = %v, want UserInputRequiredError", err)
	}
	if inputRequired.ToolCallID != call.ID || inputRequired.Question != "Which deployment region should I use?" {
		t.Fatalf("input request = %#v", inputRequired)
	}
	if state.toolResult != nil {
		t.Fatal("input tool result was saved before the user responded")
	}

	state.response = "Use us-west-2"
	state.responseAvailable = true
	messages := []agentMessage{
		{Role: "user", Content: "Deploy the service"},
		{Role: "assistant", Content: "I need one decision.", ToolCalls: []agentToolCall{call}},
	}
	completed, err := completePendingToolCalls(
		context.Background(), messages, options, t.TempDir(), 1<<20,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(completed) != 3 || completed[0].Content != "Deploy the service" || completed[1].ToolCalls[0].ID != call.ID {
		t.Fatalf("completed transcript lost prior context: %#v", completed)
	}
	if completed[2].Role != "tool" || completed[2].ToolCallID != call.ID ||
		!strings.Contains(completed[2].Content, "Use us-west-2") {
		t.Fatalf("user response tool message = %#v", completed[2])
	}
	var persisted []agentMessage
	if err := json.Unmarshal(state.transcript, &persisted); err != nil {
		t.Fatalf("decode persisted transcript: %v", err)
	}
	if len(persisted) != 3 || persisted[0].Content != "Deploy the service" ||
		!strings.Contains(persisted[2].Content, "Use us-west-2") {
		t.Fatalf("persisted resumed transcript = %#v", persisted)
	}
}

func TestRunSendsPriorContextAndUserResponseAfterResume(t *testing.T) {
	call := agentToolCall{ID: "call-input", Type: "function"}
	call.Function.Name = requestUserInputTool
	call.Function.Arguments = `{"question":"Which deployment region should I use?"}`
	initialMessages := []agentMessage{
		{Role: "user", Content: "Deploy the service"},
		{Role: "assistant", Content: "I need one decision.", ToolCalls: []agentToolCall{call}},
	}
	transcript, err := json.Marshal(initialMessages)
	if err != nil {
		t.Fatal(err)
	}
	state := &userInputCheckpoint{
		response:          "Use us-west-2",
		responseAvailable: true,
		transcript:        transcript,
	}

	configureTestChatGPT(t)

	var received []map[string]any
	originalClient := sharedAgentHTTPClient
	sharedAgentHTTPClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		var payload struct {
			Input []map[string]any `json:"input"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			return nil, err
		}
		received = payload.Input
		return streamingResponse(request, "deployment resumed"), nil
	})}
	t.Cleanup(func() { sharedAgentHTTPClient = originalClient })

	result, err := Run(context.Background(), "Deploy the service", RunOptions{
		JobID:         "job-1",
		WorkspaceRoot: t.TempDir(),
		State:         state,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result != "deployment resumed" {
		t.Fatalf("result = %q", result)
	}
	encodedReceived, _ := json.Marshal(received)
	if len(received) < 3 || !strings.Contains(string(encodedReceived), "Deploy the service") ||
		!strings.Contains(string(encodedReceived), "Use us-west-2") {
		t.Fatalf("resumed request messages = %s", encodedReceived)
	}
}

func TestRunContinuesAFinishedConversationWithAFollowUp(t *testing.T) {
	transcript, _ := json.Marshal([]agentMessage{
		{Role: "user", Content: "Write the docs"},
		{Role: "assistant", Content: "Docs written."},
	})
	state := &userInputCheckpoint{transcript: transcript}
	configureTestChatGPT(t)
	var received []map[string]any
	originalClient := sharedAgentHTTPClient
	sharedAgentHTTPClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		var payload struct {
			Input []map[string]any `json:"input"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			return nil, err
		}
		received = payload.Input
		return streamingResponse(request, "Added examples."), nil
	})}
	t.Cleanup(func() { sharedAgentHTTPClient = originalClient })

	saved := 0
	result, err := Run(context.Background(), "Write the docs", RunOptions{
		JobID: "job-1", WorkspaceRoot: t.TempDir(), State: state,
		FollowUp:      "Add examples too",
		FollowUpSaved: func() error { saved++; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if result != "Added examples." || saved != 1 {
		t.Fatalf("result = %q, saved = %d", result, saved)
	}
	if len(received) != 3 || received[1]["content"] != "Docs written." ||
		received[2]["role"] != "user" || received[2]["content"] != "Add examples too" {
		t.Fatalf("follow-up request messages = %#v", received)
	}
}
