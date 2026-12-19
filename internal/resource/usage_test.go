package resource

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

func TestRequestPoolIsSharedAndChecksBudgetAfterWaiting(t *testing.T) {
	pool := WithConcurrency(context.Background(), 1)
	release, err := Acquire(pool)
	if err != nil {
		t.Fatal(err)
	}
	var exhausted atomic.Bool
	waiting := WithBudget(pool, func(context.Context) error {
		if exhausted.Load() {
			return ErrBudgetExceeded
		}
		return nil
	}, nil)
	done := make(chan error, 1)
	go func() {
		release, err := Acquire(waiting)
		if err == nil {
			release()
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("second request passed occupied slot: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	exhausted.Store(true)
	release()
	select {
	case err := <-done:
		if !errors.Is(err, ErrBudgetExceeded) {
			t.Fatalf("waiting request: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("request stuck")
	}
	// Cancellation does not consume a slot.
	release, err = Acquire(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(pool)
	cancel()
	if _, err := Acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}

func TestUsageReaderPreservesBytesAndReportsOnce(t *testing.T) {
	for _, line := range []string{
		`{"usage":{"total_tokens":12,"cost":0.5}}`,
		`{"response":{"usage":{"input_tokens":10,"output_tokens":2,"cost":0.5}}}`,
	} {
		t.Run(line, func(t *testing.T) {
			body := "data: {\"delta\":\"text\"}\n\ndata: " + line + "\n\ndata: [DONE]\n\n"
			reports := 0
			reader := &UsageReader{Body: io.NopCloser(strings.NewReader(body)), Report: func(u Usage) error {
				reports++
				if u.Tokens != 12 || u.CostUSD != 0.5 {
					t.Fatalf("usage: %+v", u)
				}
				return nil
			}}
			data, err := io.ReadAll(reader)
			if err != nil || string(data) != body || reports != 1 {
				t.Fatalf("read %q, %v, %d reports", data, err, reports)
			}
		})
	}
}

func TestUsageReaderReturnsBudgetError(t *testing.T) {
	reader := &UsageReader{Body: io.NopCloser(strings.NewReader("data: {\"usage\":{\"total_tokens\":10}}\n\n")), Report: func(Usage) error { return ErrBudgetExceeded }}
	if _, err := io.ReadAll(reader); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("error: %v", err)
	}
}

func TestUsageReaderFragmentedKeysAndFinalLine(t *testing.T) {
	body := `data: {"Usage":{"total_tokens":3}}` + "\r\n" +
		`data: {"response":{"\u0075sage":{"total_tokens":12,"cost":0.5}}}` + "\n" +
		`data: {"item":{"usage":{"total_tokens":999}}}`
	var got []Usage
	reader := &UsageReader{
		Body: io.NopCloser(iotest.OneByteReader(strings.NewReader(body))),
		Report: func(u Usage) error {
			got = append(got, u)
			return nil
		},
	}
	data, err := io.ReadAll(reader)
	if err != nil || string(data) != body {
		t.Fatalf("read %q, err = %v", data, err)
	}
	if err := reader.Close(); err != nil || len(got) != 1 || got[0] != (Usage{Tokens: 12, CostUSD: 0.5}) {
		t.Fatalf("reports = %+v, err = %v", got, err)
	}
}

func TestUsageReaderReleasesLargeLineStorage(t *testing.T) {
	var reader UsageReader
	block := bytes.Repeat([]byte("x"), 32<<10)
	for range 4 {
		reader.readLine(block, false)
	}
	reader.readLine(nil, true)
	if cap(reader.line) > maxUsageCaptureBytes {
		t.Fatalf("kept %d bytes after a large line", cap(reader.line))
	}
	for range maxUsageLineBytes / len(block) {
		reader.readLine(block, false)
	}
	reader.readLine([]byte(`"us`), false)
	if cap(reader.line) != 0 {
		t.Fatalf("kept %d bytes while scanning an oversized line", cap(reader.line))
	}
	for _, c := range []byte(`age":{"total_tokens":12}`) {
		reader.readLine([]byte{c}, false)
	}
	reader.readLine(nil, true)
	if !reader.hasUsage || reader.latest.Tokens != 12 {
		t.Fatalf("split key yielded usage %+v", reader.latest)
	}
}

func TestOversizedUsageKeepsLastMatchAcrossReads(t *testing.T) {
	const line = `"usage":{"total_tokens":3},"usage":{"total_tokens":12}`
	for split := range len(line) {
		reader := UsageReader{skipping: true}
		reader.readLine([]byte(line[:split]), false)
		reader.readLine([]byte(line[split:]), true)
		if !reader.hasUsage || reader.latest.Tokens != 12 {
			t.Fatalf("split at %d yielded usage %+v", split, reader.latest)
		}
	}
}

func BenchmarkUsageReader(b *testing.B) {
	const final = `"usage":{"total_tokens":12,"cost":0.5}}` + "\n\n"
	for _, tc := range []struct{ name, body string }{
		{"Deltas", strings.Repeat("data: {\"type\":\"response.output_text.delta\",\"delta\":\"word\"}\n\n", 4096) + "data: {" + final},
		{"Large", `data: {"output":"` + strings.Repeat("x", 2<<20) + `",` + final},
		{"Oversized", `data: {"output":"` + strings.Repeat("x", maxUsageLineBytes+1024) + `",` + final},
	} {
		b.Run(tc.name, func(b *testing.B) {
			// Match the proxy's read size and reuse the caller's buffer.
			buf := make([]byte, 32<<10)
			var retained int
			b.SetBytes(int64(len(tc.body)))
			b.ReportAllocs()
			for b.Loop() {
				var got Usage
				reader := &UsageReader{Body: io.NopCloser(strings.NewReader(tc.body)), Report: func(u Usage) error {
					got = u
					return nil
				}}
				for {
					_, err := reader.Read(buf)
					if err == io.EOF {
						break
					}
					if err != nil {
						b.Fatal(err)
					}
				}
				if got != (Usage{Tokens: 12, CostUSD: 0.5}) {
					b.Fatalf("got usage %+v", got)
				}
				retained = cap(reader.line) + cap(reader.capture) + cap(reader.tail)
			}
			b.ReportMetric(float64(retained), "retained-B/op")
		})
	}
}
