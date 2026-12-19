package resource

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
)

const (
	// maxUsageLineBytes bounds how much of one SSE line is buffered for parsing.
	maxUsageLineBytes = 8 << 20
	// maxUsageCaptureBytes bounds the fallback capture of a "usage" object
	// found inside a line that exceeded maxUsageLineBytes.
	maxUsageCaptureBytes = 64 << 10
)

var usageKey = []byte(`"usage"`)

// ResponseUsage reads usage from Responses API stream events.
func ResponseUsage(line []byte) (Usage, bool) {
	// Most SSE lines are deltas or separators. A JSON usage key must start
	// with a quoted u, U or Unicode escape, even with case-insensitive matching.
	if !bytes.Contains(line, []byte(`"u`)) && !bytes.Contains(line, []byte(`"U`)) && !bytes.Contains(line, []byte(`"\u`)) {
		return Usage{}, false
	}
	line = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(line), []byte("data:")))
	var payload struct {
		Usage    *responseUsage `json:"usage"`
		Response *struct {
			Usage *responseUsage `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(line, &payload) != nil {
		return Usage{}, false
	}
	u := payload.Usage
	if payload.Response != nil && payload.Response.Usage != nil {
		u = payload.Response.Usage
	}
	if u == nil {
		return Usage{}, false
	}
	return u.usage()
}

type responseUsage struct {
	Total      int64   `json:"total_tokens"`
	Input      int64   `json:"input_tokens"`
	Output     int64   `json:"output_tokens"`
	Prompt     int64   `json:"prompt_tokens"`
	Completion int64   `json:"completion_tokens"`
	Cost       float64 `json:"cost"`
}

func (u *responseUsage) usage() (Usage, bool) {
	if u.Total < 0 || u.Input < 0 || u.Output < 0 || u.Prompt < 0 || u.Completion < 0 {
		return Usage{}, false
	}
	tokens := u.Total
	if tokens == 0 {
		tokens = saturatingSum(u.Input, u.Output, u.Prompt, u.Completion)
	}
	usage := Usage{Tokens: tokens, CostUSD: u.Cost}
	if !usage.Valid() {
		return Usage{}, false
	}
	return usage, true
}

// saturatingSum adds non-negative values, clamping at math.MaxInt64 so an
// oversized report always exhausts a budget instead of wrapping negative.
func saturatingSum(values ...int64) int64 {
	var total int64
	for _, v := range values {
		if v <= 0 {
			continue
		}
		if total > math.MaxInt64-v {
			return math.MaxInt64
		}
		total += v
	}
	return total
}

// addTokens sums non-negative token counts and reports false on overflow.
func addTokens(values ...int64) (int64, bool) {
	var total int64
	for _, v := range values {
		if v < 0 || total > math.MaxInt64-v {
			return 0, false
		}
		total += v
	}
	return total, true
}

// usageFromCapture decodes the object following a captured `"usage"` key.
func usageFromCapture(capture []byte) (Usage, bool) {
	rest := bytes.TrimPrefix(capture, usageKey)
	rest = bytes.TrimLeft(rest, " \t\r")
	if len(rest) == 0 || rest[0] != ':' {
		return Usage{}, false
	}
	var u responseUsage
	if json.NewDecoder(bytes.NewReader(rest[1:])).Decode(&u) != nil {
		return Usage{}, false
	}
	return u.usage()
}

// UsageReader preserves the upstream bytes while recording the final usage
// event. Large content lines are passed through without buffering them; if a
// line is too large to parse, the reader still scans it for a usage object.
// The latest non-empty usage is reported once, when the stream ends or closes.
type UsageReader struct {
	Body   io.ReadCloser
	Report func(Usage) error

	line     []byte
	skipping bool
	// Fallback state for oversized lines.
	tail      []byte
	capture   []byte
	capturing bool

	latest   Usage
	hasUsage bool
	reported bool
	failure  error
}

func (r *UsageReader) Read(p []byte) (int, error) {
	if r.failure != nil {
		return 0, r.failure
	}
	n, err := r.Body.Read(p)
	data := p[:n]
	for len(data) > 0 {
		index := bytes.IndexByte(data, '\n')
		part := data
		if index >= 0 {
			part = data[:index]
		}
		r.readLine(part, index >= 0)
		if index < 0 {
			break
		}
		data = data[index+1:]
	}
	if err == io.EOF {
		r.readLine(nil, true)
		r.report()
	}
	if r.failure != nil {
		err = r.failure
	}
	return n, err
}

func (r *UsageReader) readLine(part []byte, end bool) {
	size := len(r.line) + len(part)
	if !r.skipping && size > maxUsageLineBytes {
		r.skipping = true
		r.scanOversized(r.line)
		r.line = nil
	}
	if r.skipping {
		r.scanOversized(part)
		if !end {
			return
		}
		if r.capturing {
			if usage, ok := usageFromCapture(r.capture); ok {
				r.record(usage)
			}
		}
		r.skipping = false
		r.tail = r.tail[:0]
		r.capture = r.capture[:0]
		r.capturing = false
		return
	}

	// Parse complete lines in the caller's buffer. Only fragments crossing
	// reads need owned storage, and a large line shouldn't pin it until EOF.
	if !end || len(r.line) != 0 {
		if size > cap(r.line) {
			// Grow geometrically within the line limit. The last fragment
			// already tells us the exact size, even for a large event.
			capacity := size
			if !end {
				capacity = min(maxUsageLineBytes, max(size, 2*cap(r.line)))
			}
			line := make([]byte, len(r.line), capacity)
			copy(line, r.line)
			r.line = line
		}
		r.line = append(r.line, part...)
		if !end {
			return
		}
		part = r.line
	}
	if usage, ok := ResponseUsage(part); ok {
		r.record(usage)
	}
	r.line = r.line[:0]
	if cap(r.line) > maxUsageCaptureBytes {
		r.line = nil
	}
}

// scanOversized looks for `"usage"` in a line too large to buffer, retaining a
// bounded capture starting at the most recent occurrence.
func (r *UsageReader) scanOversized(part []byte) {
	if len(part) == 0 {
		return
	}
	// A split key can only span the last and first len(key)-1 bytes. Search
	// the rest in place, including when part is the entire buffered line.
	keep := len(usageKey) - 1
	boundary := append(r.tail, part[:min(keep, len(part))]...)
	if i := bytes.LastIndex(part, usageKey); i >= 0 {
		r.capture = r.capture[:0]
		part = part[i:]
		r.capturing = true
	} else if i := bytes.LastIndex(boundary, usageKey); i >= 0 {
		r.capture = append(r.capture[:0], r.tail[i:]...)
		r.capturing = true
	}
	if r.capturing {
		room := maxUsageCaptureBytes - len(r.capture)
		r.capture = append(r.capture, part[:min(room, len(part))]...)
	}
	if len(part) < keep {
		part = boundary
	}
	r.tail = append(boundary[:0], part[max(0, len(part)-keep):]...)
}

// record keeps the latest meaningful usage. Empty usage events do not replace
// an earlier report, and nothing is reported until the stream ends.
func (r *UsageReader) record(usage Usage) {
	if usage.Tokens == 0 && usage.CostUSD == 0 {
		return
	}
	r.latest = usage
	r.hasUsage = true
}

func (r *UsageReader) report() {
	if r.reported || !r.hasUsage {
		return
	}
	r.reported = true
	if r.Report != nil {
		if err := r.Report(r.latest); err != nil && r.failure == nil {
			r.failure = err
		}
	}
}

// Close reports any usage seen before an interrupted stream, then closes Body.
func (r *UsageReader) Close() error {
	r.readLine(nil, true)
	r.report()
	return r.Body.Close()
}
