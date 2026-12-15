package cli

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestProviderVersionProbesNormalizeEnvironmentAndTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script helper")
	}
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	t.Setenv("AWS_SECRET_ACCESS_KEY", "probe-secret-aws")
	t.Setenv("OPENAI_API_KEY", "probe-secret-openai")
	t.Setenv("ANTHROPIC_API_KEY", "probe-secret-anthropic")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "probe-secret-oauth")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("PEARL_TEST_SECRET", "probe-secret-custom")

	tempDir := t.TempDir()
	envLog := filepath.Join(tempDir, "env.log")
	script := filepath.Join(tempDir, "fake-cli")
	content := "#!/bin/sh\n" +
		"env > \"$(dirname \"$0\")/env.log\"\n" +
		"echo '2.3.4'\n"
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}

	originalCheck := checkClaudeSignIn
	checkClaudeSignIn = func(context.Context) bool { return true }
	t.Cleanup(func() { checkClaudeSignIn = originalCheck })

	t.Setenv("PEARL_CODEX_PATH", script)
	output, code := captureTestStdout(t, func() int { return printCodexStatus() })
	if code != 0 || !strings.Contains(output, "Version: 2.3.4") {
		t.Fatalf("printCodexStatus: code=%d output=%q", code, output)
	}
	envData, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"probe-secret-", "CLAUDECODE="} {
		if strings.Contains(string(envData), secret) {
			t.Fatalf("codex --version received unexpected variable matching %q", secret)
		}
	}

	if err := os.Remove(envLog); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PEARL_CLAUDE_PATH", script)
	output, code = captureTestStdout(t, func() int { return printClaudeStatus() })
	if code != 0 || !strings.Contains(output, "Version: 2.3.4") || !strings.Contains(output, "Signed in: yes") {
		t.Fatalf("printClaudeStatus: code=%d output=%q", code, output)
	}
	envData, err = os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"probe-secret-", "CLAUDECODE="} {
		if strings.Contains(string(envData), secret) {
			t.Fatalf("claude --version received unexpected variable matching %q", secret)
		}
	}

	hanging := filepath.Join(tempDir, "hanging-cli")
	if err := os.WriteFile(hanging, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	previousTimeout := providerVersionTimeout
	providerVersionTimeout = 150 * time.Millisecond
	t.Cleanup(func() { providerVersionTimeout = previousTimeout })

	t.Setenv("PEARL_CODEX_PATH", hanging)
	start := time.Now()
	output, code = captureTestStdout(t, func() int { return printCodexStatus() })
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("printCodexStatus did not bound version probe timeout: took %v", elapsed)
	}
	if code != 0 || strings.Contains(output, "Version:") {
		t.Fatalf("hanging codex status: code=%d output=%q", code, output)
	}

	t.Setenv("PEARL_CLAUDE_PATH", hanging)
	start = time.Now()
	output, code = captureTestStdout(t, func() int { return printClaudeStatus() })
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("printClaudeStatus did not bound version probe timeout: took %v", elapsed)
	}
	if code != 0 || strings.Contains(output, "Version:") || !strings.Contains(output, "Signed in: yes") {
		t.Fatalf("hanging claude status: code=%d output=%q", code, output)
	}
}
