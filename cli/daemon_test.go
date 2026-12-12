package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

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
	if err != nil || len(jobs) != 1 || len(jobs[0].Prompt) != maxSnapshotBytes+1 || client.snapshot("/v1/archive").tag != "" {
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
