package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type agentErrorPayload struct {
	Error struct {
		Message  string `json:"message"`
		Code     any    `json:"code"`
		Metadata struct {
			Headers map[string]string `json:"headers"`
		} `json:"metadata"`
	} `json:"error"`
}

func formatAgentError(data string) string {
	payload, prefixCode, ok := parseAgentErrorPayload(data)
	if !ok {
		return data
	}
	message := strings.TrimSpace(payload.Error.Message)
	code := payload.Error.Code
	if errorStatusCode(code) == 0 && prefixCode != 0 {
		code = float64(prefixCode)
	}
	headers := payload.Error.Metadata.Headers
	if isRateLimited(code, message) {
		if reset := rateLimitResetTime(lookupHeader(headers, "X-RateLimit-Reset")); !reset.IsZero() {
			message = appendErrorSentence(message, fmt.Sprintf("Resets %s.", reset.Local().Format("January 2 3:04pm MST")))
		} else if retry := formatRetryAfter(lookupHeader(headers, "Retry-After")); retry != "" {
			message = appendErrorSentence(message, retry)
		}
		message = appendErrorSentence(message, `Run "pearl usage" to check plan limits.`)
	} else if isAuthError(code, message) {
		message = appendErrorSentence(message, `Run "pearl auth status" or "pearl auth login" to reconnect.`)
	}
	return message
}

func parseAgentErrorPayload(data string) (agentErrorPayload, int, bool) {
	var payload agentErrorPayload
	trimmed := strings.TrimSpace(data)
	if err := json.Unmarshal([]byte(trimmed), &payload); err == nil &&
		strings.TrimSpace(payload.Error.Message) != "" {
		return payload, 0, true
	}
	index := strings.IndexByte(trimmed, '{')
	if index <= 0 {
		return agentErrorPayload{}, 0, false
	}
	if err := json.Unmarshal([]byte(trimmed[index:]), &payload); err != nil ||
		strings.TrimSpace(payload.Error.Message) == "" {
		return agentErrorPayload{}, 0, false
	}
	return payload, parsePrefixHTTPStatus(trimmed[:index]), true
}

func parsePrefixHTTPStatus(prefix string) int {
	for _, field := range strings.Fields(prefix) {
		token := strings.Trim(field, ":;,()[]")
		if len(token) != 3 {
			continue
		}
		code, err := strconv.Atoi(token)
		if err == nil && code >= 400 && code <= 599 {
			return code
		}
	}
	return 0
}

func errorStatusCode(code any) int {
	switch value := code.(type) {
	case float64:
		return int(value)
	case int:
		return value
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(value))
		if err == nil {
			return parsed
		}
	}
	return 0
}

func isRateLimited(code any, message string) bool {
	if errorStatusCode(code) == http.StatusTooManyRequests {
		return true
	}
	lower := strings.ToLower(message)
	return strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many requests")
}

func isAuthError(code any, message string) bool {
	status := errorStatusCode(code)
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return true
	}
	lower := strings.ToLower(message)
	return strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "invalid api key") ||
		strings.Contains(lower, "authentication") ||
		strings.Contains(lower, "token expired") ||
		strings.Contains(lower, "session expired")
}

func lookupHeader(headers map[string]string, name string) string {
	if value, ok := headers[name]; ok {
		return value
	}
	for key, value := range headers {
		if strings.EqualFold(key, name) {
			return value
		}
	}
	return ""
}

func rateLimitResetTime(value string) time.Time {
	timestamp, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || timestamp <= 0 {
		return time.Time{}
	}
	// Values below 1e11 are Unix seconds (valid past year 5000); larger values are Unix milliseconds.
	const unixSecondsThreshold = 100_000_000_000
	if timestamp < unixSecondsThreshold {
		return time.Unix(timestamp, 0)
	}
	return time.Unix(timestamp/1000, (timestamp%1000)*int64(time.Millisecond))
}

func formatRetryAfter(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	if seconds, err := strconv.ParseInt(trimmed, 10, 64); err == nil && seconds > 0 {
		return fmt.Sprintf("Retry after %s.", formatRetryDuration(seconds))
	}
	if when, err := http.ParseTime(trimmed); err == nil {
		return fmt.Sprintf("Resets %s.", when.Local().Format("January 2 3:04pm MST"))
	}
	return ""
}

func formatRetryDuration(seconds int64) string {
	switch {
	case seconds < 60:
		return fmt.Sprintf("%ds", seconds)
	case seconds < 3600:
		minutes := seconds / 60
		rem := seconds % 60
		if rem == 0 {
			return fmt.Sprintf("%dm", minutes)
		}
		return fmt.Sprintf("%dm %ds", minutes, rem)
	default:
		hours := seconds / 3600
		minutes := (seconds % 3600) / 60
		if minutes == 0 {
			return fmt.Sprintf("%dh", hours)
		}
		return fmt.Sprintf("%dh %dm", hours, minutes)
	}
}

func appendErrorSentence(base, addition string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		return addition
	}
	last := base[len(base)-1]
	if last != '.' && last != '!' && last != '?' {
		base += "."
	}
	return base + " " + addition
}
