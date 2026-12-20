package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/fynelabs/selfupdate"
)

const (
	updateRepository     = "August-H/pearl-cli"
	updateWorkflow       = updateRepository + "/.github/workflows/release.yml"
	updateVerifierHelp   = "Install a current GitHub CLI (gh) and run 'gh auth login' for github.com."
	maxChecksumBytes     = 4096
	maxUpdateBinaryBytes = 256 << 20
)

var updateReleaseURL = "https://api.github.com/repos/" + updateRepository + "/releases/latest"

// updateAllowLoopbackHTTP is set only by tests that serve fake releases over
// httptest.NewServer on loopback.
var updateAllowLoopbackHTTP = false

var updateHTTPClient = &http.Client{
	Timeout:       60 * time.Second,
	CheckRedirect: checkUpdateRedirect,
}

// applyUpdate is a package-level variable so tests can intercept the final
// executable swap.
var applyUpdate = selfupdate.Apply

var runUpdateVerifier = func(ctx context.Context, args ...string) error {
	return exec.CommandContext(ctx, "gh", args...).Run()
}

type updateRelease struct {
	TagName    string        `json:"tag_name"`
	Assets     []updateAsset `json:"assets"`
	Draft      bool          `json:"draft"`
	Prerelease bool          `json:"prerelease"`
}

type updateAsset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

func runUpdate(args []string) int {
	flags := flag.NewFlagSet("update", flag.ContinueOnError)
	flags.SetOutput(flagOutput(args))
	checkOnly := flags.Bool("check", false, "report the latest release without installing it")
	force := flags.Bool("force", false, "install even when not newer or built from source")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: pearl update [--check] [--force]")
		fmt.Fprintln(flags.Output())
		fmt.Fprintln(flags.Output(), "Installation requires release attestation verification.", updateVerifierHelp)
		fmt.Fprintln(flags.Output())
		fmt.Fprintln(flags.Output(), "Options:")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if len(flags.Args()) > 0 {
		flags.Usage()
		return 2
	}
	if *checkOnly {
		return reportLatestRelease()
	}
	return installLatestRelease(*force)
}

func reportLatestRelease() int {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	release, err := fetchLatestRelease(ctx, nil)
	if err != nil {
		return printError("Update", err)
	}
	current := normalizeVersion(version)
	fmt.Println("Current version:", version)
	fmt.Println("Latest release:", release.TagName)
	fmt.Printf("Release notes: https://github.com/%s/releases/tag/%s\n",
		updateRepository, url.PathEscape(release.TagName))
	if !hasComparableVersion(version) {
		fmt.Println("This is a development build; it has no version to compare against.")
		return 0
	}
	switch compareVersions(release.TagName, current) {
	case 1:
		fmt.Println("Run \"pearl update\" to install it.")
	case 0:
		fmt.Println("Pearl is up to date.")
	default:
		fmt.Println("This build is newer than the latest release.")
	}
	return 0
}

