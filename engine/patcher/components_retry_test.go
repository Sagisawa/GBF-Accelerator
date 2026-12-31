package patcher

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestDownloadComponentsWithSpecs_ReextractsExistingValidZip(t *testing.T) {
	toolsDir := t.TempDir()
	zipName := "platform-tools-test.zip"
	zipPath := filepath.Join(toolsDir, zipName)
	adbName := "adb"
	if runtime.GOOS == "windows" {
		adbName = "adb.exe"
	}

	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	fw, err := zw.Create("platform-tools/" + adbName)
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
	// but platform-tools/adb(.exe) has NOT been extracted yet.
	if err := DownloadComponentsWithSpecs(context.Background(), toolsDir, []ComponentSpec{spec}, nil, nil); err != nil {
		t.Fatalf("DownloadComponentsWithSpecs failed: %v", err)
	}
	adbPath := filepath.Join(toolsDir, "platform-tools", adbName)
	got, err := os.ReadFile(adbPath)
	if err != nil {
		t.Fatalf("expected existing valid zip to be extracted to %s: %v", adbPath, err)
	}
	if string(got) != "fake-adb-binary" {
		t.Fatalf("unexpected extracted content: %q", string(got))
	}

	// Idempotency: once adb(.exe) exists, re-running must skip redundant re-extraction.
	if err := os.WriteFile(adbPath, []byte("already-extracted"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := DownloadComponentsWithSpecs(context.Background(), toolsDir, []ComponentSpec{spec}, nil, nil); err != nil {
		t.Fatalf("second DownloadComponentsWithSpecs failed: %v", err)
	}
	got2, err := os.ReadFile(adbPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got2) != "already-extracted" {
		t.Fatalf("expected existing extracted binary to be preserved, got %q", string(got2))
	}
}

func TestDownloadComponentsWithSpecs_ReextractFailureReportsProgressError(t *testing.T) {
	toolsDir := t.TempDir()
	zipName := "platform-tools-bad.zip"
	zipPath := filepath.Join(toolsDir, zipName)
	content := []byte("not-a-valid-zip")
	if err := os.WriteFile(zipPath, content, 0644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	spec := ComponentSpec{
		ID:       "platform-tools",
		FileName: zipName,
		Size:     int64(len(content)),
		SHA256:   hex.EncodeToString(sum[:]),
	}

	var last DownloadProgress
	var called bool
	err := DownloadComponentsWithSpecs(context.Background(), toolsDir, []ComponentSpec{spec}, nil, func(p DownloadProgress) {
		last = p
		called = true
	})
	if err == nil {
		t.Fatal("expected error for corrupt zip re-extraction")
	}
	if !called || last.Active || last.Stage != "error" || last.Error == "" {
		t.Fatalf("expected error progress callback, got called=%v progress=%+v", called, last)
	}
}

func TestDownloadComponentsWithSpecs_ChecksumMismatchPreservesExistingTarget(t *testing.T) {
	toolsDir := t.TempDir()
	fileName := "module.apk"
	targetPath := filepath.Join(toolsDir, fileName)
	existing := []byte("previous-valid-file")
	if err := os.WriteFile(targetPath, existing, 0644); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("corrupted-download"))
	}))
	defer ts.Close()

	expectedSum := sha256.Sum256([]byte("expected-new-file"))
	spec := ComponentSpec{
		ID:       "module",
		FileName: fileName,
		Size:     int64(len("corrupted-download")),
		SHA256:   hex.EncodeToString(expectedSum[:]),
	}

	err := DownloadComponentsWithSpecs(context.Background(), toolsDir, []ComponentSpec{spec}, map[string]string{"module": ts.URL}, nil)
	if err == nil {
		t.Fatal("expected checksum mismatch error")
	}
	got, readErr := os.ReadFile(targetPath)
	if readErr != nil {
		t.Fatalf("expected existing target preserved after checksum mismatch: %v", readErr)
	}
	if string(got) != string(existing) {
		t.Fatalf("expected target content %q, got %q", string(existing), string(got))
	}
}
