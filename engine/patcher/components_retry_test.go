package patcher

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestDownloadComponentsWithSpecs_ReextractsExistingValidZip(t *testing.T) {
	toolsDir := t.TempDir()
	zipName := "platform-tools-test.zip"
	zipPath := filepath.Join(toolsDir, zipName)

	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	fw, err := zw.Create("platform-tools/adb")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte("fake-adb-binary")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zf.Close(); err != nil {
		t.Fatal(err)
	}

	sha, err := ComputeFileSHA256(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(zipPath)
	if err != nil {
		t.Fatal(err)
	}

	spec := ComponentSpec{
		ID:       "platform-tools",
		FileName: zipName,
		Size:     fi.Size(),
		SHA256:   sha,
	}

	// Simulate retry after a prior extraction failure: archive exists with valid SHA-256,
	// but platform-tools/adb has NOT been extracted yet.
	if err := DownloadComponentsWithSpecs(context.Background(), toolsDir, []ComponentSpec{spec}, nil, nil); err != nil {
		t.Fatalf("DownloadComponentsWithSpecs failed: %v", err)
	}
	adbPath := filepath.Join(toolsDir, "platform-tools", "adb")
	got, err := os.ReadFile(adbPath)
	if err != nil {
		t.Fatalf("expected existing valid zip to be extracted to %s: %v", adbPath, err)
	}
	if string(got) != "fake-adb-binary" {
		t.Fatalf("unexpected extracted content: %q", string(got))
	}
}
