package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestJobViewFallsBackToOlderDaemonJSON(t *testing.T) {
	var details jobDetails
	details.Job.ID = "legacy"
	details.Transcript = []byte(`[{"role":"assistant","content":"saved message"}]`)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/v1/jobs/legacy/details" || request.URL.Query().Get("view") != "stream" {
			t.Errorf("unexpected request: %s", request.URL)
		}
		_ = json.NewEncoder(writer).Encode(details)
	}))
	defer server.Close()
	client := &daemonClient{http: &http.Client{Transport: testDaemonTransport{server: server.URL}}}
	want, err := buildJobViewSections(details)
	if err != nil {
		t.Fatal(err)
	}
	got, sections, err := client.jobView(t.Context(), details.Job.ID)
	if err != nil || got.Job.ID != details.Job.ID || !reflect.DeepEqual(sections, want) {
		t.Fatalf("legacy job view: %+v, %v", sections, err)
	}
}

func TestJobViewStreamMatchesFullDetails(t *testing.T) {
	client := startTestDaemon(t, jobDetailsRunner{})
	job, err := client.submitNamed(t.Context(), "streamed", "update the docs", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.startJob(t.Context(), job.ID); err != nil {
		t.Fatal(err)
	}
	waitForTestJobStatus(t, client, job.ID, "completed")
	full, err := client.jobDetails(t.Context(), job.ID)
	if err != nil || len(full.Transcript) == 0 {
		t.Fatalf("full transcript unavailable: %v", err)
	}
	want, err := buildJobViewSections(full)
	if err != nil {
		t.Fatal(err)
	}
	metadata, sections, err := client.jobView(t.Context(), job.ID)
	if err != nil || metadata.Transcript != nil || !reflect.DeepEqual(sections, want) {
		t.Fatalf("streamed sections: %+v, %v", sections, err)
	}
}

func TestDaemonSnapshotRevalidation(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		tag := request.Header.Get("If-None-Match")
		switch requests.Add(1) {
		case 1:
			writer.Header().Set("ETag", `W/"one"`)
			fmt.Fprint(writer, `[{"id":"first"}]`)
		case 2:
			if tag != "" {
				t.Error("reused a job validator for the archive")
			}
			fmt.Fprint(writer, `[]`)
		case 3:
			if tag != `W/"one"` {
				t.Errorf("unexpected tag: %q", tag)
			}
			writer.WriteHeader(http.StatusNotModified)
		case 4:
			writer.Header().Set("ETag", `W/"two"`)
			fmt.Fprint(writer, `[{"id":"second"}]`)
		case 5:
			if tag != `W/"two"` {
				t.Errorf("stale tag: %q", tag)
			}
			http.Error(writer, "unavailable", http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	client := &daemonClient{http: &http.Client{Transport: testDaemonTransport{server: server.URL}}}
	jobs, err := client.jobs(t.Context())
	if err != nil || len(jobs) != 1 || jobs[0].ID != "first" {
		t.Fatalf("initial jobs: %+v, %v", jobs, err)
	}
	jobs[0].ID = "edited locally"
	if _, err := client.archivedJobs(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"first", "second"} {
		jobs, err := client.jobs(t.Context())
		if err != nil || len(jobs) != 1 || jobs[0].ID != want {
			t.Fatalf("jobs: %+v, %v; want %s", jobs, err, want)
		}
	}
	if _, err := client.jobs(t.Context()); err == nil {
		t.Fatal("cache masked a daemon failure")
	}
}

func TestOversizedDaemonSnapshotIsNotTruncatedOrCached(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("ETag", `"large"`)
		fmt.Fprintf(writer, `[{"prompt":"%s"}]`, strings.Repeat("a", maxSnapshotBytes+1))
	}))
	defer server.Close()
	client := &daemonClient{http: &http.Client{Transport: testDaemonTransport{server: server.URL}}}
	jobs, err := client.archivedJobs(t.Context())
	if err != nil || len(jobs) != 1 || len(jobs[0].Prompt) != maxSnapshotBytes+1 || client.snapshot("/v1/archive?view=summary").tag != "" {
		t.Fatalf("oversized response mishandled: %v", err)
	}
}

func TestWaitForDaemonStartRetriesUntilReady(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/status" {
			t.Errorf("unexpected readiness path: %s", r.URL.Path)
		}
		if requests.Add(1) < 4 {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":"starting"}`)
			return
		}
		fmt.Fprint(w, `{"status":"running"}`)
	}))
	defer server.Close()
	client := &daemonClient{http: &http.Client{Transport: testDaemonTransport{server: server.URL}}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := waitForDaemonStart(ctx, client); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 4 {
		t.Fatalf("status requests = %d, want 4", requests.Load())
	}
}

func TestWaitForDaemonStartCancelsInFlightRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	defer server.Close()
	client := &daemonClient{http: &http.Client{Transport: testDaemonTransport{server: server.URL}}}
	if err := waitForDaemonStart(ctx, client); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait error = %v, want cancellation", err)
	}
}

