package daemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/August-H/pearl-cli/internal/store"
)

func buildTestTarGz(t *testing.T, entries []struct {
	name     string
	body     []byte
	typeflag byte
	linkname string
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		typeflag := entry.typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		header := &tar.Header{
			Name:     entry.name,
			Mode:     0o755,
			Size:     int64(len(entry.body)),
			Typeflag: typeflag,
			Linkname: entry.linkname,
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if len(entry.body) > 0 {
			if _, err := tw.Write(entry.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha512Hex(data []byte) string {
	sum := sha512.Sum512(data)
	return hex.EncodeToString(sum[:])
}

func withMockAntigravityServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	prevBase := antigravityManifestBase
	prevLoopback := antigravityAllowLoopback
	prevMusl := antigravityDetectMusl
	antigravityManifestBase = server.URL + "/manifests"
	antigravityAllowLoopback = true
	antigravityDetectMusl = func() bool { return false }
	t.Cleanup(func() {
		antigravityManifestBase = prevBase
		antigravityAllowLoopback = prevLoopback
		antigravityDetectMusl = prevMusl
	})
	return server
}

func isolateAntigravityInstallEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Cleanup(func() { unlockAntigravityDir(filepath.Join(home, ".pearl")) })
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv(antigravityPathEnvironment, "")
	return home
}

func TestParseAntigravityManifest(t *testing.T) {
	prevLoopback := antigravityAllowLoopback
	antigravityAllowLoopback = false
	t.Cleanup(func() { antigravityAllowLoopback = prevLoopback })

	validHash := strings.Repeat("ab", 64)
	validCases := []struct {
		goos, goarch string
		musl         bool
		url          string
		wantName     string
		wantFormat   string
	}{
		{"darwin", "arm64", false, "https://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.30-6546581994995712/darwin-arm/cli_mac_arm64.tar.gz", "antigravity", "tar.gz"},
		{"darwin", "amd64", false, "https://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.30-6546581994995712/darwin-x64/cli_mac_x64.tar.gz", "antigravity", "tar.gz"},
		{"linux", "amd64", false, "https://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.30-6546581994995712/linux-x64/cli_linux_x64.tar.gz", "antigravity", "tar.gz"},
		{"linux", "arm64", false, "https://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.30-6546581994995712/linux-arm/cli_linux_arm64.tar.gz", "antigravity", "tar.gz"},
		{"linux", "amd64", true, "https://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.30-6546581994995712/linux-x64-musl/cli_linux_x64_musl.tar.gz", "antigravity", "tar.gz"},
		{"windows", "amd64", false, "https://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.30-6546581994995712/windows-x64/cli_windows_x64.exe", "agy.exe", "executable"},
		{"windows", "arm64", false, "https://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.30-6546581994995712/windows-arm/cli_windows_arm64.exe", "agy.exe", "executable"},
	}
	for _, tc := range validCases {
		payload, _ := json.Marshal(map[string]string{
			"version": "1.5.30",
			"url":     tc.url,
			"sha512":  strings.ToUpper(validHash),
		})
		asset, err := parseAntigravityManifest(payload, tc.goos, tc.goarch, tc.musl)
		if err != nil {
			t.Fatalf("%s/%s (musl=%v): unexpected error: %v", tc.goos, tc.goarch, tc.musl, err)
		}
		if asset.ExecutableName != tc.wantName || asset.Format != tc.wantFormat || asset.SHA512 != validHash {
			t.Fatalf("%s/%s: got %+v", tc.goos, tc.goarch, asset)
		}
	}

	invalidCases := []struct {
		name    string
		payload string
	}{
		{"bad version", `{"version":"1.5.30-beta","url":"https://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.30-1/darwin-arm/cli_mac_arm64.tar.gz","sha512":"` + validHash + `"}`},
		{"short sha512", `{"version":"1.5.30","url":"https://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.30-1/darwin-arm/cli_mac_arm64.tar.gz","sha512":"abcd"}`},
		{"http url", `{"version":"1.5.30","url":"http://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.30-1/darwin-arm/cli_mac_arm64.tar.gz","sha512":"` + validHash + `"}`},
		{"wrong host", `{"version":"1.5.30","url":"https://evil.example/antigravity-cli/1.5.30-1/darwin-arm/cli_mac_arm64.tar.gz","sha512":"` + validHash + `"}`},
		{"wrong arch", `{"version":"1.5.30","url":"https://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.30-1/darwin-x64/cli_mac_x64.tar.gz","sha512":"` + validHash + `"}`},
	}
	for _, tc := range invalidCases {
		if _, err := parseAntigravityManifest([]byte(tc.payload), "darwin", "arm64", false); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
}

func TestEnsureAntigravityDownloadsVerifiesAndPrunes(t *testing.T) {
	isolateAntigravityInstallEnv(t)

	makePayload := func(content string) []byte {
		if runtime.GOOS == "windows" {
			return []byte(content)
		}
		return buildTestTarGz(t, []struct {
			name     string
			body     []byte
			typeflag byte
			linkname string
		}{{name: "antigravity", body: []byte(content)}})
	}

	version := "1.5.30"
	payload := makePayload("#!/bin/sh\necho v1\n")
	var downloads atomic.Int32
	var server *httptest.Server
	server = withMockAntigravityServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/manifests/"):
			_ = json.NewEncoder(w).Encode(map[string]string{
				"version": version,
				"url":     server.URL + "/release/" + version,
				"sha512":  sha512Hex(payload),
			})
		case strings.HasPrefix(r.URL.Path, "/release/"):
			downloads.Add(1)
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	})

	var output strings.Builder
	install, err := EnsureAntigravity(context.Background(), &output)
	if err != nil {
		t.Fatalf("EnsureAntigravity failed: %v", err)
	}
	if !install.CLI || install.Harness != "" {
		t.Fatalf("unexpected install metadata: %+v", install)
	}
	if !strings.Contains(output.String(), "Downloading Antigravity CLI 1.5.30") || !strings.Contains(output.String(), "Installed Antigravity CLI 1.5.30") {
		t.Fatalf("unexpected output: %q", output.String())
	}
	if downloads.Load() != 1 {
		t.Fatalf("downloads = %d, want 1", downloads.Load())
	}

	// FindAntigravity and a second EnsureAntigravity must reuse the installed binary without re-downloading.
	found, err := FindAntigravity()
	if err != nil || found != install {
		t.Fatalf("FindAntigravity = %+v, %v; want %+v", found, err, install)
	}
	second, err := EnsureAntigravity(context.Background(), &output)
	if err != nil || second != install || downloads.Load() != 1 {
		t.Fatalf("second EnsureAntigravity = %+v, %v, downloads=%d", second, err, downloads.Load())
	}

	// Downloading a newer release replaces active.json and prunes the old release directory.
	oldDir := filepath.Dir(install.Server)
	version = "1.5.31"
	payload = makePayload("#!/bin/sh\necho v2\n")
	upgraded, err := DownloadAntigravity(context.Background(), &output)
	if err != nil {
		t.Fatalf("upgraded DownloadAntigravity failed: %v", err)
	}
	if upgraded.Server == install.Server {
		t.Fatalf("expected new release directory, got same path %s", upgraded.Server)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("old release directory was not pruned: %v", err)
	}
}

func TestDownloadAntigravityRejectsChecksumMismatchAndUnsafeTar(t *testing.T) {
	isolateAntigravityInstallEnv(t)

	// 1. SHA-512 mismatch.
	var server *httptest.Server
	server = withMockAntigravityServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/manifests/") {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"version": "1.5.30",
				"url":     server.URL + "/release",
				"sha512":  strings.Repeat("0", 128),
			})
			return
		}
		_, _ = w.Write([]byte("corrupted-payload"))
	})
	if _, err := DownloadAntigravity(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "SHA-512") {
		t.Fatalf("expected checksum error, got %v", err)
	}
	if _, err := FindAntigravity(); !errors.Is(err, ErrAntigravityNotInstalled) {
		t.Fatalf("corrupted download left an active install: %v", err)
	}

	// 2. Unsafe tar archive entries (Unix only, since Windows downloads a raw exe).
	if runtime.GOOS != "windows" {
		badArchives := []struct {
			name    string
			entries []struct {
				name     string
				body     []byte
				typeflag byte
				linkname string
			}
		}{
			{"traversal", []struct {
				name     string
				body     []byte
				typeflag byte
				linkname string
			}{{name: "../evil", body: []byte("x")}}},
			{"symlink", []struct {
				name     string
				body     []byte
				typeflag byte
				linkname string
			}{{name: "antigravity", typeflag: tar.TypeSymlink, linkname: "/bin/sh"}}},
			{"extra file", []struct {
				name     string
				body     []byte
				typeflag byte
				linkname string
			}{{name: "antigravity", body: []byte("ok")}, {name: "extra", body: []byte("bad")}}},
		}
		for _, tc := range badArchives {
			t.Run(tc.name, func(t *testing.T) {
				isolateAntigravityInstallEnv(t)
				archive := buildTestTarGz(t, tc.entries)
				var s *httptest.Server
				s = withMockAntigravityServer(t, func(w http.ResponseWriter, r *http.Request) {
					if strings.HasPrefix(r.URL.Path, "/manifests/") {
						_ = json.NewEncoder(w).Encode(map[string]string{
							"version": "1.5.30",
							"url":     s.URL + "/release",
							"sha512":  sha512Hex(archive),
						})
						return
					}
					_, _ = w.Write(archive)
				})
				if _, err := DownloadAntigravity(context.Background(), nil); err == nil {
					t.Fatalf("%s: expected extraction error, got nil", tc.name)
				}
			})
		}
	}
}