func installLatestRelease(force bool) int {
	if !force && !hasComparableVersion(version) {
		fmt.Fprintln(os.Stderr,
			"This build has no comparable version; Pearl refuses to replace it blindly. Run \"pearl update --check\" to see the latest release, or use --force to install anyway.")
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	release, err := fetchLatestRelease(ctx, nil)
	if err != nil {
		return printError("Update", err)
	}
	if !force && compareVersions(release.TagName, version) <= 0 {
		fmt.Printf("Pearl %s is up to date; latest release is %s.\n", version, release.TagName)
		return 0
	}
	executableName := "pearl-" + runtime.GOOS + "-" + runtime.GOARCH + exeSuffix()
	binary, checksumURL := selectReleaseAssets(release, executableName)
	if binary == nil {
		return printError("Update", fmt.Errorf(
			"release %s has no asset named %s; install manually from https://github.com/%s/releases",
			release.TagName, executableName, updateRepository))
	}
	if checksumURL == "" {
		return printError("Update", fmt.Errorf(
			"release %s has no %s.sha256 checksum to verify against", release.TagName, executableName))
	}
	expectedChecksum, err := downloadExpectedChecksum(ctx, checksumURL, executableName, release.TagName)
	if err != nil {
		return printError("Update", err)
	}
	fmt.Printf("Downloading pearl %s for %s/%s...\n", release.TagName, runtime.GOOS, runtime.GOARCH)
	body, length, err := downloadBinary(ctx, binary.URL)
	if err != nil {
		return printError("Update", err)
	}
	defer body.Close()
	if err := applyUpdate(body, selfupdate.Options{Checksum: expectedChecksum, TargetPath: frontendPath}); err != nil {
		if rollbackErr := selfupdate.RollbackError(err); rollbackErr != nil {
			err = fmt.Errorf("%w; rollback also failed: %v", err, rollbackErr)
		}
		return printError("Update", err)
	}
	if length >= 0 {
		fmt.Printf("Updated to %s (%.1f MiB)\n", release.TagName, float64(length)/(1024*1024))
	} else {
		fmt.Printf("Updated to %s\n", release.TagName)
	}
	return restartDaemonAfterUpdate()
}

// restartDaemonAfterUpdate swaps the running daemon onto the new binary only
// when it is idle, so an in-flight job is never interrupted by an update.
func restartDaemonAfterUpdate() int {
	client, err := newDaemonClient()
	if err != nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	status, err := client.status(ctx)
	cancel()
	if err != nil {
		return 0
	}
	if current, _ := status["current_job_id"].(string); current != "" {
		fmt.Printf("Job %s is still running on the old version; run \"pearl daemon restart\" after it finishes.\n", current)
		return 0
	}
	return restartDaemon()
}

func validateUpdateURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("invalid update URL %q", raw)
	}
	if parsed.Scheme == "https" {
		return nil
	}
	if updateAllowLoopbackHTTP && parsed.Scheme == "http" {
		host := parsed.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return fmt.Errorf("update URL must use https: %q", raw)
}

func checkUpdateRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	return validateUpdateURL(req.URL.String())
}

func validReleaseETag(tag string) bool {
	tag = strings.TrimPrefix(tag, "W/")
	if len(tag) < 2 || len(tag) > 256 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return false
	}
	for _, char := range tag[1 : len(tag)-1] {
		if char < '!' || char == '"' || char > '~' {
			return false
		}
	}
	return true
}

func fetchLatestRelease(ctx context.Context, cached *savedUpdateCheck) (*updateRelease, error) {
	if err := validateUpdateURL(updateReleaseURL); err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, updateReleaseURL, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	if cached != nil && validReleaseETag(cached.ETag) && startupReleaseInstallable(&cached.Release) {
		request.Header.Set("If-None-Match", cached.ETag)
	}
	response, err := updateHTTPClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("reach github.com: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotModified && cached != nil && request.Header.Get("If-None-Match") != "" {
		if tag := response.Header.Get("ETag"); tag != "" {
			cached.ETag = tag
		}
		return &cached.Release, nil
	}
	if response.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("no published releases found at https://github.com/%s/releases", updateRepository)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("github releases returned %s", response.Status)
	}
	var release updateRelease
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&release); err != nil {
		return nil, fmt.Errorf("decode release information: %w", err)
	}
	if strings.TrimSpace(release.TagName) == "" {
		return nil, errors.New("latest release has no tag name")
	}
	if cached != nil {
		cached.ETag = response.Header.Get("ETag")
	}
	return &release, nil
}

// selectReleaseAssets picks the platform binary and its .sha256 companion from
// the release asset list.
func selectReleaseAssets(release *updateRelease, executableName string) (*updateAsset, string) {
	checksumName := executableName + ".sha256"
	var binary *updateAsset
	var checksumURL string
	for index := range release.Assets {
		asset := &release.Assets[index]
		switch asset.Name {
		case executableName:
			binary = asset
		case checksumName:
			checksumURL = asset.URL
		}
	}
	return binary, checksumURL
}

