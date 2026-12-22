//go:build windows

package cert

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func runACLCheck(t *testing.T, key string, requireProtected bool) {
	t.Helper()
	const script = `$ErrorActionPreference='Stop'
$sid=[Security.Principal.WindowsIdentity]::GetCurrent().User.Value
$dir=[IO.Path]::GetDirectoryName($env:GBF_TEST_KEY)
$dirACL=[IO.Directory]::GetAccessControl($dir)
if (-not $dirACL.AreAccessRulesProtected) { throw 'Directory inherits permissions' }
$keyACL=[IO.File]::GetAccessControl($env:GBF_TEST_KEY)
if ($env:GBF_TEST_PROTECTED -eq '1' -and -not $keyACL.AreAccessRulesProtected) { throw 'ACL is inherited' }
foreach ($acl in @($dirACL,$keyACL)) {
  $allowed=@($sid,'S-1-5-18','S-1-5-32-544')
  $rules=$acl.GetAccessRules($true,$true,[Security.Principal.SecurityIdentifier])
  foreach ($rule in $rules) {
    if ($rule.IdentityReference.Value -notin $allowed) { throw 'Unexpected principal' }
    if ($rule.AccessControlType -ne 'Allow' -or $rule.FileSystemRights -ne 'FullControl') { throw 'Wrong access' }
  }
  foreach ($id in $allowed) {
    if ($id -notin $rules.IdentityReference.Value) { throw 'Missing principal' }
  }
}`
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = append(os.Environ(), "GBF_TEST_KEY="+key)
	if requireProtected {
		cmd.Env = append(cmd.Env, "GBF_TEST_PROTECTED=1")
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("verify ACL: %v: %s", err, out)
	}
}

func TestPrivateKeyPermissionsRepair(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "CA [test] & keys")
	m, err := NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	before := m.GetFingerprintSHA256()
	key := filepath.Join(dir, "ca.key")
	runACLCheck(t, key, false)
	// Simulate a key copied from an old installation with a broad read grant.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "icacls.exe", key, "/grant", "*S-1-1-0:R").CombinedOutput(); err != nil {
		t.Fatalf("seed ACL: %v: %s", err, out)
	}
	m, err = NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m.GetFingerprintSHA256() != before {
		t.Fatal("permission repair replaced existing CA")
	}
	runACLCheck(t, key, true)
	if err := m.RegenerateCA(); err != nil {
		t.Fatal(err)
	}
	runACLCheck(t, key, true)
}
