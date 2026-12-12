package resource

import (
	"context"
	"io"
	"math"
	"strings"
	"testing"
)

func TestHardeningUsageReaderFindsUsageInOversizedLine(t *testing.T) {
	huge := strings.Repeat("x", maxUsageLineBytes+1024)
	body := `data: {"type":"response.completed","response":{"output":[{"text":"` + huge + `"}],"usage":{"input_tokens":7,"output_tokens":5}}}` + "\n\ndata: [DONE]\n\n"
	var got []Usage
	reader := &UsageReader{Body: io.NopCloser(strings.NewReader(body)), Report: func(u Usage) error {
		got = append(got, u)
		return nil
	}}
	data, err := io.ReadAll(reader)
	if err != nil || len(data) != len(body) {
		t.Fatalf("read %d bytes, err %v", len(data), err)
	}
	if len(got) != 1 || got[0].Tokens != 12 {
		t.Fatalf("reports = %+v, want one report of 12 tokens", got)
	}
}

func TestHardeningUsageReaderDoesNotLatchEmptyOrIntermediateUsage(t *testing.T) {
	body := "data: {\"usage\":{\"total_tokens\":0}}\n\n" +
		"data: {\"usage\":{\"total_tokens\":3}}\n\n" +
		"data: {\"response\":{\"usage\":{\"total_tokens\":40,\"cost\":0.25}}}\n\n"
	var got []Usage
	reader := &UsageReader{Body: io.NopCloser(strings.NewReader(body)), Report: func(u Usage) error {
		got = append(got, u)
		return nil
	}}
	if _, err := io.ReadAll(reader); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Tokens != 40 || got[0].CostUSD != 0.25 {
		t.Fatalf("reports = %+v, want final usage only", got)
	}
}

func TestHardeningUsageReaderReportsOnCloseAfterInterruption(t *testing.T) {
	body := "data: {\"usage\":{\"total_tokens\":9}}\n\ndata: {\"delta\":\"partial"
	reports := 0
	reader := &UsageReader{Body: io.NopCloser(strings.NewReader(body)), Report: func(u Usage) error {
		reports++
		return nil
	}}
	buffer := make([]byte, strings.Index(body, "data: {\"delta"))
	if _, err := reader.Read(buffer); err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if reports != 1 {
		t.Fatalf("reports = %d, want 1", reports)
	}
}

func TestHardeningUsageReaderToleratesNilReport(t *testing.T) {
	reader := &UsageReader{Body: io.NopCloser(strings.NewReader("data: {\"usage\":{\"total_tokens\":10}}\n\n"))}
	if _, err := io.ReadAll(reader); err != nil {
		t.Fatal(err)
	}
}

func TestHardeningResponseUsageRejectsNegativeAndSaturatesOverflow(t *testing.T) {
	for _, field := range []string{"total_tokens", "input_tokens", "output_tokens", "prompt_tokens", "completion_tokens"} {
		if _, ok := ResponseUsage([]byte(`{"usage":{"` + field + `":-5}}`)); ok {
			t.Errorf("negative %s accepted", field)
		}
	}
	usage, ok := ResponseUsage([]byte(`{"usage":{"input_tokens":9223372036854775807,"output_tokens":10}}`))
	if !ok || usage.Tokens != math.MaxInt64 {
		t.Fatalf("overflow usage = %+v, %v", usage, ok)
	}
	if _, ok := ResponseUsage([]byte(`{"usage":{"total_tokens":1,"cost":-1}}`)); ok {
		t.Error("negative cost accepted")
	}
}

func TestHardeningProviderUsageTotalFailsClosed(t *testing.T) {
	if total := (ProviderUsage{Input: math.MaxInt64, Output: 1}).Total(); total != math.MaxInt64 {
		t.Fatalf("overflow total = %d", total)
	}
	for _, u := range []ProviderUsage{{Input: -1}, {Output: -1}, {CacheRead: -1}, {CacheWrite: -1}} {
		if u.Valid() {
			t.Errorf("%+v reported valid", u)
		}
		if err := Report(context.Background(), Usage{Tokens: u.Total()}); err == nil {
			t.Errorf("%+v total %d was accepted by Report", u, u.Total())
		}
	}
	if total := (ProviderUsage{Input: 1, Output: 2, CacheRead: 3, CacheWrite: 4}).Total(); total != 10 {
		t.Fatalf("total = %d", total)
	}
}