func TestAntigravityCLILoginAndAutoDownload(t *testing.T) {
	// Test 1: Interactive CLI login via `--login` prints link, opens browser, reads code, saves token.
	profile := setUpAntigravity(t, `{"model":"m","max_depth":5}`, false)
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("SSH_CLIENT", "")
	t.Setenv("SSH_TTY", "")
	directory := t.TempDir()
	record := filepath.Join(directory, "record")
	cliBin := writeFakeCLIBinary(t, directory, antigravityCLIBinaryName(runtime.GOOS), fakeCLISpec{
		Mode:         "acp",
		RecordPrefix: record,
		ACPLoginLink: "https://accounts.google.com/o/oauth2/auth?state=test-cli",
	})
	t.Setenv(antigravityPathEnvironment, cliBin)

	var openedURL string
	var output strings.Builder
	err := AntigravityLoginInteractive(
		context.Background(),
		strings.NewReader("auth-code-123\n"),
		&output,
		func(address string) error {
			openedURL = address
			return nil
		},
	)
	if err != nil {
		t.Fatalf("AntigravityLoginInteractive failed: %v", err)
	}
	if !AntigravitySignedIn() {
		t.Fatal("sign-in was not saved")
	}
	if openedURL != "https://accounts.google.com/o/oauth2/auth?state=test-cli" {
		t.Fatalf("openedURL = %q", openedURL)
	}
	args := readCodexRecord(t, record, ".args")
	for _, want := range []string{"acp", "--gemini-dir", profile, "--app-data-dir", "antigravity-acp", "--login"} {
		if !strings.Contains(args, want) {
			t.Fatalf("CLI login args missing %q:\n%s", want, args)
		}
	}
	env := readCodexRecord(t, record, ".env")
	for _, want := range []string{"AGY_CLI_DISABLE_AUTO_UPDATE=true", "SSH_CONNECTION=127.0.0.1 0 127.0.0.1 0", "GEMINI_HOME=" + profile} {
		if !strings.Contains(env, want) {
			t.Fatalf("CLI login env missing %q", want)
		}
	}
	if code, err := os.ReadFile(filepath.Join(profile, "code.txt")); err != nil || string(code) != "auth-code-123" {
		t.Fatalf("submitted code = %q, %v", string(code), err)
	}

	// Test 2: When Antigravity is not installed, AntigravityLogin downloads it automatically (Unix shell script payload).
	if runtime.GOOS != "windows" {
		isolateAntigravityInstallEnv(t)
		profile2 := setUpAntigravity(t, `{"model":"m","max_depth":5}`, false)
		script := fmt.Sprintf(`#!/bin/sh
echo "Open this link in a browser to log in with Google:"
echo ""
echo "  https://accounts.google.com/o/oauth2/auth?state=downloaded"
read code
mkdir -p "$GEMINI_HOME/antigravity-acp"
printf '{}' > "$GEMINI_HOME/antigravity-acp/%s"
`, antigravityTokenFile)
		archive := buildTestTarGz(t, []struct {
			name     string
			body     []byte
			typeflag byte
			linkname string
		}{{name: "antigravity", body: []byte(script)}})
		var s *httptest.Server
		s = withMockAntigravityServer(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/manifests/") {
				_ = json.NewEncoder(w).Encode(map[string]string{
					"version": "1.5.30",
					"url":     s.URL + "/cli.tar.gz",
					"sha512":  sha512Hex(archive),
				})
				return
			}
			_, _ = w.Write(archive)
		})
		var dlOut strings.Builder
		if err := AntigravityLoginInteractive(context.Background(), strings.NewReader("code-xyz\n"), &dlOut, nil); err != nil {
			t.Fatalf("auto-download login failed: %v (output=%q)", err, dlOut.String())
		}
		if !strings.Contains(dlOut.String(), "Downloading Antigravity CLI 1.5.30") {
			t.Fatalf("expected download log, got %q", dlOut.String())
		}
		if _, err := os.Stat(filepath.Join(profile2, "antigravity-acp", antigravityTokenFile)); err != nil {
			t.Fatalf("token not saved after auto-download login: %v", err)
		}
	}
}

