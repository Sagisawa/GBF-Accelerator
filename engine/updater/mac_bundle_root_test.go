package updater

import (
	"path/filepath"
	"testing"
)

func TestMacBundleRoot_UsesEnclosingAppBundle(t *testing.T) {
	exe := filepath.Join("/Users/dev/tools.app", "GBF_Accelerator.app", "Contents", "MacOS", "GBF_Accelerator")
	got, err := macBundleRoot(exe)
	if err != nil {
		t.Fatalf("macBundleRoot returned error: %v", err)
	}
	want := filepath.Clean(filepath.Join("/Users/dev/tools.app", "GBF_Accelerator.app"))
	if got != want {
		t.Fatalf("expected %q, got %q", want, got)
	}
}
