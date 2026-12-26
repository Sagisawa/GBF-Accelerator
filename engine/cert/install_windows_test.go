//go:build windows

package cert

import (
	"crypto/sha1"
	"crypto/x509"
	"encoding/hex"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func firstMachineRootCert(t *testing.T) (sha1Hex string, commonName string) {
	t.Helper()
	store := openReadOnlyRootStore(certSystemStoreLocalMachine)
	if store == 0 {
		t.Skip("could not open Local Machine ROOT store")
	}
	defer procCertCloseStore.Call(store, 0)

	var prev *syscall.CertContext
	for {
		cur, err := syscall.CertEnumCertificatesInStore(syscall.Handle(store), prev)
		if err != nil || cur == nil {
			break
		}
		der := unsafe.Slice(cur.EncodedCert, cur.Length)
		parsed, parseErr := x509.ParseCertificate(der)
		if parseErr == nil && strings.TrimSpace(parsed.Subject.CommonName) != "" {
			sum := sha1.Sum(der)
			sha1Hex = strings.ToUpper(hex.EncodeToString(sum[:]))
			commonName = strings.TrimSpace(parsed.Subject.CommonName)
			_ = syscall.CertFreeCertificateContext(cur)
			return sha1Hex, commonName
		}
		prev = cur
	}
	t.Skip("no parseable certificate found in Local Machine ROOT store")
	return "", ""
}

func TestWindowsNativeRootStoreLookupPositiveAndNegative(t *testing.T) {
	sha1Hex, commonName := firstMachineRootCert(t)

	if !storeContainsCertBySHA1(certSystemStoreLocalMachine, sha1Hex) {
		t.Fatalf("expected Local Machine ROOT store to contain enumerated cert %s", sha1Hex)
	}
	if !storeContainsCertBySHA1(certSystemStoreCurrentUser, sha1Hex) {
		t.Fatalf("expected Current User logical ROOT store to also see machine cert %s", sha1Hex)
	}
	if !storeContainsCertBySubject(certSystemStoreLocalMachine, commonName) {
		t.Fatalf("expected subject lookup to match %q", commonName)
	}

	store := detectCAStore(sha1Hex)
	if store != "HKLM" && store != "HKCU" {
		t.Fatalf("expected detectCAStore(%s) to return HKLM or HKCU, got %q", sha1Hex, store)
	}
	if !isCAInstalled(sha1Hex, "") {
		t.Fatalf("expected isCAInstalled(%s) to be true", sha1Hex)
	}

	// Negative cases: absent thumbprint, all-zeros (must NOT match index 0 like certutil),
	// malformed hex, and nonexistent subject name.
	for _, absent := range []string{
		"",
		"   ",
		"not-a-valid-sha1",
		"0000000000000000000000000000000000000000",
		"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	} {
		if got := detectCAStore(absent); got != "" {
			t.Errorf("detectCAStore(%q) = %q, want empty", absent, got)
		}
		if isCAInstalled(absent, "") {
			t.Errorf("isCAInstalled(%q) = true, want false", absent)
		}
	}

	if storeContainsCertBySubject(certSystemStoreCurrentUser, "GBF Nonexistent Test Root CA 99999") {
		t.Errorf("expected nonexistent subject name not to match")
	}
}

func TestWindowsNativeCertStatusLookupLatency(t *testing.T) {
	tempDir := t.TempDir()
	mgr, err := NewManager(tempDir)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	mgr.InvalidateInstallCache()
	InvalidateLegacyCAInstallCache()

	start := time.Now()
	installed, store := mgr.GetInstallStatus()
	_ = CheckLegacyLeakedCAInstalled()
	elapsed := time.Since(start)

	if installed || store != "" {
		t.Fatalf("fresh temp CA should not be installed, got installed=%v store=%q", installed, store)
	}
	// Native Win32 Registry + CryptoAPI lookup should complete in milliseconds
	// (previously 12 sequential reg.exe/certutil.exe subprocesses took 200ms-3000ms+).
	if elapsed > 500*time.Millisecond {
		t.Errorf("expected native Win32 cert status lookup under 500ms, took %v", elapsed)
	}
}
