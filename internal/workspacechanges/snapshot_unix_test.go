//go:build !windows

package workspacechanges

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestCaptureSkipsFIFOs(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	directory := t.TempDir()
	writeFile(t, directory, "ok.txt", "fine\n")
	if err := syscall.Mkfifo(filepath.Join(directory, "pipe"), 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		snapshot, err := Capture(context.Background(), directory, &Snapshot{Files: map[string]File{"pipe": {}}})
		if err == nil {
			if _, ok := snapshot.Files["pipe"]; ok {
				t.Error("FIFO captured as a file")
			}
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Capture blocked on a FIFO")
	}
}
