//go:build !windows

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestAntigravityCLILoginStaysInCallerProcessGroup(t *testing.T) {
	setUpAntigravity(t, `{"model":"m","max_depth":5}`, false)
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("SSH_CLIENT", "")
	t.Setenv("SSH_TTY", "")
	directory := t.TempDir()
	record := filepath.Join(directory, "record")
	cliBin := writeFakeCLIBinary(t, directory, antigravityCLIBinaryName(runtime.GOOS), fakeCLISpec{
		Mode:         "acp",
		RecordPrefix: record,
		ACPLoginLink: "https://accounts.google.com/o/oauth2/auth?state=pgid-test",
	})
	t.Setenv(antigravityPathEnvironment, cliBin)

	var output strings.Builder
	err := AntigravityLoginInteractive(
		context.Background(),
		strings.NewReader("auth-code-pgid\n"),
		&output,
		nil,
	)
	if err != nil {
		t.Fatalf("AntigravityLoginInteractive failed: %v", err)
	}
	wantPGID, err := syscall.Getpgid(0)
	if err != nil {
		t.Fatalf("Getpgid(0): %v", err)
	}
	rawPGID := strings.TrimSpace(readCodexRecord(t, record, ".pgid"))
	gotPGID, err := strconv.Atoi(rawPGID)
	if err != nil {
		t.Fatalf("parse child pgid %q: %v", rawPGID, err)
	}
	if gotPGID != wantPGID {
		t.Fatalf("interactive login child ran in process group %d, want caller process group %d (separate pgrp triggers SIGTTIN when reading from a controlling TTY)", gotPGID, wantPGID)
	}
}

func TestAntigravityCLILoginCancelsCleanly(t *testing.T) {
	setUpAntigravity(t, `{"model":"m","max_depth":5}`, false)
	directory := t.TempDir()
	cliBin := writeFakeCLIBinary(t, directory, antigravityCLIBinaryName(runtime.GOOS), fakeCLISpec{
		Mode:         "acp",
		ACPLoginLink: "https://accounts.google.com/o/oauth2/auth?state=cancel-test",
	})
	t.Setenv(antigravityPathEnvironment, cliBin)

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdinR.Close()
	defer stdinW.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var output syncBuffer
	done := make(chan error, 1)
	go func() {
		done <- AntigravityLoginInteractive(ctx, stdinR, &output, nil)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(output.String(), "press Enter:") {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for login prompt; output=%q", output.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "sign-in canceled") {
			t.Fatalf("err = %v, want sign-in canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("AntigravityLoginInteractive did not return promptly after cancellation")
	}
}
