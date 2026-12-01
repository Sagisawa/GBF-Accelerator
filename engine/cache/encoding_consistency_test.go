package cache

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestNormalizeContentEncoding(t *testing.T) {
	gz := gzipBytes([]byte("console.log(1);"))
	zstd := []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x00, 0x00, 0x00}
	plain := []byte("define([],function(){});")
	// Brotli has no stable magic number; 0x0b is a typical brotli stream start.
	brLike := []byte{0x0b, 0x02, 0x80, 0x68, 0x65}

	cases := []struct {
		name   string
		data   []byte
		ce     string
		wantCE string
		wantOK bool
	}{
		{"gzip_empty_tag_backfills", gz, "", "gzip", true},
		{"gzip_matching_tag_kept", gz, "gzip", "gzip", true},
		{"gzip_uppercase_tag_normalized", gz, "GZIP", "gzip", true},
		{"gzip_conflicting_br_rejected", gz, "br", "br", false},
		{"zstd_empty_tag_backfills", zstd, "", "zstd", true},
		{"zstd_matching_tag_kept", zstd, "zstd", "zstd", true},
		{"zstd_conflicting_gzip_rejected", zstd, "gzip", "gzip", false},
		{"plain_empty_tag_kept", plain, "", "", true},
		{"plain_declared_gzip_stripped", plain, "gzip", "", true},
		{"brotli_like_with_br_kept", brLike, "br", "br", true},
		{"brotli_like_empty_tag_kept", brLike, "", "", true},
		{"brotli_like_declared_gzip_rejected", brLike, "gzip", "gzip", false},
		{"nil_data_empty_tag_kept", nil, "", "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotCE, gotOK := NormalizeContentEncoding(tc.data, tc.ce)
			if gotOK != tc.wantOK {
				t.Fatalf("ok = %v, want %v", gotOK, tc.wantOK)
			}
			if gotCE != tc.wantCE {
				t.Fatalf("ce = %q, want %q", gotCE, tc.wantCE)
			}
		})
	}
}

// TestNormalizeContentEncoding_GzipNeverServedUntagged is the regression guard for
// the reported field failure: a gzip payload stored with no Content-Encoding would
// be served as an untagged compressed stream and crash V8 with a line-1 syntax
// error. The backfill must always attach the gzip tag.
func TestNormalizeContentEncoding_GzipNeverServedUntagged(t *testing.T) {
	gz := gzipBytes([]byte(`define(["jquery","backbone"],function(a,b){});`))

	ce, ok := NormalizeContentEncoding(gz, "")
	if !ok {
		t.Fatal("gzip payload with empty tag must remain cacheable after backfill")
	}
	if ce != "gzip" {
		t.Fatalf("expected gzip tag to be backfilled, got %q", ce)
	}

	// And it must stay cacheable once the tag is present.
	if ce2, ok2 := NormalizeContentEncoding(gz, ce); !ok2 || ce2 != "gzip" {
		t.Fatalf("gzip with gzip tag must be accepted, got ce=%q ok=%v", ce2, ok2)
	}
}

// TestSaveRAM_NormalizesGzipTag verifies the RAM admission path end to end: a gzip
// payload with no Content-Encoding header is stored with a backfilled gzip tag, and
// a gzip payload falsely declared as brotli is rejected instead of cached.
func TestSaveRAM_NormalizesGzipTag(t *testing.T) {
	mgr := NewManager(t.TempDir(), 16)
	defer mgr.Close()

	gz := gzipBytes([]byte(`define(["jquery"],function(a){});`))

	item, ok := mgr.SaveRAMValidatedWithNamespace("gbf", "assets/test/manifest/x.js",
		map[string]string{"content-type": "application/javascript"}, gz)
	if !ok || item == nil {
		t.Fatal("expected gzip payload with empty tag to be cached after backfill")
	}
	if item.ContentEncoding != "gzip" {
		t.Fatalf("expected backfilled gzip tag, got %q", item.ContentEncoding)
	}

	if _, ok := mgr.SaveRAMValidatedWithNamespace("gbf", "assets/test/manifest/y.js",
		map[string]string{"content-type": "application/javascript", "content-encoding": "br"}, gz); ok {
		t.Fatal("gzip payload declared as br must be refused, not cached")
	}
}