func TestWaitForDaemonStartHonorsExpiredDeadline(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	// No HTTP client is needed: an expired deadline must prevent the request.
	if err := waitForDaemonStart(ctx, &daemonClient{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait error = %v, want deadline exceeded", err)
	}
}

type testDaemonTransport struct {
	server string
}

func (transport testDaemonTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.URL.Scheme = "http"
	request.URL.Host = transport.server[len("http://"):]
	return http.DefaultTransport.RoundTrip(request)
}

func TestDaemonHelpTypoSuggestionsAndTrailingArgs(t *testing.T) {
	stdout, stderr, code := captureUpdateOutput(t, func() int { return Run([]string{"daemon", "help"}) })
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Usage: pearl daemon <command>") || !strings.Contains(stdout, "Start the daemon in the background") {
		t.Fatalf("daemon help: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	stdout, stderr, code = captureUpdateOutput(t, func() int { return Run([]string{"daemon", "help", "start"}) })
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Usage: pearl daemon start") || !strings.Contains(stdout, "Start the daemon in the background") {
		t.Fatalf("daemon help start: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	stdout, stderr, code = captureUpdateOutput(t, func() int { return Run([]string{"daemon", "stauts"}) })
	if code != 2 || stdout != "" || !strings.Contains(stderr, `Did you mean "pearl daemon status"?`) {
		t.Fatalf("daemon typo: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	stdout, stderr, code = captureUpdateOutput(t, func() int { return Run([]string{"daemon", "status", "extra"}) })
	if code != 2 || stdout != "" || !strings.Contains(stderr, `Unexpected argument "extra"`) {
		t.Fatalf("daemon trailing arg: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestStopDaemonWaitsUntilDaemonExits(t *testing.T) {
	var stopped atomic.Bool
	var statusChecks atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/status":
			if stopped.Load() && statusChecks.Add(1) >= 2 {
				http.Error(w, "gone", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"status":"running"}`)
		case "/v1/shutdown":
			stopped.Store(true)
			fmt.Fprint(w, `{"status":"stopping"}`)
		}
	}))
	defer server.Close()
	client := &daemonClient{http: &http.Client{Transport: testDaemonTransport{server: server.URL}}}
	stdout, stderr, code := captureUpdateOutput(t, func() int {
		return stopDaemonWithClient(client, 2*time.Second)
	})
	if code != 0 || stderr != "" || strings.TrimSpace(stdout) != "Pearl daemon stopped" {
		t.Fatalf("stopDaemonWithClient: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestDaemonStatusFormattingAndStoppedHint(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	stdout, _, code := captureUpdateOutput(t, printDaemonStatus)
	if code != 1 || !strings.Contains(stdout, "Pearl daemon is stopped") || !strings.Contains(stdout, `Run "pearl daemon start"`) {
		t.Fatalf("stopped status: code=%d stdout=%q", code, stdout)
	}

	var output bytes.Buffer
	status := map[string]any{
		"resources": map[string]any{
			"limits": map[string]any{"max_concurrency": float64(2)},
			"usage":  map[string]any{"tokens": float64(12450), "cost_usd": float64(0)},
		},
		"queued_jobs": float64(1),
	}
	writeDaemonStatus(&output, status, []string{"job-42"}, 1, nil)
	got := output.String()
	for _, want := range []string{
		"Recorded usage: 12,450 tokens\n",
		"Waiting for input: job-42\n",
		`Run "pearl respond job-42" or open "pearl" to answer.`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("status missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "$0.000000") {
		t.Fatalf("zero cost leaked noisy decimals:\n%s", got)
	}

	if got := formatRecordedUsage(1, 0.0025); got != "1 token, $0.0025" {
		t.Fatalf("formatRecordedUsage(1, 0.0025) = %q", got)
	}
	if got := formatRecordedUsage(1234567, 1.5); got != "1,234,567 tokens, $1.50" {
		t.Fatalf("formatRecordedUsage(1234567, 1.5) = %q", got)
	}

	// If a waiting job finished between status() and jobs(), omit empty waiting line.
	output.Reset()
	writeDaemonStatus(&output, status, nil, 1, nil)
	if strings.Contains(output.String(), "Waiting for input:") {
		t.Fatalf("unexpected empty Waiting for input line:\n%s", output.String())
	}
}

func TestDaemonStartFailureSurfacesLastLogLine(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "daemon.log")
	if err := os.WriteFile(logPath, []byte("booting\nfailed to bind socket: permission denied\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := daemonStartFailureError(logPath)
	if !strings.Contains(err.Error(), "failed to bind socket: permission denied") || !strings.Contains(err.Error(), logPath) {
		t.Fatalf("daemonStartFailureError = %q", err.Error())
	}
	emptyErr := daemonStartFailureError(filepath.Join(t.TempDir(), "missing.log"))
	if !strings.HasPrefix(emptyErr.Error(), "did not start; inspect ") {
		t.Fatalf("missing log error = %q", emptyErr.Error())
	}
}