func TestAntigravityCLIRunnerArgsAndAuthError(t *testing.T) {
	profile := setUpAntigravity(t, `{"model":"m","max_depth":5,"allow_unsandboxed_commands":true,"allow_command_network":true}`, true)
	state, job := openClaudeJob(t, store.HarnessAntigravity)
	directory := job.WorkspaceRoot
	record := filepath.Join(directory, "record")
	cliBin := writeFakeCLIBinary(t, directory, antigravityCLIBinaryName(runtime.GOOS), fakeCLISpec{
		Mode:         "acp",
		RecordPrefix: record,
		ACPAuthError: "No browser is available here (this is a remote (SSH) session). Run `agy acp --login`.",
	})
	install := AntigravityInstall{Server: cliBin, CLI: true}
	_, err := (AntigravityRunner{Install: &install}).Run(context.Background(), job, nil, state)
	if !errors.Is(err, ErrAntigravitySignIn) {
		t.Fatalf("err = %v, want ErrAntigravitySignIn", err)
	}
	args := readCodexRecord(t, record, ".args")
	for _, want := range []string{"acp", "--gemini-dir", "pearl-antigravity-", "--app-data-dir", "antigravity-acp"} {
		if !strings.Contains(args, want) {
			t.Fatalf("CLI runner args missing %q:\n%s", want, args)
		}
	}
	env := readCodexRecord(t, record, ".env")
	if strings.Contains(env, profile) || !strings.Contains(env, "AGY_CLI_DISABLE_AUTO_UPDATE=true") {
		t.Fatalf("CLI runner env missing AGY_CLI_DISABLE_AUTO_UPDATE=true")
	}
	if strings.Contains(env, "ANTIGRAVITY_HARNESS_PATH=") {
		t.Fatalf("CLI runner env unexpectedly set ANTIGRAVITY_HARNESS_PATH")
	}
}
