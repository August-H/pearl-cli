package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/fynelabs/selfupdate"
)

func TestCompareVersions(t *testing.T) {
	tests := []struct {
		left     string
		right    string
		expected int
	}{
		{"v0.2.0", "0.1.0", 1},
		{"0.2.0", "v0.10.0", -1},
		{"v1.0.0", "1.0.0", 0},
		{"0.2", "0.2.0", 0},
		{"0.2.1", "0.2", 1},
	}
	for _, test := range tests {
		got := compareVersions(test.left, test.right)
		if got != test.expected {
			t.Fatalf("compareVersions(%q, %q) = %d, want %d",
				test.left, test.right, got, test.expected)
		}
	}
}

func TestParseSHA256File(t *testing.T) {
	sum := sha256.Sum256([]byte("pearl"))
	digest := hex.EncodeToString(sum[:])
	const asset = "pearl-darwin-arm64"
	const suffix = "  " + asset + "\n"

	for _, content := range []string{digest + suffix, strings.ToUpper(digest) + suffix} {
		got, err := parseSHA256File(content, asset)
		if err != nil {
			t.Fatalf("parseSHA256File(%q) returned %v", content, err)
		}
		if hex.EncodeToString(got) != digest {
			t.Fatalf("parseSHA256File(%q) = %x, want %s", content, got, digest)
		}
	}
	for _, bad := range []string{
		"", "   \n", digest, "abcd" + suffix, strings.Repeat("a", 66) + suffix,
		strings.Repeat("g", 64) + suffix, digest + "  pearl-linux-amd64\n",
		digest + suffix + digest + suffix, digest + suffix + "\x00",
	} {
		if _, err := parseSHA256File(bad, asset); err == nil {
			t.Fatalf("parseSHA256File(%q) accepted invalid manifest", bad)
		}
	}
}

func TestUpdateRejectsInsecureURLsAndDowngradeRedirects(t *testing.T) {
	previousAllow := updateAllowLoopbackHTTP
	updateAllowLoopbackHTTP = false
	defer func() { updateAllowLoopbackHTTP = previousAllow }()

	if err := validateUpdateURL("http://example.com/pearl"); err == nil {
		t.Fatal("validateUpdateURL accepted http:// URL")
	}
	if err := validateUpdateURL("http://127.0.0.1:8080/pearl"); err == nil {
		t.Fatal("validateUpdateURL accepted loopback http:// URL outside tests")
	}
	if err := validateUpdateURL("https://github.com/August-H/pearl-cli/releases/latest"); err != nil {
		t.Fatalf("validateUpdateURL rejected valid https URL: %v", err)
	}
	downgrade, _ := http.NewRequest(http.MethodGet, "http://example.com/binary", nil)
	if err := checkUpdateRedirect(downgrade, []*http.Request{downgrade}); err == nil {
		t.Fatal("checkUpdateRedirect allowed HTTPS->HTTP downgrade")
	}
	if _, err := downloadExpectedChecksum(t.Context(), "", "pearl", "v1.0.0"); err == nil {
		t.Fatal("downloadExpectedChecksum accepted empty checksum URL")
	}
}

func TestDownloadBinaryEnforcesSizeLimit(t *testing.T) {
	reader := &limitedUpdateReadCloser{
		body:      io.NopCloser(strings.NewReader("0123456789abcdef")),
		remaining: 8,
		limit:     8,
	}
	defer reader.Close()
	if _, err := io.ReadAll(reader); err == nil || !strings.Contains(err.Error(), "maximum allowed size") {
		t.Fatalf("limitedUpdateReadCloser allowed oversized body: %v", err)
	}
}

func TestSelectReleaseAssets(t *testing.T) {
	name := "pearl-" + runtime.GOOS + "-" + runtime.GOARCH + exeSuffix()
	release := &updateRelease{
		TagName: "v0.2.0",
		Assets: []updateAsset{
			{Name: name, URL: "https://example.com/" + name},
			{Name: name + ".sha256", URL: "https://example.com/" + name + ".sha256"},
			{Name: "pearl-other-platform", URL: "https://example.com/other"},
		},
	}
	binary, checksumURL := selectReleaseAssets(release, name)
	if binary == nil || binary.URL != "https://example.com/"+name {
		t.Fatalf("selectReleaseAssets lost the platform binary: %+v", binary)
	}
	if checksumURL != "https://example.com/"+name+".sha256" {
		t.Fatalf("checksum companion = %q", checksumURL)
	}

	binary, checksumURL = selectReleaseAssets(release, name+"-missing")
	if binary != nil || checksumURL != "" {
		t.Fatal("selectReleaseAssets matched assets for an unknown platform")
	}
}

