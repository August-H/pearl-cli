package daemon

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const (
	antigravityManifestBaseURL    = "https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests"
	antigravityDownloadPrefixBase = "https://storage.googleapis.com/antigravity-public/antigravity-cli/"
	maxAntigravityManifestBytes   = 64 << 10
	maxAntigravityDownloadBytes   = 512 << 20
	maxAntigravityExecutableBytes = 512 << 20
	antigravityDownloadTimeout    = 30 * time.Minute
	antigravityManifestTimeout    = 30 * time.Second
)

// ErrAntigravityNotInstalled means no Antigravity CLI or legacy ACP server was found.
var ErrAntigravityNotInstalled = errors.New(
	"Antigravity's ACP server is not installed. Run `pearl auth login antigravity` (or `pearl auth login gemini`) to download and sign in, or set " + antigravityPathEnvironment,
)

var (
	antigravityManifestBase = antigravityManifestBaseURL
	// antigravityAllowLoopback is set only in tests serving fake releases over loopback HTTP.
	antigravityAllowLoopback = false
	antigravityManifestHTTP  = &http.Client{
		Timeout:       antigravityManifestTimeout,
		CheckRedirect: checkAntigravityDownloadRedirect,
	}
	antigravityDownloadHTTP = &http.Client{
		Timeout:       antigravityDownloadTimeout,
		CheckRedirect: checkAntigravityDownloadRedirect,
	}
	antigravityDetectMusl = detectLinuxMusl
)

var (
	antigravityVersionPattern = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	antigravitySHA512Pattern  = regexp.MustCompile(`^[a-fA-F0-9]{128}$`)
	antigravityBuildIDPattern = regexp.MustCompile(`^\d+/`)
)

type antigravityReleaseAsset struct {
	Version        string
	URL            string
	SHA512         string
	ExecutableName string
	Format         string // "tar.gz" or "executable"
}

func antigravityCLIBinaryName(goos string) string {
	if goos == "windows" {
		return "agy.exe"
	}
	return "antigravity"
}

func antigravityPlatformArch() (string, string) {
	platform, arch := runtime.GOOS, runtime.GOARCH
	if platform == "windows" {
		platform = "win32"
	}
	if arch == "amd64" {
		arch = "x64"
	}
	return platform, arch
}

func pearlAntigravityDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	platform, arch := antigravityPlatformArch()
	return filepath.Join(home, ".pearl", "tools", "antigravity", platform+"-"+arch), nil
}

// pearlAntigravityServer returns Pearl's active managed Antigravity CLI, or "".
func pearlAntigravityServer() string {
	directory, err := pearlAntigravityDir()
	if err != nil {
		return ""
	}
	return managedAntigravityBinary(directory, antigravityCLIBinaryName(runtime.GOOS))
}

func managedAntigravityBinary(directory, binaryName string) string {
	if isSymlinkPath(directory) || isSymlinkPath(filepath.Join(directory, "versions")) {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(directory, "active.json"))
	if err != nil {
		return ""
	}
	var active struct {
		ReleaseID string `json:"releaseId"`
	}
	if json.Unmarshal(data, &active) != nil || !t3ReleaseID.MatchString(active.ReleaseID) {
		return ""
	}
	versionDir := filepath.Join(directory, "versions", active.ReleaseID)
	path := filepath.Join(versionDir, binaryName)
	if isSymlinkPath(versionDir) || isSymlinkPath(path) {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return ""
	}
	if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
		return ""
	}
	return path
}

func isSymlinkPath(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink != 0
}

func detectLinuxMusl() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	for _, candidate := range []string{"/lib/libc.musl-x86_64.so.1", "/lib/libc.musl-aarch64.so.1"} {
		if _, err := os.Stat(candidate); err == nil {
			return true
		}
	}
	matches, err := filepath.Glob("/lib/ld-musl-*.so.*")
	return err == nil && len(matches) > 0
}

func antigravityManifestTarget(goos, goarch string, musl bool) (string, error) {
	switch goos {
	case "darwin", "linux", "windows":
	default:
		return "", fmt.Errorf("Google does not publish an Antigravity CLI for %s/%s; set %s to a compatible binary", goos, goarch, antigravityPathEnvironment)
	}
	switch goarch {
	case "amd64", "arm64":
	default:
		return "", fmt.Errorf("Google does not publish an Antigravity CLI for %s/%s; set %s to a compatible binary", goos, goarch, antigravityPathEnvironment)
	}
	target := goos + "_" + goarch
	if goos == "linux" && musl {
		target += "_musl"
	}
	return target, nil
}

func validateAntigravityDownloadURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("invalid Antigravity download URL %q", raw)
	}
	if parsed.Scheme == "https" {
		return nil
	}
	if antigravityAllowLoopback && parsed.Scheme == "http" {
		host := parsed.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return fmt.Errorf("Antigravity download URL must use https: %q", raw)
}

func checkAntigravityDownloadRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	return validateAntigravityDownloadURL(req.URL.String())
}

func parseAntigravityManifest(data []byte, goos, goarch string, musl bool) (antigravityReleaseAsset, error) {
	if _, err := antigravityManifestTarget(goos, goarch, musl); err != nil {
		return antigravityReleaseAsset{}, err
	}
	var manifest struct {
		Version string `json:"version"`
		URL     string `json:"url"`
		SHA512  string `json:"sha512"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return antigravityReleaseAsset{}, fmt.Errorf("decode Antigravity manifest: %w", err)
	}
	if !antigravityVersionPattern.MatchString(manifest.Version) {
		return antigravityReleaseAsset{}, fmt.Errorf("invalid Antigravity version %q in manifest", manifest.Version)
	}
	if !antigravitySHA512Pattern.MatchString(manifest.SHA512) {
		return antigravityReleaseAsset{}, errors.New("invalid SHA-512 checksum in Antigravity manifest")
	}
	if err := validateAntigravityDownloadURL(manifest.URL); err != nil {
		return antigravityReleaseAsset{}, err
	}
	if !antigravityAllowLoopback {
		if err := verifyGoogleReleaseURL(manifest.URL, manifest.Version, goos, goarch, musl); err != nil {
			return antigravityReleaseAsset{}, err
		}
	}
	format := "tar.gz"
	if goos == "windows" {
		format = "executable"
	}
	return antigravityReleaseAsset{
		Version:        manifest.Version,
		URL:            manifest.URL,
		SHA512:         strings.ToLower(manifest.SHA512),
		ExecutableName: antigravityCLIBinaryName(goos),
		Format:         format,
	}, nil
}

func verifyGoogleReleaseURL(rawURL, version, goos, goarch string, musl bool) error {
	osSlug := goos
	if goos == "darwin" {
		osSlug = "mac"
	}
	cpu := "x64"
	if goarch == "arm64" {
		cpu = "arm64"
	}
	folderArch := "x64"
	if goarch == "arm64" {
		folderArch = "arm"
	}
	suffix := ""
	folderSuffix := ""
	if goos == "linux" && musl {
		suffix = "_musl"
		folderSuffix = "-musl"
	}
	ext := "tar.gz"
	if goos == "windows" {
		ext = "exe"
	}
	expectedPrefix := antigravityDownloadPrefixBase + version + "-"
	rest, ok := strings.CutPrefix(rawURL, expectedPrefix)
	if !ok {
		return fmt.Errorf("unexpected Antigravity download URL %q", rawURL)
	}
	loc := antigravityBuildIDPattern.FindStringIndex(rest)
	if loc == nil {
		return fmt.Errorf("unexpected Antigravity download URL %q", rawURL)
	}
	expectedTail := fmt.Sprintf("%s-%s%s/cli_%s_%s%s.%s", goos, folderArch, folderSuffix, osSlug, cpu, suffix, ext)
	if rest[loc[1]:] != expectedTail {
		return fmt.Errorf("unexpected Antigravity download URL %q", rawURL)
	}
	return nil
}

// EnsureAntigravity returns an installed Antigravity server, downloading the
// official Antigravity CLI when none is installed on this machine.
func EnsureAntigravity(ctx context.Context, output io.Writer) (AntigravityInstall, error) {
	install, err := FindAntigravity()
	if err == nil {
		return install, nil
	}
	if !errors.Is(err, ErrAntigravityNotInstalled) {
		return AntigravityInstall{}, err
	}
	return DownloadAntigravity(ctx, output)
}

// DownloadAntigravity downloads, verifies, and installs the official
// Antigravity CLI into Pearl's managed tools directory.
func DownloadAntigravity(ctx context.Context, output io.Writer) (AntigravityInstall, error) {
	if output == nil {
		output = io.Discard
	}
	musl := antigravityDetectMusl()
	target, err := antigravityManifestTarget(runtime.GOOS, runtime.GOARCH, musl)
	if err != nil {
		return AntigravityInstall{}, err
	}
	asset, err := fetchAntigravityManifest(ctx, target, runtime.GOOS, runtime.GOARCH, musl)
	if err != nil {
		return AntigravityInstall{}, err
	}
	managedDir, err := pearlAntigravityDir()
	if err != nil {
		return AntigravityInstall{}, fmt.Errorf("resolve Antigravity install directory: %w", err)
	}
	versionsDir := filepath.Join(managedDir, "versions")
	if isSymlinkPath(managedDir) || isSymlinkPath(versionsDir) {
		return AntigravityInstall{}, fmt.Errorf("refusing to install Antigravity into symlinked directory %s", managedDir)
	}
	if err := os.MkdirAll(versionsDir, 0o700); err != nil {
		return AntigravityInstall{}, fmt.Errorf("create Antigravity directory: %w", err)
	}
	releaseID := asset.SHA512[:64]
	destDir := filepath.Join(versionsDir, releaseID)
	destBinary := filepath.Join(destDir, asset.ExecutableName)

	// Reuse an already-installed copy of this exact release if present.
	if existingValidExecutable(destDir, destBinary) {
		if err := writeActiveAntigravityRelease(managedDir, releaseID); err != nil {
			return AntigravityInstall{}, err
		}
		pruneInactiveAntigravityReleases(versionsDir, releaseID)
		return AntigravityInstall{Server: destBinary, CLI: true}, nil
	}

	fmt.Fprintf(output, "Downloading Antigravity CLI %s for %s/%s...\n", asset.Version, runtime.GOOS, runtime.GOARCH)
	stagingDir, err := os.MkdirTemp(versionsDir, ".install-*")
	if err != nil {
		return AntigravityInstall{}, fmt.Errorf("create Antigravity staging directory: %w", err)
	}
	defer func() {
		unlockAntigravityDir(stagingDir)
		_ = os.RemoveAll(stagingDir)
	}()

	downloadPath := filepath.Join(stagingDir, "download")
	downloadedBytes, err := downloadAntigravityFile(ctx, asset.URL, downloadPath, asset.SHA512)
	if err != nil {
		return AntigravityInstall{}, err
	}

	runtimeDir := filepath.Join(stagingDir, "runtime")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		return AntigravityInstall{}, fmt.Errorf("create Antigravity runtime directory: %w", err)
	}
	stagedBinary := filepath.Join(runtimeDir, asset.ExecutableName)
	if asset.Format == "tar.gz" {
		if err := extractAntigravityTarGz(downloadPath, asset.ExecutableName, stagedBinary); err != nil {
			return AntigravityInstall{}, err
		}
		_ = os.Remove(downloadPath)
	} else {
		if err := os.Rename(downloadPath, stagedBinary); err != nil {
			return AntigravityInstall{}, fmt.Errorf("stage Antigravity executable: %w", err)
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(stagedBinary, 0o555); err != nil {
			return AntigravityInstall{}, fmt.Errorf("set Antigravity permissions: %w", err)
		}
	}

	if _, statErr := os.Lstat(destDir); statErr == nil && !existingValidExecutable(destDir, destBinary) {
		unlockAntigravityDir(destDir)
		_ = os.RemoveAll(destDir)
	}
	if err := os.Rename(runtimeDir, destDir); err != nil {
		// Another install may have published the same release concurrently.
		if !existingValidExecutable(destDir, destBinary) {
			return AntigravityInstall{}, fmt.Errorf("install Antigravity release: %w", err)
		}
	} else if runtime.GOOS != "windows" {
		_ = os.Chmod(destDir, 0o500)
	}

	if err := writeActiveAntigravityRelease(managedDir, releaseID); err != nil {
		return AntigravityInstall{}, err
	}
	pruneInactiveAntigravityReleases(versionsDir, releaseID)
	fmt.Fprintf(output, "Installed Antigravity CLI %s (%.1f MiB).\n", asset.Version, float64(downloadedBytes)/(1024*1024))
	return AntigravityInstall{Server: destBinary, CLI: true}, nil
}

func existingValidExecutable(dir, binary string) bool {
	if isSymlinkPath(dir) || isSymlinkPath(binary) {
		return false
	}
	info, err := os.Stat(binary)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return false
	}
	if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
		return false
	}
	return true
}

func fetchAntigravityManifest(ctx context.Context, target, goos, goarch string, musl bool) (antigravityReleaseAsset, error) {
	manifestURL := strings.TrimRight(antigravityManifestBase, "/") + "/" + target + ".json"
	if err := validateAntigravityDownloadURL(manifestURL); err != nil {
		return antigravityReleaseAsset{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return antigravityReleaseAsset{}, err
	}
	response, err := antigravityManifestHTTP.Do(request)
	if err != nil {
		return antigravityReleaseAsset{}, fmt.Errorf("fetch Antigravity release manifest: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return antigravityReleaseAsset{}, fmt.Errorf("fetch Antigravity release manifest: HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxAntigravityManifestBytes+1))
	if err != nil {
		return antigravityReleaseAsset{}, fmt.Errorf("read Antigravity release manifest: %w", err)
	}
	if len(data) > maxAntigravityManifestBytes {
		return antigravityReleaseAsset{}, errors.New("Antigravity release manifest exceeded maximum size")
	}
	return parseAntigravityManifest(data, goos, goarch, musl)
}

func downloadAntigravityFile(ctx context.Context, rawURL, destination, expectedSHA512 string) (int64, error) {
	if err := validateAntigravityDownloadURL(rawURL); err != nil {
		return 0, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	response, err := antigravityDownloadHTTP.Do(request)
	if err != nil {
		return 0, fmt.Errorf("download Antigravity CLI: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("download Antigravity CLI: HTTP %d", response.StatusCode)
	}
	if response.ContentLength > maxAntigravityDownloadBytes {
		return 0, fmt.Errorf("Antigravity download exceeds maximum allowed size of %d bytes", maxAntigravityDownloadBytes)
	}
	file, err := os.OpenFile(destination, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return 0, fmt.Errorf("create Antigravity download file: %w", err)
	}
	hasher := sha512.New()
	limited := io.LimitReader(response.Body, maxAntigravityDownloadBytes+1)
	written, copyErr := io.Copy(io.MultiWriter(file, hasher), limited)
	closeErr := file.Close()
	if copyErr != nil {
		return 0, fmt.Errorf("download Antigravity CLI: %w", copyErr)
	}
	if closeErr != nil {
		return 0, fmt.Errorf("save Antigravity download: %w", closeErr)
	}
	if written == 0 {
		return 0, errors.New("Antigravity download was empty")
	}
	if written > maxAntigravityDownloadBytes {
		return 0, fmt.Errorf("Antigravity download exceeds maximum allowed size of %d bytes", maxAntigravityDownloadBytes)
	}
	actual := hex.EncodeToString(hasher.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(actual), []byte(expectedSHA512)) != 1 {
		return 0, errors.New("Antigravity download failed SHA-512 checksum verification; nothing was installed")
	}
	return written, nil
}

func extractAntigravityTarGz(archivePath, expectedName, destination string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open Antigravity archive: %w", err)
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return fmt.Errorf("decompress Antigravity archive: %w", err)
	}
	defer gz.Close()

	reader := tar.NewReader(gz)
	extracted := false
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read Antigravity archive: %w", err)
		}
		if header.Typeflag == tar.TypeDir && (header.Name == "." || header.Name == "./") {
			continue
		}
		name := strings.TrimPrefix(header.Name, "./")
		if extracted || header.Typeflag != tar.TypeReg || name != expectedName || strings.ContainsAny(name, `/\`) {
			return fmt.Errorf("unexpected entry %q in Antigravity archive", header.Name)
		}
		out, err := os.OpenFile(destination, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o700)
		if err != nil {
			return fmt.Errorf("create Antigravity executable: %w", err)
		}
		written, copyErr := io.Copy(out, io.LimitReader(reader, maxAntigravityExecutableBytes+1))
		closeErr := out.Close()
		if copyErr != nil {
			return fmt.Errorf("extract Antigravity executable: %w", copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("write Antigravity executable: %w", closeErr)
		}
		if written == 0 {
			return errors.New("extracted Antigravity executable is empty")
		}
		if written > maxAntigravityExecutableBytes {
			return fmt.Errorf("extracted Antigravity executable exceeds maximum allowed size of %d bytes", maxAntigravityExecutableBytes)
		}
		extracted = true
	}
	if !extracted {
		return fmt.Errorf("Antigravity archive did not contain %s", expectedName)
	}
	return nil
}

func writeActiveAntigravityRelease(managedDir, releaseID string) error {
	payload, err := json.Marshal(struct {
		ReleaseID string `json:"releaseId"`
	}{ReleaseID: releaseID})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(managedDir, "active.json.*")
	if err != nil {
		return fmt.Errorf("write Antigravity release record: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(append(payload, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write Antigravity release record: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("set Antigravity release record permissions: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("save Antigravity release record: %w", err)
	}
	if err := os.Rename(tmpPath, filepath.Join(managedDir, "active.json")); err != nil {
		return fmt.Errorf("activate Antigravity release: %w", err)
	}
	return nil
}

func pruneInactiveAntigravityReleases(versionsDir, activeReleaseID string) {
	entries, err := os.ReadDir(versionsDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == activeReleaseID || !t3ReleaseID.MatchString(name) {
			continue
		}
		directory := filepath.Join(versionsDir, name)
		unlockAntigravityDir(directory)
		_ = os.RemoveAll(directory)
	}
}

func unlockAntigravityDir(directory string) {
	if runtime.GOOS == "windows" || isSymlinkPath(directory) {
		return
	}
	_ = os.Chmod(directory, 0o700)
	entries, err := os.ReadDir(directory)
	if err != nil {
		return
	}
	for _, entry := range entries {
		child := filepath.Join(directory, entry.Name())
		if isSymlinkPath(child) {
			continue
		}
		if entry.IsDir() {
			unlockAntigravityDir(child)
		} else {
			_ = os.Chmod(child, 0o600)
		}
	}
}
