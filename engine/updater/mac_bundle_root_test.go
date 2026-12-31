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

func TestMacBundleRoot_CleansRedundantSeparatorsBeforeSlicing(t *testing.T) {
	sep := string(filepath.Separator)
	exe := sep + "Users" + sep + sep + "dev" + sep + "tools.app" + sep + sep + "GBF_Accelerator.app" + sep + "Contents" + sep + "MacOS" + sep + "GBF_Accelerator"
	got, err := macBundleRoot(exe)
	if err != nil {
		t.Fatalf("macBundleRoot returned error: %v", err)
	}
	want := filepath.Clean(filepath.Join(sep+"Users", "dev", "tools.app", "GBF_Accelerator.app"))
	if got != want {
		t.Fatalf("expected %q, got %q", want, got)
	}
}
