package agent

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func FuzzChatGPTStreamParsing(f *testing.F) {
	f.Add("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"model\":\"gpt-5\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hello\"}]}]}}\n\n")
	f.Add("data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"call_id\":\"call-1\",\"name\":\"read_file\",\"arguments\":\"{\\\"path\\\":\\\"a.go\\\"}\"}}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n")
	f.Add("data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"message\":\"rate limited\"}}}\n\n")
	f.Add(": keepalive comment\n\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"thinking\"}\n\n")
	f.Add("data: {malformed json\n\n")
	f.Add("")

	f.Fuzz(func(t *testing.T, body string) {
		if len(body) > 1<<20 {
			return
		}
		configureTestChatGPT(t)
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})}
		msg, err := requestAgentCompletion(WithChatGPT(context.Background()), client, "account-model", nil, nil, nil)
		if err == nil && msg.Role != "assistant" {
			t.Fatalf("unexpected role %q on successful completion", msg.Role)
		}
	})
}
