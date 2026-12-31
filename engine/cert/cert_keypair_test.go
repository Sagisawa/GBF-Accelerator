package cert

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseCA_RejectsMismatchedKeyPair(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()

	_, _, certPEM1, err := generateCA(filepath.Join(dir1, "ca.crt"), filepath.Join(dir1, "ca.key"))
	if err != nil {
		t.Fatalf("generateCA 1 failed: %v", err)
	}
	_, _, _, err = generateCA(filepath.Join(dir2, "ca.crt"), filepath.Join(dir2, "ca.key"))
	if err != nil {
		t.Fatalf("generateCA 2 failed: %v", err)
	}
	keyPEM2, err := os.ReadFile(filepath.Join(dir2, "ca.key"))
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := parseCA(certPEM1, keyPEM2); err == nil {
		t.Fatal("expected parseCA to reject mismatched cert/key pair")
	}

	keyPEM1, err := os.ReadFile(filepath.Join(dir1, "ca.key"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := parseCA(certPEM1, keyPEM1); err != nil {
		t.Fatalf("expected parseCA to accept matching cert/key pair, got: %v", err)
	}
}
