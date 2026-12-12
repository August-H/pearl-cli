//go:build darwin

package workspacepath

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCanonicalFoldsUnicodeNormalizationOnDarwin(t *testing.T) {
	base := t.TempDir()
	nfc := filepath.Join(base, "Jos\u00e9")
	nfd := filepath.Join(base, "Jose\u0301")
	if err := os.Mkdir(nfc, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(nfd); err != nil {
		t.Skipf("filesystem is not normalization-insensitive: %v", err)
	}
	fromNFC, err := Canonical(nfc)
	if err != nil {
		t.Fatal(err)
	}
	fromNFD, err := Canonical(nfd)
	if err != nil {
		t.Fatal(err)
	}
	if fromNFC != fromNFD {
		t.Fatalf("Canonical differs: NFC=%q NFD=%q", fromNFC, fromNFD)
	}
	if !ContainsPath(nfc, filepath.Join(nfd, "secret")) || !ContainsPath(nfd, filepath.Join(nfc, "secret")) {
		t.Fatal("ContainsPath missed an NFC/NFD alias")
	}

	config := filepath.Join(base, "Jos\u00e9", "pearl")
	if err := os.Mkdir(config, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PEARL_CONFIG_DIR", config)
	if !Denied(filepath.Join(base, "Jose\u0301", "pearl", "pearl.db")) {
		t.Fatal("NFD alias of the Pearl config directory was not denied")
	}
}