func downloadExpectedChecksum(ctx context.Context, rawURL, asset, tag string) ([]byte, error) {
	if strings.TrimSpace(rawURL) == "" {
		return nil, errors.New("missing checksum URL")
	}
	if err := validateUpdateURL(rawURL); err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	response, err := updateHTTPClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("download checksum: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("download checksum: returned %s", response.Status)
	}
	content, err := io.ReadAll(io.LimitReader(response.Body, maxChecksumBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read checksum: %w", err)
	}
	if len(content) > maxChecksumBytes {
		return nil, errors.New("checksum file too large")
	}
	checksum, err := parseSHA256File(string(content), asset)
	if err != nil {
		return nil, fmt.Errorf("parse checksum: %w", err)
	}
	dir, err := os.MkdirTemp("", "pearl-update-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	manifest := filepath.Join(dir, asset+".sha256")
	if err := os.WriteFile(manifest, content, 0o600); err != nil {
		return nil, err
	}
	if err := runUpdateVerifier(ctx, "attestation", "verify", manifest, "--hostname", "github.com",
		"--repo", updateRepository, "--signer-workflow", updateWorkflow,
		"--source-ref", "refs/tags/"+tag, "--deny-self-hosted-runners"); err != nil {
		return nil, fmt.Errorf("release attestation verification failed for %s: %w. %s", tag, err, updateVerifierHelp)
	}
	return checksum, nil
}

type limitedUpdateReadCloser struct {
	body      io.ReadCloser
	remaining int64
	limit     int64
}

func (r *limitedUpdateReadCloser) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		var probe [1]byte
		n, err := r.body.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("release binary exceeds maximum allowed size of %d bytes", r.limit)
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.body.Read(p)
	r.remaining -= int64(n)
	return n, err
}

func (r *limitedUpdateReadCloser) Close() error {
	return r.body.Close()
}

func downloadBinary(ctx context.Context, rawURL string) (io.ReadCloser, int64, error) {
	if err := validateUpdateURL(rawURL); err != nil {
		return nil, 0, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	response, err := updateHTTPClient.Do(request)
	if err != nil {
		return nil, 0, fmt.Errorf("download release: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		response.Body.Close()
		return nil, 0, fmt.Errorf("download release: returned %s", response.Status)
	}
	if response.ContentLength > maxUpdateBinaryBytes {
		response.Body.Close()
		return nil, 0, fmt.Errorf("release binary exceeds maximum allowed size of %d bytes", maxUpdateBinaryBytes)
	}
	return &limitedUpdateReadCloser{
		body:      response.Body,
		remaining: maxUpdateBinaryBytes,
		limit:     maxUpdateBinaryBytes,
	}, response.ContentLength, nil
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func parseSHA256File(content, asset string) ([]byte, error) {
	digest, ok := strings.CutSuffix(content, "  "+asset+"\n")
	if !ok || len(digest) != 2*sha256.Size {
		return nil, fmt.Errorf("expected one SHA-256 digest for %s", asset)
	}
	return hex.DecodeString(digest)
}

// normalizeVersion strips a leading v and returns "dev" unchanged.
func normalizeVersion(value string) string {
	return strings.TrimPrefix(strings.TrimSpace(value), "v")
}

// hasComparableVersion reports whether the version is a dotted numeric
// release such as 0.2.1; development builds are not.
func hasComparableVersion(value string) bool {
	parts := splitVersion(normalizeVersion(value))
	return len(parts) > 0
}

// compareVersions orders dotted numeric versions such as v0.12.1. Missing
// components count as zero, so 0.2 equals 0.2.0.
func compareVersions(left, right string) int {
	leftParts := splitVersion(normalizeVersion(left))
	rightParts := splitVersion(normalizeVersion(right))
	for index := 0; index < len(leftParts) || index < len(rightParts); index++ {
		var leftValue, rightValue int
		if index < len(leftParts) {
			leftValue = leftParts[index]
		}
		if index < len(rightParts) {
			rightValue = rightParts[index]
		}
		if leftValue != rightValue {
			if leftValue > rightValue {
				return 1
			}
			return -1
		}
	}
	return 0
}

func splitVersion(value string) []int {
	chunks := strings.Split(value, ".")
	parts := make([]int, 0, len(chunks))
	for _, chunk := range chunks {
		number, err := strconv.Atoi(strings.TrimSpace(chunk))
		if err != nil {
			return nil
		}
		parts = append(parts, number)
	}
	return parts
}
