package openrouter_request

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func FuzzOpenRouterStreamParsing(f *testing.F) {
	f.Add("data: {\"choices\":[{\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	f.Add("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{\\\"path\\\":\\\"a.go\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
	f.Add("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3,\"total_tokens\":8,\"cost\":0.001}}\n\ndata: [DONE]\n\n")
	f.Add("data: {\"error\":{\"code\":429,\"message\":\"rate limited\"}}\n\n")
	f.Add(": keepalive comment\n\ndata: {\"choices\":[{\"delta\":{\"reasoning\":\"thinking\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	f.Add("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
	f.Add("data: {malformed json\n\n")
	f.Add("")

	f.Fuzz(func(t *testing.T, body string) {
		if len(body) > 1<<20 {
			return
		}
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})}
		msg, err := requestAgentCompletion(context.Background(), client, "dummy", "dummy", nil, nil, nil)
		if err == nil && msg.Role != "assistant" {
			t.Fatalf("unexpected role %q on successful completion", msg.Role)
		}
	})
}