func TestUpdateCommandRejectsUnknownArguments(t *testing.T) {
	output, exitCode := captureTestStderr(t, func() int {
		return Run([]string{"update", "extra"})
	})
	if exitCode != 2 || !strings.Contains(output, "Usage: pearl update") {
		t.Fatalf("update extra exit=%d output=%q", exitCode, output)
	}
}

func TestUpdateHelpShowsFlagDescriptions(t *testing.T) {
	stdout, stderr, code := captureUpdateOutput(t, func() int {
		return Run([]string{"update", "--help"})
	})
	if code != 0 || stderr != "" {
		t.Fatalf("update --help code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	for _, want := range []string{
		"Usage: pearl update [--check] [--force]",
		"gh auth login",
		"-check",
		"report the latest release without installing it",
		"-force",
		"install even when not newer or built from source",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("update --help missing %q:\n%s", want, stdout)
		}
	}
}

func TestInstallRefusesUncomparableVersionsWithoutForce(t *testing.T) {
	previousVersion := version
	version = "6939fdf-dirty"
	defer func() { version = previousVersion }()

	stdout, stderr, code := captureUpdateOutput(t, func() int {
		return installLatestRelease(false)
	})
	if code != 1 || stdout != "" ||
		!strings.Contains(stderr, "--force") {
		t.Fatalf("uncomparable version code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestHasComparableVersion(t *testing.T) {
	for value, expected := range map[string]bool{
		"0.1.0": true, "v0.2": true, "1.0": true,
		"dev": false, "6939fdf-dirty": false, "": false,
	} {
		if got := hasComparableVersion(value); got != expected {
			t.Fatalf("hasComparableVersion(%q) = %v, want %v", value, got, expected)
		}
	}
}

func TestUpdateCheckReportsLatestRelease(t *testing.T) {
	previousVersion := version
	version = "0.1.0"
	defer func() { version = previousVersion }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"tag_name":"v9.9.9","assets":[]}`)
	}))
	defer server.Close()
	restoreUpdateEndpoints(t, server.URL+"/latest", server.Client())

	stdout, _, code := captureUpdateOutput(t, func() int {
		return Run([]string{"update", "--check"})
	})
	if code != 0 {
		t.Fatalf("update --check code=%d stdout=%q", code, stdout)
	}
	for _, want := range []string{
		"Current version: 0.1.0",
		"Latest release: v9.9.9",
		"Release notes: https://github.com/August-H/pearl-cli/releases/tag/v9.9.9",
		`Run "pearl update" to install it.`,
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("update --check missing %q:\n%s", want, stdout)
		}
	}
}

func TestUpdateCheckExplainsMissingReleases(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	restoreUpdateEndpoints(t, server.URL, server.Client())

	stdout, stderr, code := captureUpdateOutput(t, func() int {
		return Run([]string{"update", "--check"})
	})
	if code != 1 || stdout != "" ||
		!strings.Contains(stderr, "no published releases found") {
		t.Fatalf("update --check with no releases code=%d stdout=%q stderr=%q",
			code, stdout, stderr)
	}
}

func fakeUpdateVerifier(t *testing.T, asset, content string, result error) {
	t.Helper()
	previous := runUpdateVerifier
	var manifest string
	runUpdateVerifier = func(_ context.Context, args ...string) error {
		if len(args) < 3 {
			t.Fatalf("missing verification arguments: %q", args)
		}
		manifest = args[2]
		want := []string{"attestation", "verify", manifest, "--hostname", "github.com",
			"--repo", "August-H/pearl-cli", "--signer-workflow", "August-H/pearl-cli/.github/workflows/release.yml",
			"--source-ref", "refs/tags/v99.0.0", "--deny-self-hosted-runners"}
		if !slices.Equal(args, want) || filepath.Base(manifest) != asset+".sha256" {
			t.Fatalf("unexpected verifier arguments: %q", args)
		}
		data, err := os.ReadFile(manifest)
		if err != nil || string(data) != content {
			t.Fatalf("verifier received %q, %v; want %q", data, err, content)
		}
		return result
	}
	t.Cleanup(func() {
		runUpdateVerifier = previous
		if _, err := os.Stat(manifest); manifest == "" || !errors.Is(err, os.ErrNotExist) {
			t.Errorf("manifest not verified or not cleaned up: %q, %v", manifest, err)
		}
	})
}

func TestInstallLatestReleaseDownloadsVerifiesAndApplies(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	newBinary := []byte("fake new pearl binary")
	sum := sha256.Sum256(newBinary)
	executableName := "pearl-" + runtime.GOOS + "-" + runtime.GOARCH + exeSuffix()
	manifest := hex.EncodeToString(sum[:]) + "  " + executableName + "\n"

	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "latest":
			fmt.Fprintf(w,
				`{"tag_name":"v99.0.0","assets":[`+
					`{"name":%[1]q,"browser_download_url":"%[2]s/binaries/%[1]s"},`+
					`{"name":%[3]q,"browser_download_url":"%[2]s/binaries/%[3]s"}]}`,
				executableName, serverURL, executableName+".sha256")
		default:
			if strings.HasSuffix(r.URL.Path, ".sha256") {
				fmt.Fprint(w, manifest)
				return
			}
			w.Write(newBinary)
		}
	}))
	defer server.Close()
	serverURL = server.URL
	restoreUpdateEndpoints(t, server.URL+"/latest", server.Client())

	var appliedBody []byte
	var appliedOptions selfupdate.Options
	previousApply := applyUpdate
	applyUpdate = func(update io.Reader, opts selfupdate.Options) error {
		content, err := io.ReadAll(update)
		if err != nil {
			return err
		}
		appliedBody = content
		appliedOptions = opts
		return nil
	}
	defer func() { applyUpdate = previousApply }()

	previousVersion := version
	version = "0.0.1"
	defer func() { version = previousVersion }()

	for _, reason := range []string{"missing gh", "rejected attestation"} {
		t.Run(reason, func(t *testing.T) {
			if reason == "missing gh" {
				t.Setenv("PATH", t.TempDir())
			} else {
				fakeUpdateVerifier(t, executableName, manifest, errors.New("wrong signer"))
			}
			_, stderr, code := captureUpdateOutput(t, func() int { return runUpdate([]string{"--force"}) })
			if code != 1 || appliedBody != nil || !strings.Contains(stderr, "attestation verification failed") || !strings.Contains(stderr, "gh auth login") {
				t.Fatalf("forced update code=%d applied=%q stderr=%q", code, appliedBody, stderr)
			}
		})
	}
	fakeUpdateVerifier(t, executableName, manifest, nil)
	stdout, stderr, code := captureUpdateOutput(t, func() int {
		return installLatestRelease(false)
	})
	if code != 0 {
		t.Fatalf("installLatestRelease exited %d, stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "Updated to v99.0.0 (0.0 MiB)\n") {
		t.Fatalf("unexpected update output: %q", stdout)
	}
	if string(appliedBody) != string(newBinary) {
		t.Fatalf("applied body = %q, want the downloaded binary", appliedBody)
	}
	if string(appliedOptions.Checksum) != string(sum[:]) {
		t.Fatalf("applied checksum = %x, want %x", appliedOptions.Checksum, sum[:])
	}
	if appliedOptions.OldSavePath != "" {
		t.Fatalf("unexpected backup path: %q", appliedOptions.OldSavePath)
	}
}

// restoreUpdateEndpoints points release discovery at a test server.
func restoreUpdateEndpoints(t *testing.T, url string, client *http.Client) {
	t.Helper()
	previousURL, previousClient, previousAllow := updateReleaseURL, updateHTTPClient, updateAllowLoopbackHTTP
	updateReleaseURL, updateHTTPClient, updateAllowLoopbackHTTP = url, client, true
	t.Cleanup(func() {
		updateReleaseURL, updateHTTPClient, updateAllowLoopbackHTTP = previousURL, previousClient, previousAllow
	})
}

// captureUpdateOutput captures stdout and stderr separately.
func captureUpdateOutput(t *testing.T, run func() int) (string, string, int) {
	t.Helper()
	stdoutReader, stdoutWriter, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	stderrReader, stderrWriter, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	originalStdout, originalStderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = stdoutWriter, stderrWriter
	code := run()
	os.Stdout, os.Stderr = originalStdout, originalStderr
	stdoutWriter.Close()
	stderrWriter.Close()
	stdoutContent, _ := io.ReadAll(stdoutReader)
	stderrContent, _ := io.ReadAll(stderrReader)
	return string(stdoutContent), string(stderrContent), code
}
