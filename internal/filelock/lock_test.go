package filelock

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestTryLockAndUnlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	locked, err := TryLock(file)
	if err != nil || !locked {
		t.Fatalf("first TryLock = (%v, %v), want (true, nil)", locked, err)
	}
	Unlock(file)

	locked, err = TryLock(file)
	if err != nil || !locked {
		t.Fatalf("re-acquire TryLock after Unlock = (%v, %v), want (true, nil)", locked, err)
	}
	Unlock(file)
}

func TestTryLockRejectsContentionFromAnotherProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	locked, err := TryLock(file)
	if err != nil || !locked {
		t.Fatalf("parent TryLock = (%v, %v), want (true, nil)", locked, err)
	}

	if status := runLockHelper(t, path); status != "busy" {
		t.Fatalf("child TryLock while parent holds lock = %q, want %q", status, "busy")
	}

	Unlock(file)

	if status := runLockHelper(t, path); status != "acquired" {
		t.Fatalf("child TryLock after parent Unlock = %q, want %q", status, "acquired")
	}
}

func runLockHelper(t *testing.T, lockPath string) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestFilelockHelper$")
	cmd.Env = append(os.Environ(),
		"PEARL_FILELOCK_TEST_HELPER=1",
		"PEARL_FILELOCK_TEST_PATH="+lockPath,
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("lock helper failed: %v\n%s", err, output)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		if status, ok := strings.CutPrefix(strings.TrimSpace(line), "LOCK_STATUS:"); ok {
			return status
		}
	}
	t.Fatalf("lock helper did not report status:\n%s", output)
	return ""
}

func TestFilelockHelper(t *testing.T) {
	if os.Getenv("PEARL_FILELOCK_TEST_HELPER") != "1" {
		return
	}
	path := os.Getenv("PEARL_FILELOCK_TEST_PATH")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	locked, err := TryLock(file)
	if err != nil {
		t.Fatalf("helper TryLock error: %v", err)
	}
	if locked {
		Unlock(file)
		t.Log("LOCK_STATUS:acquired")
		os.Stdout.WriteString("LOCK_STATUS:acquired\n")
		return
	}
	os.Stdout.WriteString("LOCK_STATUS:busy\n")
}
