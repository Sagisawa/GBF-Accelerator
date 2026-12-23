//go:build windows

package cert

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func assertStrictProtectedSDDL(t *testing.T, path string, inheritable bool) {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatalf("abs %s: %v", path, err)
	}
	userSID, err := getCurrentUserSIDString()
	if err != nil {
		t.Fatalf("getCurrentUserSIDString: %v", err)
	}
	want := buildProtectedSDDL(userSID, inheritable)
	pathPtr, err := syscall.UTF16PtrFromString(abs)
	if err != nil {
		t.Fatalf("utf16 %s: %v", abs, err)
	}
	got, err := readObjectDACLSDDL(pathPtr)
	if err != nil {
		t.Fatalf("readObjectDACLSDDL(%s): %v", abs, err)
	}
	if !sddlMatchesProtectedDACL(got, want) {
		t.Fatalf("unexpected DACL SDDL for %s:\n got: %s\nwant: %s", abs, got, want)
	}
}

func TestPrivateKeyPermissions_GenerateRepairAndRegenerate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "CA [test] & keys")
	m, err := NewManager(dir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	before := m.GetFingerprintSHA256()
	key := filepath.Join(dir, "ca.key")

	assertStrictProtectedSDDL(t, dir, true)
	assertStrictProtectedSDDL(t, key, false)

	// Simulate a legacy key with a broad Everyone:R grant.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "icacls.exe", key, "/grant", "*S-1-1-0:R").CombinedOutput(); err != nil {
		t.Fatalf("seed broad ACL: %v\n%s", err, out)
	}
	keyPtr, err := syscall.UTF16PtrFromString(key)
	if err != nil {
		t.Fatal(err)
	}
	broadSDDL, err := readObjectDACLSDDL(keyPtr)
	if err != nil {
		t.Fatalf("read seeded SDDL: %v", err)
	}
	if !strings.Contains(strings.ToUpper(broadSDDL), ";;;WD)") && !strings.Contains(strings.ToUpper(broadSDDL), ";;;S-1-1-0)") {
		t.Fatalf("expected seeded Everyone ACE in SDDL, got: %s", broadSDDL)
	}

	// Reloading must repair ACLs without replacing the existing CA.
	m2, err := NewManager(dir)
	if err != nil {
		t.Fatalf("NewManager repair: %v", err)
	}
	if m2.GetFingerprintSHA256() != before {
		t.Fatal("permission repair unexpectedly replaced existing CA")
	}
	assertStrictProtectedSDDL(t, dir, true)
	assertStrictProtectedSDDL(t, key, false)

	// Regenerating CA must keep strict ACLs on both directory and key.
	if err := m2.RegenerateCA(); err != nil {
		t.Fatalf("RegenerateCA: %v", err)
	}
	if m2.GetFingerprintSHA256() == before {
		t.Fatal("RegenerateCA did not generate a new CA")
	}
	assertStrictProtectedSDDL(t, dir, true)
	assertStrictProtectedSDDL(t, key, false)
}

func TestPrivateKeyPermissions_RejectsDirectoryJunction(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "real_target")
	if err := os.MkdirAll(target, 0755); err != nil {
		t.Fatal(err)
	}
	junction := filepath.Join(base, "certs_junction")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "cmd.exe", "/c", "mklink", "/J", junction, target).CombinedOutput(); err != nil {
		t.Fatalf("create junction: %v\n%s", err, out)
	}

	_, err := NewManager(junction)
	if err == nil {
		t.Fatal("expected NewManager to reject a directory junction reparse point")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "reparse point") {
		t.Fatalf("expected reparse point error, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(target, "ca.key")); !os.IsNotExist(statErr) {
		t.Fatalf("ca.key must not be written through a reparse point (stat err=%v)", statErr)
	}
}

func TestPrivateKeyPermissions_BuildProtectedSDDLDeduplicates(t *testing.T) {
	if got, want := buildProtectedSDDL("S-1-5-18", true), "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"; got != want {
		t.Fatalf("SYSTEM dir SDDL = %q, want %q", got, want)
	}
	if got, want := buildProtectedSDDL("S-1-5-32-544", false), "D:P(A;;FA;;;BA)(A;;FA;;;SY)"; got != want {
		t.Fatalf("Administrators file SDDL = %q, want %q", got, want)
	}
	want := "D:P(A;;FA;;;SY)(A;;FA;;;BA)"
	if !sddlMatchesProtectedDACL("D:PAI(A;;FA;;;SY)(A;;FA;;;BA)", want) {
		t.Fatal("expected D:PAI with matching ACEs to match protected DACL")
	}
	if sddlMatchesProtectedDACL("D:AI(A;;FA;;;SY)(A;;FA;;;BA)", want) {
		t.Fatal("unprotected D:AI must not match protected DACL")
	}
	if sddlMatchesProtectedDACL("D:PAI(A;;FA;;;SY)(A;;FA;;;BA)(A;;FR;;;WD)", want) {
		t.Fatal("extra Everyone ACE must not match protected DACL")
	}
}

func TestPrivateKeyPermissions_ReparseTagClassification(t *testing.T) {
	// Name-surrogate tags (links/redirections) must be rejected.
	for _, tag := range []uint32{
		0xA0000003, // IO_REPARSE_TAG_MOUNT_POINT (directory junction)
		0xA000000C, // IO_REPARSE_TAG_SYMLINK
	} {
		if !isNameSurrogateReparseTag(tag) {
			t.Fatalf("expected reparse tag 0x%08x to be rejected as name surrogate", tag)
		}
	}
	// Non-surrogate filter tags (OneDrive Files On-Demand, CompactOS WOF, Dedup) must be allowed.
	for _, tag := range []uint32{
		0x9000001A, // IO_REPARSE_TAG_CLOUD
		0x9000301A, // IO_REPARSE_TAG_CLOUD_3
		0x80000017, // IO_REPARSE_TAG_WOF (CompactOS)
		0x80000013, // IO_REPARSE_TAG_DEDUP
	} {
		if isNameSurrogateReparseTag(tag) {
			t.Fatalf("expected non-surrogate filter tag 0x%08x to be allowed", tag)
		}
	}
}

func TestPrivateKeyPermissions_UnsupportedACLErrorClassification(t *testing.T) {
	if !isUnsupportedACLError(errWinNotSupported) {
		t.Fatal("ERROR_NOT_SUPPORTED should be classified as unsupported ACL filesystem")
	}
	if !isUnsupportedACLError(errWinInvalidFunction) {
		t.Fatal("ERROR_INVALID_FUNCTION should be classified as unsupported ACL filesystem")
	}
	if isUnsupportedACLError(syscall.ERROR_ACCESS_DENIED) {
		t.Fatal("ERROR_ACCESS_DENIED must not be ignored")
	}
}

func TestPrivateKeyPermissions_NativeFastPathLatency(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "fast_acl")
	if _, err := NewManager(dir); err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	start := time.Now()
	for i := 0; i < 20; i++ {
		if err := protectPrivateKeyDirectory(dir); err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
	}
	elapsed := time.Since(start)
	t.Logf("20 native Win32 ACL checks completed in %v", elapsed)
	if elapsed > 200*time.Millisecond {
		t.Fatalf("20 native ACL checks took %v; expected sub-millisecond Win32 calls without subprocess overhead", elapsed)
	}
}
