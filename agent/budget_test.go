package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/August-H/pearl-cli/internal/resource"
)

func TestChatGPTUsageStopsToolExecutionAndFurtherRequests(t *testing.T) {
	configureTestChatGPT(t)
	calls, executed, reports := 0, 0, 0
	original := sharedAgentHTTPClient
	sharedAgentHTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		stream := `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call-1","namespace":"pearl","name":"noop","arguments":"{}"}}` + "\n\n" +
			`data: {"type":"response.completed","response":{"status":"completed","model":"account-model","output":[],"usage":{"input_tokens":8,"output_tokens":2,"total_tokens":10}}}` + "\n\n"
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(stream))}, nil
	})}
	t.Cleanup(func() { sharedAgentHTTPClient = original })
	exhausted := false
	ctx := resource.WithBudget(context.Background(), func(context.Context) error {
		if exhausted {
			return resource.ErrBudgetExceeded
		}
		return nil
	}, func(_ context.Context, u resource.Usage) error {
		reports++
		if u.Tokens != 10 {
			t.Fatalf("usage %+v", u)
		}
		exhausted = true
		return resource.ErrBudgetExceeded
	})
	_, err := Run(ctx, "work", RunOptions{WorkspaceRoot: t.TempDir(), OnlyTools: true, Tools: []Tool{{Name: "noop", Description: "noop", Parameters: map[string]any{"type": "object"}, Execute: func(context.Context, json.RawMessage) (any, error) { executed++; return "ok", nil }}}})
	if !errors.Is(err, resource.ErrBudgetExceeded) || calls != 1 || executed != 0 || reports != 1 {
		t.Fatalf("err=%v requests=%d tools=%d reports=%d", err, calls, executed, reports)
	}
	_, err = requestAgentCompletion(WithChatGPT(ctx), sharedAgentHTTPClient, "account-model", nil, nil, nil)
	if !errors.Is(err, resource.ErrBudgetExceeded) || calls != 1 {
		t.Fatalf("request bypassed budget: %v, %d calls", err, calls)
	}
}
