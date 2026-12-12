package daemon

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
)

func TestCompressedEventsFlushBeforeJobFinishes(t *testing.T) {
	root := t.TempDir()
	state, err := store.Open(filepath.Join(root, "pearl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	job, err := state.CreateJob(t.Context(), "stream", root)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer((&Server{store: state}).routes())
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/v1/jobs/"+url.PathEscape(job.ID)+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if !response.Uncompressed {
		t.Fatal("expected transparent gzip decoding")
	}
	scanner := bufio.NewScanner(response.Body)
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), `"type":"live"`) {
			if _, err := state.AppendEvent(ctx, job.ID, "answer", "live token"); err != nil {
				t.Fatal(err)
			}
		}
		if strings.Contains(scanner.Text(), `"data":"live token"`) {
			return
		}
	}
	t.Fatalf("stream ended before live update: %v", scanner.Err())
}

func TestDaemonWireBytes(t *testing.T) {
	root := t.TempDir()
	state, err := store.Open(filepath.Join(root, "pearl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	handler := (&Server{store: state}).routes()
	var job store.Job
	for index := range 24 {
		job, err = state.CreatePendingNamedJob(t.Context(), fmt.Sprintf("Task %d", index), fmt.Sprintf("Review change %d and run the affected tests", index), root)
		if err != nil {
			t.Fatal(err)
		}
	}
	for index := range 50 {
		if _, err := state.AppendEvent(t.Context(), job.ID, "answer", fmt.Sprintf("token %d", index)); err != nil {
			t.Fatal(err)
		}
	}
	get := func(path, encoding, tag string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Accept-Encoding", encoding)
		if tag != "" {
			request.Header.Set("If-None-Match", tag)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
	for _, path := range []string{"/v1/jobs?limit=500&offset=0", "/v1/jobs/" + url.PathEscape(job.ID) + "/events"} {
		plain := get(path, "gzip;q=0", "")
		compressed := get(path, "gzip", "")
		t.Logf("%s body bytes: plain=%d negotiated=%d", path, plain.Body.Len(), compressed.Body.Len())
		if plain.Code != http.StatusOK || plain.Header().Get("Content-Encoding") != "" || compressed.Code != http.StatusOK || compressed.Header().Get("Content-Encoding") != "gzip" || compressed.Body.Len()*2 > plain.Body.Len() {
			t.Fatal("expected gzip to at least halve the response when accepted")
		}
		reader, err := gzip.NewReader(compressed.Body)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := io.ReadAll(reader)
		reader.Close()
		if err != nil || !bytes.Equal(decoded, plain.Body.Bytes()) {
			t.Fatalf("response changed after compression: %v", err)
		}
		if strings.HasSuffix(path, "/events") {
			if !compressed.Flushed || !bytes.Contains(decoded, []byte(`{"type":"live"}`)) {
				t.Fatal("missing live marker or flush")
			}
			continue
		}
		tag := compressed.Header().Get("ETag")
		unchanged := get(path, "gzip", tag)
		if tag == "" || unchanged.Code != http.StatusNotModified || unchanged.Body.Len() != 0 {
			t.Fatal("unchanged poll should have no body")
		}
		if _, err := state.CreateJob(t.Context(), "new job", root); err != nil {
			t.Fatal(err)
		}
		if changed := get(path, "gzip", tag); changed.Code != http.StatusOK || changed.Header().Get("ETag") == tag {
			t.Fatal("new job not reflected by next poll")
		}
	}
}
