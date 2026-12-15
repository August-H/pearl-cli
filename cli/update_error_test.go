package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/fynelabs/selfupdate"
)

func TestUpdatePreservesApplyError(t *testing.T) {
	asset := "pearl-" + runtime.GOOS + "-" + runtime.GOARCH + exeSuffix()
	manifest := strings.Repeat("0", 64) + "  " + asset + "\n"
	fakeUpdateVerifier(t, asset, manifest, nil)
	var endpoint string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			fmt.Fprintf(w, `{"tag_name":"v99.0.0","assets":[{"name":%q,"browser_download_url":%q},{"name":%q,"browser_download_url":%q}]}`, asset, endpoint+"/binary", asset+".sha256", endpoint+"/checksum")
		case "/checksum":
			fmt.Fprint(w, manifest)
		default:
			fmt.Fprint(w, "synthetic binary")
		}
	}))
	defer server.Close()
	endpoint = server.URL
	restoreUpdateEndpoints(t, endpoint+"/latest", server.Client())
	previousApply := applyUpdate
	defer func() { applyUpdate = previousApply }()
	target := filepath.Join(t.TempDir(), asset)
	if err := os.WriteFile(target, []byte("previous version"), 0o700); err != nil {
		t.Fatal(err)
	}
	applyUpdate = func(body io.Reader, opts selfupdate.Options) error {
		opts.TargetPath = target
		return selfupdate.Apply(body, opts)
	}
	_, stderr, code := captureUpdateOutput(t, func() int { return installLatestRelease(true) })
	if code != 1 || !strings.Contains(stderr, "wrong checksum") {
		t.Fatalf("update failure loses original error: code=%d stderr=%q", code, stderr)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "previous version" {
		t.Fatalf("failed update changed binary: %q, %v", data, err)
	}
}
