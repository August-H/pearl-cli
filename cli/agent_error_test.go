package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
)

func TestFormatAgentErrorHumanizesRateLimitJSON(t *testing.T) {
	payload := `{"error":{"message":"Rate limit exceeded: daily limit reached","code":429,"metadata":{"headers":{"X-RateLimit-Limit":"50","X-RateLimit-Remaining":"0","X-RateLimit-Reset":"1786320000000"}}}}`
	message := formatAgentError(payload)
	if strings.Contains(message, "{") || !strings.Contains(message, "Rate limit exceeded") {
		t.Fatalf("formatAgentError() = %q", message)
	}
	wantReset := time.Unix(1786320000000/1000, 0).Local().Format("January 2 3:04pm MST")
	if !strings.Contains(message, "Resets "+wantReset) {
		t.Fatalf("formatAgentError() = %q, want reset time %q", message, wantReset)
	}
	if !strings.Contains(message, `Run "pearl usage"`) {
		t.Fatalf("formatAgentError() = %q, want usage hint", message)
	}
}

func TestFormatAgentErrorHandlesUnixSecondsRetryAfterPrefixedJSONAndAuthHints(t *testing.T) {
	// Unix seconds (10 digits) must not be treated as milliseconds (1970).
	unixSecondsPayload := `{"error":{"message":"Rate limit exceeded","code":429,"metadata":{"headers":{"x-ratelimit-reset":"1786320000"}}}}`
	gotSeconds := formatAgentError(unixSecondsPayload)
	wantReset := time.Unix(1786320000, 0).Local().Format("January 2 3:04pm MST")
	if !strings.Contains(gotSeconds, "Resets "+wantReset) || strings.Contains(gotSeconds, "1970") {
		t.Fatalf("unix seconds reset = %q, want %q", gotSeconds, wantReset)
	}

	// Retry-After in seconds and prefixed JSON payload.
	prefixedRetry := `HTTP 429: {"error":{"message":"Too many requests","metadata":{"headers":{"Retry-After":"90"}}}}`
	gotRetry := formatAgentError(prefixedRetry)
	if strings.Contains(gotRetry, "{") || !strings.Contains(gotRetry, "Retry after 1m 30s.") || !strings.Contains(gotRetry, `Run "pearl usage"`) {
		t.Fatalf("prefixed Retry-After = %q", gotRetry)
	}

	// Parenthesized HTTP status prefix without explicit JSON code.
	parenPrefixed := `OpenRouter (429): {"error":{"message":"Quota exceeded"}}`
	gotParen := formatAgentError(parenPrefixed)
	if strings.Contains(gotParen, "{") || !strings.Contains(gotParen, "Quota exceeded") || !strings.Contains(gotParen, `Run "pearl usage"`) {
		t.Fatalf("parenthesized prefix = %q", gotParen)
	}

	// Structured 401/403 auth errors get reconnect hint.
	for _, payload := range []string{
		`{"error":{"message":"Invalid API key","code":401}}`,
		`HTTP 403: {"error":{"message":"Access forbidden"}}`,
	} {
		gotAuth := formatAgentError(payload)
		if strings.Contains(gotAuth, "{") ||
			!strings.Contains(gotAuth, `pearl auth status`) ||
			!strings.Contains(gotAuth, `pearl auth login`) {
			t.Fatalf("auth error(%q) = %q", payload, gotAuth)
		}
	}
}

func TestFormatAgentErrorPassesThroughPlainTextAndOtherJSON(t *testing.T) {
	for _, data := range []string{
		"agent could not start",
		`{"error":{"message":"","code":500}}`,
		`{"other":"shape"}`,
	} {
		if got := formatAgentError(data); got != data {
			t.Fatalf("formatAgentError(%q) = %q", data, got)
		}
	}
}

func TestJobBoardTextTruncatesWithoutSplittingRunes(t *testing.T) {
	prompt := strings.Repeat("データ", 30)
	truncated := jobBoardText(prompt)
	if len([]rune(truncated)) != 60 {
		t.Fatalf("jobBoardText() rune count = %d, want 60", len([]rune(truncated)))
	}
	if !strings.HasSuffix(truncated, "...") {
		t.Fatalf("jobBoardText() = %q, want ellipsis suffix", truncated)
	}
	if short := jobBoardText("short prompt"); short != "short prompt" {
		t.Fatalf("jobBoardText(short) = %q", short)
	}
}

func TestJobViewDurationExcludesWaitingForInputTime(t *testing.T) {
	started := time.Date(2026, time.August, 21, 9, 0, 0, 0, time.UTC)
	finished := started.Add(100 * time.Second)
	job := store.Job{
		Status:     store.JobCompleted,
		StartedAt:  &started,
		FinishedAt: &finished,
	}
	statusEvents := []store.Event{
		{Type: "status", Data: store.JobQueued, CreatedAt: started.Add(-time.Second)},
		{Type: "status", Data: store.JobRunning, CreatedAt: started},
		{Type: "status", Data: store.JobWaitingInput, CreatedAt: started.Add(10 * time.Second)},
		{Type: "status", Data: store.JobQueued, CreatedAt: started.Add(90 * time.Second)},
		{Type: "status", Data: store.JobRunning, CreatedAt: started.Add(91 * time.Second)},
		{Type: "status", Data: store.JobCompleted, CreatedAt: finished},
	}
	if got, want := jobViewDuration(job, statusEvents), "20s"; got != want {
		t.Fatalf("jobViewDuration() = %q, want %q", got, want)
	}

	waiting := store.Job{Status: store.JobWaitingInput, StartedAt: &started}
	stillPaused := statusEvents[:3]
	if got := jobViewDuration(waiting, stillPaused); got != "10s" {
		t.Fatalf("waiting duration = %q, want 10s excluding the open pause", got)
	}
}
