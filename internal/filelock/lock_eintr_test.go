//go:build !windows

package filelock

import (
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestTryLockSurvivesSignalInterruptions exercises the EINTR retry path by
// delivering signals while locks are taken and released repeatedly.
func TestTryLockSurvivesSignalInterruptions(t *testing.T) {
	signals := make(chan os.Signal, 64)
	signal.Notify(signals, syscall.SIGUSR1)
	defer signal.Stop(signals)

	path := filepath.Join(t.TempDir(), "eintr.lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				_ = syscall.Kill(os.Getpid(), syscall.SIGUSR1)
				time.Sleep(50 * time.Microsecond)
			}
		}
	}()
	for i := 0; i < 2000; i++ {
		locked, err := TryLock(file)
		if err != nil || !locked {
			close(stop)
			<-done
			t.Fatalf("TryLock iteration %d = (%v, %v)", i, locked, err)
		}
		Unlock(file)
	}
	close(stop)
	<-done
}
