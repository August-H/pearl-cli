//go:build !windows

package agent_functions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReadFileInDoesNotBlockOnFIFO(t *testing.T) {
	root, directory := openTestRoot(t)
	if err := syscall.Mkfifo(filepath.Join(directory, "pipe"), 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ReadFileIn(root, "pipe", 1024)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !errors.Is(err, ErrNotRegularFile) {
			t.Fatalf("FIFO read error = %v, want ErrNotRegularFile", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ReadFileIn blocked on a FIFO")
	}
}

func TestWalkProjectSkipsFIFOIgnoreFileAndLinkedDirs(t *testing.T) {
	directory := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(directory, ".gitignore"), 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(directory, "data.pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(directory, "a.txt"), "needle\n")
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, "leak.txt"), "needle leaked\n")
	if err := os.Symlink(outside, filepath.Join(directory, "linked")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	page, err := SearchFiles(ctx, directory, "needle", 0, 100, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Matches) != 1 || page.Matches[0].Path != "a.txt" {
		t.Fatalf("matches = %+v", page.Matches)
	}
	list, err := ListFiles(ctx, directory, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range list.Files {
		if strings.HasPrefix(file, "linked") {
			t.Fatalf("listed through a link: %v", list.Files)
		}
	}
}
