package daemon

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/August-H/pearl-cli/internal/store"
)

func TestStreamReplaysLargeEventsBeforeLiveMarker(t *testing.T) {
	state, err := store.Open(filepath.Join(t.TempDir(), "pearl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	ctx := t.Context()
	job, err := state.CreatePendingJob(ctx, "replay", "edit", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	after, err := state.AppendEvent(ctx, job.ID, "answer", "already seen")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"short", strings.Repeat("λ", 300<<10), "trailing message"}
	for _, data := range want {
		if _, err := state.AppendEvent(ctx, job.ID, "answer", data); err != nil {
			t.Fatal(err)
		}
	}
	page, err := state.EventsAfter(ctx, job.ID, after, 200)
	if err != nil || len(page) != 2 || page[1].Data != want[1] {
		t.Fatalf("expected the large event to end a page intact, got %d events, err %v", len(page), err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/?after=%d", after), nil)
	(&Server{store: state}).streamEvents(rec, req, job.ID)
	lines := strings.Split(strings.TrimSuffix(rec.Body.String(), "\n\n"), "\n\n")
	if len(lines) != len(want)+1 || lines[len(want)] != `data: {"type":"live"}` {
		t.Fatalf("unexpected event count or live marker, got %d events", len(lines))
	}
	for i, data := range want {
		var event store.Event
		if err := json.Unmarshal([]byte(strings.TrimPrefix(lines[i], "data: ")), &event); err != nil ||
			event.Sequence <= after || event.Data != data {
			t.Fatalf("replayed event %d: sequence %d, size %d, error %v", i, event.Sequence, len(event.Data), err)
		}
		after = event.Sequence
	}
}

type replayCounter struct {
	*httptest.ResponseRecorder
	bytes int
}

func (r *replayCounter) Write(p []byte) (int, error) {
	r.bytes += len(p)
	return len(p), nil
}

func BenchmarkParallelEventReplay(b *testing.B) {
	state, err := store.Open(filepath.Join(b.TempDir(), "pearl.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer state.Close()
	server := &Server{store: state}
	data := strings.Repeat("output: ", 8192)
	var jobs [6]store.Job
	for i := range jobs {
		jobs[i], err = state.CreatePendingJob(b.Context(), "", "work", b.TempDir(), "")
		if err != nil {
			b.Fatal(err)
		}
		for range 128 {
			if _, err := state.AppendEvent(b.Context(), jobs[i].ID, "tool", data); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		var wg sync.WaitGroup
		for _, job := range jobs {
			wg.Go(func() {
				// Count bytes without retaining the client's copy of the response.
				rec := &replayCounter{ResponseRecorder: httptest.NewRecorder()}
				server.streamEvents(rec, httptest.NewRequest(http.MethodGet, "/", nil), job.ID)
				if rec.bytes < 128*len(data) {
					b.Errorf("incomplete replay for %s: %d bytes", job.ID, rec.bytes)
				}
			})
		}
		wg.Wait()
	}
}