// TestAuditAndRepair_EncodingConsistency verifies the health check enforces the same
// CE/body invariant as the write and load paths: a missing tag is repaired in place,
// while a contradictory tag evicts the entry.
func TestAuditAndRepair_EncodingConsistency(t *testing.T) {
	dir := t.TempDir()
	if err := EnsureRootMarker(dir); err != nil {
		t.Fatalf("EnsureRootMarker: %v", err)
	}
	mgr := NewManager(dir, 16)
	defer mgr.Close()

	assetDir := filepath.Join(dir, "assets", "test", "js")
	if err := os.MkdirAll(assetDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Case 1: gzip body whose .ext omits ce -> tag backfilled, file kept.
	gzPath := filepath.Join(assetDir, "gzip_missing_ce.js")
	if err := os.WriteFile(gzPath, gzipBytes([]byte(`define([],function(){});`)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gzPath+".ext", []byte(`{"ns":"gbf","ct":"application/javascript","v":1,"verified":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Case 2: brotli body declared as gzip -> conflicting tag, entry evicted.
	brPath := filepath.Join(assetDir, "br_declared_gzip.js")
	br := []byte{0x0b, 0x02, 0x80, 0x68, 0x65, 0x6c, 0x6c, 0x6f, 0x20, 0x77, 0x6f, 0x72, 0x6c, 0x64}
	if err := os.WriteFile(brPath, br, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(brPath+".ext", []byte(`{"ns":"gbf","ce":"gzip","ct":"application/javascript","v":1,"verified":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	res := mgr.AuditAndRepair()

	if _, err := os.Stat(gzPath); err != nil {
		t.Fatalf("gzip entry with missing ce must be kept, got stat err: %v", err)
	}
	extBytes, err := os.ReadFile(gzPath + ".ext")
	if err != nil {
		t.Fatalf("read backfilled ext: %v", err)
	}
	meta, ok := parseExtFile(extBytes)
	if !ok {
		t.Fatal("backfilled .ext is not parseable")
	}
	if meta.ContentEncoding != "gzip" {
		t.Fatalf("expected backfilled ce=gzip, got %q", meta.ContentEncoding)
	}

	if _, err := os.Stat(brPath); !os.IsNotExist(err) {
		t.Fatalf("conflicting brotli entry must be evicted, got stat err: %v", err)
	}

	if got := res["encoding_repaired"]; got != 1 {
		t.Fatalf("encoding_repaired = %v, want 1", got)
	}
	if got := res["corrupted"]; got != 1 {
		t.Fatalf("corrupted = %v, want 1", got)
	}
}

// TestGetMetadataWithNamespace_BackfillsGzipTag is the regression guard for the
// metadata fast path: a legacy .ext without ce must not yield an untagged gzip
// item, otherwise the fast path serves an undecodable stream (the field failure
// where a short mtime-size ETag and a missing Content-Encoding were observed).
func TestGetMetadataWithNamespace_BackfillsGzipTag(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, 16)
	defer mgr.Close()

	assetDir := filepath.Join(dir, "assets", "test", "js")
	if err := os.MkdirAll(assetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(assetDir, "legacy.js")
	gz := gzipBytes([]byte(`define([],function(){});`))
	if err := os.WriteFile(f, gz, 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(f)
	if err != nil {
		t.Fatal(err)
	}
	// Legacy .ext: no ce, no etag, no ct — exactly the "metadata missing" shape.
	ext := fmt.Sprintf(`{"ns":"gbf","ct":"","v":1,"verified":true,"size":%d,"mtime":%d}`, fi.Size(), fi.ModTime().UnixNano())
	if err := os.WriteFile(f+".ext", []byte(ext), 0o644); err != nil {
		t.Fatal(err)
	}

	item, src := mgr.GetMetadataWithNamespace("gbf", "assets/test/js/legacy.js")
	if item == nil {
		t.Fatalf("expected metadata hit, src=%q", src)
	}
	if item.ContentEncoding != "gzip" {
		t.Fatalf("expected backfilled gzip tag from body magic, got %q", item.ContentEncoding)
	}
}
