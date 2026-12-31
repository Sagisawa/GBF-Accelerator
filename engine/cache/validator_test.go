package cache

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func gzipBytes(data []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, _ = w.Write(data)
	_ = w.Close()
	return buf.Bytes()
}

func TestIsValidCacheContent(t *testing.T) {
	// 1. Valid PNG
	validPng := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	if !IsValidCacheContent("/assets/img/hero.png", "image/png", validPng) {
		t.Error("expected valid PNG to pass validation")
	}

	// 2. Corrupted PNG
	corruptPng := []byte("not_a_png_file")
	if IsValidCacheContent("/assets/img/hero.png", "image/png", corruptPng) {
		t.Error("expected corrupt PNG to fail validation")
	}

	// 3. HTML error page returned for PNG
	htmlErr := []byte("<!DOCTYPE html><html><head><title>502 Bad Gateway</title></head><body>502</body></html>")
	if IsValidCacheContent("/assets/img/hero.png", "text/html", htmlErr) {
		t.Error("expected HTML error page for PNG to fail validation")
	}

	// 4. HTML error page with image/png content-type header (upstream misconfiguration)
	if IsValidCacheContent("/assets/img/hero.png", "image/png", htmlErr) {
		t.Error("expected HTML body to fail even with image/png content-type")
	}

	// 5. Gzip-compressed HTML error page
	gzippedHtml := gzipBytes(htmlErr)
	if IsValidCacheContent("/assets/img/hero.png", "image/png", gzippedHtml) {
		t.Error("expected gzipped HTML error page to fail validation")
	}

	// 6. Valid JPEG
	validJpg := []byte("\xff\xd8\xff\xe0\x00\x10JFIF")
	if !IsValidCacheContent("/assets/img/photo.jpg", "image/jpeg", validJpg) {
		t.Error("expected valid JPEG to pass")
	}

	// 7. Valid WebP
	validWebp := append([]byte("RIFF1234WEBP"), []byte("VP8 ")...)
	if !IsValidCacheContent("/assets/img/banner.webp", "image/webp", validWebp) {
		t.Error("expected valid WebP to pass")
	}

	// 8. Valid GIF
	validGif := []byte("GIF89a\x01\x00\x01\x00")
	if !IsValidCacheContent("/assets/img/anim.gif", "image/gif", validGif) {
		t.Error("expected valid GIF to pass")
	}

	// 9. Valid WAV
	validWav := append([]byte("RIFF1234WAVE"), []byte("fmt ")...)
	if !IsValidCacheContent("/assets/sound/bgm.wav", "audio/wav", validWav) {
		t.Error("expected valid WAV to pass")
	}

	// 10. Valid WOFF2
	validWoff2 := []byte("wOF2\x00\x01\x00\x00")
	if !IsValidCacheContent("/assets/font/main.woff2", "font/woff2", validWoff2) {
		t.Error("expected valid WOFF2 to pass")
	}

	// 11. Valid JS script
	validJs := []byte("console.log('hello world'); function test() { return 42; }")
	if !IsValidCacheContent("/assets/js/bundle.js", "application/javascript", validJs) {
		t.Error("expected valid JS to pass")
	}

	// 12. 502 HTML error page disguised as JS
	if IsValidCacheContent("/assets/js/bundle.js", "text/html", htmlErr) {
		t.Error("expected 502 HTML page disguised as JS to fail")
	}

	// 13. Raw 502 text error for JS
	raw502 := []byte("502 Bad Gateway\nnginx/1.18.0")
	if IsValidCacheContent("/assets/js/bundle.js", "text/plain", raw502) {
		t.Error("expected raw 502 text to fail validation")
	}

	// 14. Zero length data
	if IsValidCacheContent("/assets/test.png", "image/png", []byte{}) {
		t.Error("expected empty data to fail")
	}

	// 15. Valid WASM
	validWasm := []byte("\x00asm\x01\x00\x00\x00")
	if !IsValidCacheContent("/assets/wasm/engine.wasm", "application/wasm", validWasm) {
		t.Error("expected valid WASM to pass")
	}

	// 16. Corrupted WASM
	if IsValidCacheContent("/assets/wasm/engine.wasm", "application/wasm", []byte("invalid_wasm")) {
		t.Error("expected invalid WASM to fail")
	}

	// 17. Valid OGG
	validOgg := []byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00")
	if !IsValidCacheContent("/assets/sound/bgm.ogg", "audio/ogg", validOgg) {
		t.Error("expected valid OGG to pass")
	}

	// 18. Corrupted OGG
	if IsValidCacheContent("/assets/sound/bgm.ogg", "audio/ogg", []byte("corrupt_ogg_bytes")) {
		t.Error("expected invalid OGG to fail")
	}

	// 19. M4A HTML error page rejection
	if IsValidCacheContent("/assets/sound/voice.m4a", "text/html", htmlErr) {
		t.Error("expected HTML error page for M4A to fail")
	}

	// 20. PNG extension with JPEG bytes (upstream GBF base_character_empty.png anomaly)
	exifJpgDisguisedAsPng := []byte("\xff\xd8\xff\xe1\x00\x18Exif\x00\x00II*\x00\x08\x00\x00\x00")
	if !IsValidCacheContent("/assets/img/sp/arcarum3/dungeon/base_character_empty.png", "image/png", exifJpgDisguisedAsPng) {
		t.Error("expected JPEG disguised as PNG to pass validation")
	}

	// 21. PNG extension with WebP bytes
	if !IsValidCacheContent("/assets/img/sp/test.png", "image/png", validWebp) {
		t.Error("expected WebP disguised as PNG to pass validation")
	}

	// 22. JPG extension with PNG bytes
	if !IsValidCacheContent("/assets/img/sp/test.jpg", "image/jpeg", validPng) {
		t.Error("expected PNG disguised as JPG to pass validation")
	}
}

func TestCanEarlyStream(t *testing.T) {
	// 1. Valid PNG chunk (at least 8 bytes)
	validPngChunk := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	if !CanEarlyStream("/assets/img/hero.png", "image/png", validPngChunk) {
		t.Error("expected valid PNG chunk to pass early stream check")
	}

	// 2. Corrupted PNG chunk (bad magic)
	if CanEarlyStream("/assets/img/hero.png", "image/png", []byte("bad_png_magic_bytes")) {
		t.Error("expected bad PNG magic bytes to fail early stream check")
	}

	// 3. HTML 502 error page returned with 200 status for PNG
	htmlErr := []byte("<!DOCTYPE html><html><head><title>502 Bad Gateway</title></head><body>502</body></html>")
	if CanEarlyStream("/assets/img/hero.png", "image/png", htmlErr) {
		t.Error("expected HTML error chunk to fail early stream check for PNG")
	}

	// 4. HTML error content-type rejection
	if CanEarlyStream("/assets/js/bundle.js", "text/html", []byte("console.log('test');")) {
		t.Error("expected text/html content-type to be rejected")
	}

	// 5. Valid JS script chunk
	validJsChunk := []byte("var a = 1; window.Game = {};")
	if !CanEarlyStream("/assets/js/bundle.js", "application/javascript", validJsChunk) {
		t.Error("expected valid JS chunk to pass early stream check")
	}

	// 6. Valid gzip-compressed JS chunk
	validGzipJs := gzipBytes([]byte("console.log('hello world from gzipped js bundle');"))
	if !CanEarlyStream("/assets/js/bundle.js", "application/javascript", validGzipJs) {
		t.Error("expected valid complete gzip JS to pass early stream check")
	}

	// 7. Gzipped HTML error page (should be rejected)
	gzippedHtml := gzipBytes(htmlErr)
	if CanEarlyStream("/assets/js/bundle.js", "application/javascript", gzippedHtml) {
		t.Error("expected gzipped HTML error to be rejected by early stream check")
	}

	// 8. Truncated / malformed gzip chunk (conservative fallback: should return false)
	truncatedGzip := []byte{0x1f, 0x8b, 0x08, 0x00}
	if CanEarlyStream("/assets/js/bundle.js", "application/javascript", truncatedGzip) {
		t.Error("expected truncated gzip chunk to return false for conservative fallback")
	}

	// 9. Zero-length chunk
	if CanEarlyStream("/assets/img/hero.png", "image/png", nil) {
		t.Error("expected empty chunk to return false")
	}

	// 10. Non-asset extension (e.g. custom file) passes early stream
	if !CanEarlyStream("/unknown/resource.custom", "application/octet-stream", []byte("any_data")) {
		t.Error("expected non-asset extension to pass")
	}

	// 11. PNG extension with JPEG magic bytes passes early stream (GBF upstream anomaly)
	exifJpgChunk := []byte("\xff\xd8\xff\xe1\x00\x18Exif\x00\x00II*\x00\x08\x00\x00\x00")
	if !CanEarlyStream("/assets/img/sp/arcarum3/dungeon/base_character_empty.png", "image/png", exifJpgChunk) {
		t.Error("expected JPEG chunk disguised as PNG to pass early stream check")
	}
}

func gzipBytesWithLargeHeader(data []byte, extraSize int) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Header.Name = "large_header_asset.bin"
	w.Header.Comment = string(bytes.Repeat([]byte("C"), 200))
	w.Header.Extra = bytes.Repeat([]byte("E"), extraSize)
	_, _ = w.Write(data)
	_ = w.Close()
	return buf.Bytes()
}

func TestGzipFullVsSampleValidationAndAuditNoFalseDelete(t *testing.T) {
	// Construct valid uncompressed payloads (> 4KB so compressed stream has multiple chunks)
	rawPng := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), bytes.Repeat([]byte("PNGDATA-BLOCK-"), 512)...)
	rawWoff2 := append([]byte("wOF2\x00\x01\x00\x00"), bytes.Repeat([]byte("FONT-GLYPH-TABLE-"), 512)...)
	rawTtf := append([]byte("\x00\x01\x00\x00\x00\x0c\x00\x80"), bytes.Repeat([]byte("TTF-OUTLINE-"), 512)...)
	rawJs := bytes.Repeat([]byte("window.Game = window.Game || {}; console.log('ok');\n"), 200)
	htmlErr := []byte("<!DOCTYPE html><html><head><title>502 Bad Gateway</title></head><body>502 Bad Gateway</body></html>")

	gzPng := gzipBytes(rawPng)
	gzWoff2 := gzipBytes(rawWoff2)
	gzTtf := gzipBytes(rawTtf)
	gzJs := gzipBytes(rawJs)
	gzHtml := gzipBytes(htmlErr)

	// Gzip with > 1KB header so the first 512 compressed bytes cannot produce any decompressed magic bytes
	gzPngLargeHdr := gzipBytesWithLargeHeader(rawPng, 600)
	gzWoff2LargeHdr := gzipBytesWithLargeHeader(rawWoff2, 600)
	gzTtfLargeHdr := gzipBytesWithLargeHeader(rawTtf, 600)

	// 1. Complete valid Gzip resources (images, fonts, JS, including >512B gzip headers) must pass full validation
	if !IsValidCacheContent("/assets/img/hero.png", "image/png", gzPng) {
		t.Fatal("expected valid gzipped PNG to pass IsValidCacheContent")
	}
	if !IsValidCacheContent("/assets/img/hero_hdr.png", "image/png", gzPngLargeHdr) {
		t.Fatal("expected valid gzipped PNG with >512B gzip header to pass IsValidCacheContent")
	}
	if !IsValidCacheContent("/assets/font/game.woff2", "font/woff2", gzWoff2) {
		t.Fatal("expected valid gzipped WOFF2 to pass IsValidCacheContent")
	}
	if !IsValidCacheContent("/assets/font/game_hdr.woff2", "font/woff2", gzWoff2LargeHdr) {
		t.Fatal("expected valid gzipped WOFF2 with >512B gzip header to pass IsValidCacheContent")
	}
	if !IsValidCacheContent("/assets/font/ui.ttf", "font/ttf", gzTtfLargeHdr) {
		t.Fatal("expected valid gzipped TTF with >512B gzip header to pass IsValidCacheContent")
	}
	if !IsValidCacheContent("/assets/js/app.js", "application/javascript", gzJs) {
		t.Fatal("expected valid gzipped JS to pass IsValidCacheContent")
	}

	// 2. Gzipped HTML error pages must be rejected in both full and sample modes
	if IsValidCacheContent("/assets/img/hero.png", "image/png", gzHtml) {
		t.Fatal("expected gzipped HTML error page for PNG to fail IsValidCacheContent")
	}
	if IsValidCacheContent("/assets/js/app.js", "application/javascript", gzHtml) {
		t.Fatal("expected gzipped HTML error page for JS to fail IsValidCacheContent")
	}
	if IsValidCacheSample("/assets/js/app.js", "application/javascript", gzHtml[:len(gzHtml)-4], false) {
		t.Fatal("expected truncated gzipped HTML error page to fail IsValidCacheSample")
	}

	// 3. Valid truncated prefix sample: must PASS prefix sample check (isComplete=false / CanEarlyStream)
	//    but MUST FAIL full resource check (isComplete=true / IsValidCacheContent)!
	for _, tc := range []struct {
		name string
		path string
		ct   string
		full []byte
	}{
		{"GzipPNG", "/assets/img/hero.png", "image/png", gzPng},
		{"GzipWOFF2", "/assets/font/game.woff2", "font/woff2", gzWoff2},
		{"GzipTTF", "/assets/font/ui.ttf", "font/ttf", gzTtf},
		{"GzipJS", "/assets/js/app.js", "application/javascript", gzJs},
	} {
		// Cut off the last 10 bytes (removes CRC32/ISIZE trailer and tail of deflate stream)
		truncatedSample := tc.full[:len(tc.full)-10]
		if !CanEarlyStream(tc.path, tc.ct, truncatedSample) {
			t.Fatalf("%s: expected valid prefix sample to pass CanEarlyStream", tc.name)
		}
		if !IsValidCacheSample(tc.path, tc.ct, truncatedSample, false) {
			t.Fatalf("%s: expected valid prefix sample to pass IsValidCacheSample(isComplete=false)", tc.name)
		}
		if IsValidCacheContent(tc.path, tc.ct, truncatedSample) {
			t.Fatalf("%s: expected truncated gzip stream to FAIL IsValidCacheContent", tc.name)
		}
		if IsValidCacheSample(tc.path, tc.ct, truncatedSample, true) {
			t.Fatalf("%s: expected truncated gzip stream to FAIL IsValidCacheSample(isComplete=true)", tc.name)
		}
	}

	// 4. Corrupted Gzip header, corrupted deflate stream, corrupted CRC32/ISIZE trailer, and trailing garbage must FAIL
	corruptHeader := append([]byte{0x1f, 0x8b, 0x99, 0x00, 0x00}, []byte("not_valid_deflate_stream")...)
	if IsValidCacheContent("/assets/js/app.js", "application/javascript", corruptHeader) {
		t.Fatal("expected corrupt gzip header to fail IsValidCacheContent for JS")
	}
	if CanEarlyStream("/assets/js/app.js", "application/javascript", corruptHeader) {
		t.Fatal("expected corrupt gzip header to fail CanEarlyStream for JS")
	}

	corruptCRC := append([]byte(nil), gzJs...)
	corruptCRC[len(corruptCRC)-5] ^= 0xff // flip CRC32 byte in 8-byte trailer
	if IsValidCacheContent("/assets/js/app.js", "application/javascript", corruptCRC) {
		t.Fatal("expected gzip stream with corrupted CRC32 checksum to fail IsValidCacheContent")
	}

	corruptISize := append([]byte(nil), gzPng...)
	corruptISize[len(corruptISize)-1] ^= 0xff // flip ISIZE byte in 8-byte trailer
	if IsValidCacheContent("/assets/img/hero.png", "image/png", corruptISize) {
		t.Fatal("expected gzip stream with corrupted ISIZE trailer to fail IsValidCacheContent")
	}

	trailingGarbage := append(append([]byte(nil), gzJs...), []byte("TRAILING_GARBAGE")...)
	if IsValidCacheContent("/assets/js/app.js", "application/javascript", trailingGarbage) {
		t.Fatal("expected gzip stream with trailing non-gzip garbage to fail IsValidCacheContent")
	}

	// 5. Audit must preserve valid large-header gzip assets and repair damaged Tier 1 pairs.
	tempDir := t.TempDir()
	mgr := NewManager(tempDir, 16)
	defer mgr.Close()
	if err := EnsureRootMarker(tempDir); err != nil {
		t.Fatal(err)
	}

	mgr.Save("/assets/img/valid_large_hdr.png", map[string]string{
		"content-type":     "image/png",
		"content-encoding": "gzip",
	}, gzPngLargeHdr)
	mgr.Save("/assets/font/valid_large_hdr.woff2", map[string]string{
		"content-type":     "font/woff2",
		"content-encoding": "gzip",
	}, gzWoff2LargeHdr)
	mgr.Save("/assets/font/valid_large_hdr.ttf", map[string]string{
		"content-type":     "font/ttf",
		"content-encoding": "gzip",
	}, gzTtfLargeHdr)

	// Create Tier 1 pairs first, then corrupt the data without changing size or mtime.
	badTruncJSPath, ok := mgr.resolvePathWithNamespace("gbf", "assets/js/truncated_bad.js")
	if !ok {
		t.Fatal("failed to resolve badTruncJSPath")
	}
	badCRCJSPath, ok := mgr.resolvePathWithNamespace("gbf", "assets/js/corrupt_crc.js")
	if !ok {
		t.Fatal("failed to resolve badCRCJSPath")
	}
	badISizePNGPath, ok := mgr.resolvePathWithNamespace("gbf", "assets/img/corrupt_isize.png")
	if !ok {
		t.Fatal("failed to resolve badISizePNGPath")
	}
	jsHeaders := map[string]string{
		"content-type":     "application/javascript",
		"content-encoding": "gzip",
	}
	pngHeaders := map[string]string{
		"content-type":     "image/png",
		"content-encoding": "gzip",
	}
	if !mgr.Save("/assets/js/truncated_bad.js", jsHeaders, gzJs) ||
		!mgr.Save("/assets/js/corrupt_crc.js", jsHeaders, gzJs) ||
		!mgr.Save("/assets/img/corrupt_isize.png", pngHeaders, gzPng) {
		t.Fatal("failed to save Tier 1 audit fixtures")
	}
	corruptWithSameIdentity := func(path string, data []byte) {
		t.Helper()
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeBytesForTest(path, data); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, fi.ModTime(), fi.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	truncatedSameSize := append([]byte(nil), gzJs[:len(gzJs)-6]...)
	truncatedSameSize = append(truncatedSameSize, bytes.Repeat([]byte{0xff}, 6)...)
	corruptWithSameIdentity(badTruncJSPath, truncatedSameSize)
	corruptWithSameIdentity(badCRCJSPath, corruptCRC)
	corruptWithSameIdentity(badISizePNGPath, corruptISize)

	res := mgr.AuditAndRepair()
	if got := res["healthy"].(int); got != 3 {
		t.Fatalf("expected 3 healthy gzip assets (PNG, WOFF2, TTF with >512B headers) preserved by audit, got %d (res=%v)", got, res)
	}
	if got := res["corrupted"].(int); got != 3 {
		t.Fatalf("expected 3 Tier 1 corrupted gzip assets removed by audit, got %d (res=%v)", got, res)
	}
}

func writeBytesForTest(p string, data []byte) error {
	_ = os.MkdirAll(filepath.Dir(p), 0755)
	return os.WriteFile(p, data, 0644)
}

func TestTextAssetNULByteRejectionAndNoFalsePositives(t *testing.T) {
	allZeroJS := bytes.Repeat([]byte{0x00}, 359)
	tailZeroJS := append(bytes.Repeat([]byte("define([],function(){return 1;});\n"), 40), bytes.Repeat([]byte{0x00}, 64)...)
	nulCSS := []byte("body { color: #fff; }\x00")
	nulJSON := []byte(`{"ok":true}` + "\x00")
	gzipNulJS := gzipBytes(tailZeroJS)

	// 1. Uncompressed and gzipped NUL-corrupted text assets must fail content/sample validation
	if IsValidCacheContent("/assets/1798448872/js/router/arcarum3_router.js", "application/javascript", allZeroJS) {
		t.Fatal("expected 359-byte all-zero JS to fail IsValidCacheContent")
	}
	if CanEarlyStream("/assets/1798448872/js/router/arcarum3_router.js", "application/javascript", allZeroJS) {
		t.Fatal("expected 359-byte all-zero JS to fail CanEarlyStream")
	}
	if IsValidCacheContent("/assets/1798448872/js/large_tail_nul.js", "text/javascript", tailZeroJS) {
		t.Fatal("expected tail-zero-padded JS (>512B) to fail IsValidCacheContent")
	}
	if IsValidCacheContent("/assets/1798448872/css/arcarum3/index.css", "text/css", nulCSS) {
		t.Fatal("expected NUL-corrupted CSS to fail IsValidCacheContent")
	}
	if IsValidCacheContent("/assets/1798448872/data/config.json", "application/json", nulJSON) {
		t.Fatal("expected NUL-corrupted JSON to fail IsValidCacheContent")
	}
	if IsValidCacheContent("/assets/1798448872/js/gzip_nul.js", "text/javascript", gzipNulJS) {
		t.Fatal("expected gzip-compressed JS containing NUL byte to fail IsValidCacheContent")
	}
	if IsValidCacheContent("/assets/1798448872/data/bad.json", "application/json", []byte("<!DOCTYPE html><html>502 Bad Gateway</html>")) {
		t.Fatal("expected HTML error page disguised as JSON to fail IsValidCacheContent")
	}

	// 2. Valid text assets (including escaped \0 / \x00 literals and UTF-8) and binary assets with 0x00 must pass
	validEscapedJS := []byte(`define(["router/create_router"],function(){return "\\0\\x00 贤者肉鸽";});`)
	validCSS := []byte(`.arcarum3-root { content: "\00a0"; color: #fff; }`)
	validJSON := []byte(`{"name":"arcarum3","ok":true}`)
	validPngWithNUL := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00")
	validWoff2WithNUL := []byte("wOF2\x00\x01\x00\x00")
	validWasmWithNUL := []byte("\x00asm\x01\x00\x00\x00")

	if !IsValidCacheContent("/assets/1798448872/js/router/arcarum3_router.js", "text/javascript", validEscapedJS) {
		t.Fatal("expected valid JS with escaped \\0 literal to pass IsValidCacheContent")
	}
	if !IsValidCacheContent("/assets/1798448872/js/router/arcarum3_router.js", "text/javascript", gzipBytes(validEscapedJS)) {
		t.Fatal("expected valid gzipped JS to pass IsValidCacheContent")
	}
	if !IsValidCacheContent("/assets/1798448872/css/arcarum3/index.css", "text/css", validCSS) {
		t.Fatal("expected valid CSS to pass IsValidCacheContent")
	}
	if !IsValidCacheContent("/assets/1798448872/data/config.json", "application/json", validJSON) {
		t.Fatal("expected valid JSON to pass IsValidCacheContent")
	}
	if !IsValidCacheContent("/assets/img/test.png", "image/png", validPngWithNUL) {
		t.Fatal("expected valid PNG containing 0x00 bytes to pass")
	}
	if !IsValidCacheContent("/assets/font/test.woff2", "font/woff2", validWoff2WithNUL) {
		t.Fatal("expected valid WOFF2 containing 0x00 bytes to pass")
	}
	if !IsValidCacheContent("/assets/wasm/test.wasm", "application/wasm", validWasmWithNUL) {
		t.Fatal("expected valid WASM containing 0x00 bytes to pass")
	}

	// 3. IsValidCacheFile must catch both full-zero and tail-zero (>512B) text files on disk
	dir := t.TempDir()
	allZeroFile := filepath.Join(dir, "arcarum3_router.js")
	tailZeroFile := filepath.Join(dir, "tail_zero.js")
	validFile := filepath.Join(dir, "valid.js")
	if err := writeBytesForTest(allZeroFile, allZeroJS); err != nil {
		t.Fatal(err)
	}
	if err := writeBytesForTest(tailZeroFile, tailZeroJS); err != nil {
		t.Fatal(err)
	}
	if err := writeBytesForTest(validFile, validEscapedJS); err != nil {
		t.Fatal(err)
	}
	if IsValidCacheFile("/assets/js/arcarum3_router.js", "application/javascript", allZeroFile) {
		t.Fatal("expected all-zero JS file to fail IsValidCacheFile")
	}
	if IsValidCacheFile("/assets/js/tail_zero.js", "application/javascript", tailZeroFile) {
		t.Fatal("expected tail-zero JS file (>512B) to fail IsValidCacheFile")
	}
	if !IsValidCacheFile("/assets/js/valid.js", "application/javascript", validFile) {
		t.Fatal("expected valid JS file to pass IsValidCacheFile")
	}
}

func TestLegacyVerifiedTextAssetRevalidatesAndAutoRepairsNULCorruption(t *testing.T) {
	tempDir := t.TempDir()
	mgr := NewManager(tempDir, 16)
	defer mgr.Close()
	mgr.SetAutoRepair(true)
	if err := EnsureRootMarker(tempDir); err != nil {
		t.Fatal(err)
	}

	// Seed a legacy v2.7.0 .ext (Verified: true, no ValidationLevel field) for:
	// (a) a 359-byte all-zero arcarum3_router.js,
	// (b) a healthy JS file,
	// (c) a healthy PNG binary file.
	writeLegacyVerified := func(cleanKey, ct string, data []byte) string {
		t.Helper()
		p, ok := mgr.resolvePathWithNamespace("gbf", cleanKey)
		if !ok {
			t.Fatalf("resolve failed for %s", cleanKey)
		}
		if err := writeBytesForTest(p, data); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		legacyMeta := diskMeta{
			Namespace:   "gbf",
			ContentType: ct,
			Version:     1,
			Verified:    true,
			// ValidationLevel intentionally omitted (0) to simulate pre-fix v2.7.0 cache metadata.
			Size:      fi.Size(),
			MTimeNano: fi.ModTime().UnixNano(),
		}
		if err := writeDiskExtFile(p, legacyMeta); err != nil {
			t.Fatal(err)
		}
		return p
	}

	corruptJSKey := "assets/1798448872/js/router/arcarum3_router.js"
	validJSKey := "assets/1798448872/js/router/healthy_router.js"
	validPNGKey := "assets/img/legacy_ok.png"

	corruptJSPath := writeLegacyVerified(corruptJSKey, "application/javascript", bytes.Repeat([]byte{0x00}, 359))
	validJSPath := writeLegacyVerified(validJSKey, "text/javascript", []byte("define([],function(){return 42;});"))
	_ = writeLegacyVerified(validPNGKey, "image/png", []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"))

	// Binary asset with legacy Verified=true stays immediately trusted on fast metadata path.
	if item, src := mgr.GetMetadataWithNamespace("gbf", "/"+validPNGKey); item == nil || src != "DISK" {
		t.Fatalf("expected legacy verified PNG to stay fast-path trusted, got item=%v src=%q", item, src)
	}

	// Legacy verified text assets must NOT bypass validation via fast metadata or OpenDiskStream:
	// GetMetadataWithNamespace probes the body once, rejects the all-zero JS, and auto-deletes it.
	if item, _ := mgr.GetMetadataWithNamespace("gbf", "/"+corruptJSKey); item != nil {
		t.Fatalf("expected legacy verified all-zero JS to miss fast metadata path, got %+v", item)
	}
	if _, err := os.Stat(corruptJSPath); !os.IsNotExist(err) {
		t.Fatalf("expected GetMetadataWithNamespace autoRepair to remove corrupted JS file, stat err=%v", err)
	}
	if _, err := os.Stat(corruptJSPath + ".ext"); !os.IsNotExist(err) {
		t.Fatalf("expected GetMetadataWithNamespace autoRepair to remove corrupted JS .ext file, stat err=%v", err)
	}

	// Re-plant legacy verified all-zero JS: OpenDiskStream must reject it, and GetWithNamespace must
	// reject and auto-delete both the file and its .ext.
	_ = writeLegacyVerified(corruptJSKey, "application/javascript", bytes.Repeat([]byte{0x00}, 359))
	if rc, _, err := mgr.OpenDiskStream("gbf", "/"+corruptJSKey); err == nil {
		_ = rc.Close()
		t.Fatal("expected OpenDiskStream to reject legacy un-revalidated all-zero JS")
	}
	if item, _ := mgr.GetWithNamespace("gbf", "/"+corruptJSKey); item != nil {
		t.Fatalf("expected corrupted legacy JS to fail GetWithNamespace, got %+v", item)
	}
	if _, err := os.Stat(corruptJSPath); !os.IsNotExist(err) {
		t.Fatalf("expected GetWithNamespace autoRepair to remove corrupted JS file, stat err=%v", err)
	}
	if _, err := os.Stat(corruptJSPath + ".ext"); !os.IsNotExist(err) {
		t.Fatalf("expected GetWithNamespace autoRepair to remove corrupted JS .ext file, stat err=%v", err)
	}

	// Reading the valid legacy JS must succeed and upgrade its .ext to CurrentTextValidationLevel.
	if item, src := mgr.GetWithNamespace("gbf", "/"+validJSKey); item == nil || src != "DISK" {
		t.Fatalf("expected valid legacy JS to load from DISK after one-time revalidation, got item=%v src=%q", item, src)
	}
	extBytes, err := os.ReadFile(validJSPath + ".ext")
	if err != nil {
		t.Fatal(err)
	}
	upgradedMeta, ok := parseExtFile(extBytes)
	if !ok || upgradedMeta.ValidationLevel < CurrentTextValidationLevel {
		t.Fatalf("expected valid legacy JS .ext to upgrade ValidationLevel >= %d, got %+v", CurrentTextValidationLevel, upgradedMeta)
	}

	// AuditAndRepair must also catch and delete a freshly re-planted all-zero Tier 1 JS file.
	_ = writeLegacyVerified(corruptJSKey, "application/javascript", bytes.Repeat([]byte{0x00}, 359))
	res := mgr.AuditAndRepair()
	if got := res["corrupted"].(int); got != 1 {
		t.Fatalf("expected AuditAndRepair to detect 1 all-zero JS file, got %d (res=%v)", got, res)
	}
	if _, err := os.Stat(corruptJSPath); !os.IsNotExist(err) {
		t.Fatalf("expected AuditAndRepair to remove corrupted JS file, stat err=%v", err)
	}
}

func TestCompressedTextAssets_BrAndZstdAllowedWhileAllZeroRejected(t *testing.T) {
	// Zstd stream containing NUL bytes (magic 28 b5 2f fd + zero bytes)
	zstdJS := append([]byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x58, 0x00, 0x00}, bytes.Repeat([]byte{0x42, 0x00}, 40)...)
	// Brotli-like compressed stream containing NUL bytes
	brJS := append([]byte{0x0b, 0x00, 0x80, 0x77, 0x00, 0x11}, bytes.Repeat([]byte{0xab, 0x00}, 40)...)
	allZero := bytes.Repeat([]byte{0x00}, 359)

	if !IsValidCacheContentWithEncoding("/assets/js/app.js", "application/javascript", "zstd", zstdJS) {
		t.Fatal("expected zstd-encoded JS containing 0x00 bytes to pass validation")
	}
	if !IsValidCacheContentWithEncoding("/assets/js/app.js", "application/javascript", "", zstdJS) {
		t.Fatal("expected zstd magic JS even with empty Content-Encoding to pass validation")
	}
	if !IsValidCacheContentWithEncoding("/assets/js/app.js", "application/javascript", "br", brJS) {
		t.Fatal("expected br-encoded JS containing 0x00 bytes to pass validation")
	}
	if !CanEarlyStreamWithEncoding("/assets/js/app.js", "application/javascript", "br", brJS) {
		t.Fatal("expected br-encoded JS prefix chunk to pass CanEarlyStreamWithEncoding")
	}
	if IsValidCacheContentWithEncoding("/assets/js/app.js", "application/javascript", "br", allZero) {
		t.Fatal("expected all-zero payload declared as br to fail validation")
	}
	if CanEarlyStreamWithEncoding("/assets/js/app.js", "application/javascript", "br", allZero) {
		t.Fatal("expected all-zero prefix chunk declared as br to fail CanEarlyStreamWithEncoding")
	}

	tmpDir := t.TempDir()
	mgr := NewManager(tmpDir, 0)
	defer mgr.Close()
	mgr.SetAutoRepair(true)
	if err := mgr.EnsureRootMarker(); err != nil {
		t.Fatalf("EnsureRootMarker: %v", err)
	}

	brKey := "assets/1798448872/js/brotli_bundle.js"
	brPath, ok := mgr.resolvePathWithNamespace("gbf", brKey)
	if !ok {
		t.Fatal("resolvePathWithNamespace failed")
	}
	if err := os.MkdirAll(filepath.Dir(brPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(brPath, brJS, 0644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(brPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDiskExtFile(brPath, diskMeta{
		ContentType:     "application/javascript",
		ContentEncoding: "br",
		Version:         1,
		Verified:        true,
		Size:            fi.Size(),
		MTimeNano:       fi.ModTime().UnixNano(),
		Namespace:       "gbf",
	}); err != nil {
		t.Fatal(err)
	}

	if item, src := mgr.GetMetadataWithNamespace("gbf", "/"+brKey); src == "" || item == nil || item.ContentEncoding != "br" {
		t.Fatalf("expected legacy br JS metadata hit, got src=%q item=%+v", src, item)
	}
	if item, src := mgr.GetWithNamespace("gbf", "/"+brKey); item == nil || src == "" || !bytes.Equal(item.Data, brJS) {
		t.Fatalf("expected legacy br JS body hit, got src=%q item=%v", src, item)
	}
	auditRes := mgr.AuditAndRepair()
	if got := auditRes["corrupted"].(int); got != 0 {
		t.Fatalf("expected AuditAndRepair to keep valid br JS intact, got corrupted=%d (res=%v)", got, auditRes)
	}
	if _, err := os.Stat(brPath); err != nil {
		t.Fatalf("expected valid br JS file to remain on disk after audit, err=%v", err)
	}
}

func TestProbeIOErrorDoesNotDelete_CommitDiskTempFileSetsVL_AndTOCTOUProtected(t *testing.T) {
	tmpDir := t.TempDir()
	mgr := NewManager(tmpDir, 0)
	defer mgr.Close()
	mgr.SetAutoRepair(true)
	if err := mgr.EnsureRootMarker(); err != nil {
		t.Fatalf("EnsureRootMarker: %v", err)
	}

	// 1. probeDiskBodyMeta on unreadable/non-existent path returns IOError, never Corrupted
	_, checked, status := mgr.probeDiskBodyMeta("assets/img/missing.png", filepath.Join(tmpDir, "nope.png"), "", false)
	if checked || status != cacheStreamIOError {
		t.Fatalf("expected IOError on missing file, got checked=%v status=%v", checked, status)
	}

	// 2. CommitDiskTempFile must persist ValidationLevel >= CurrentTextValidationLevel and textValidated = true
	jsKey := "assets/1798448872/js/streamed_large.js"
	tmpFile, tmpPath, gen, err := mgr.CreateDiskTempFile("gbf", "/"+jsKey)
	if err != nil {
		t.Fatalf("CreateDiskTempFile: %v", err)
	}
	jsBody := []byte("window.__streamed = 'ok';\n")
	if _, err := tmpFile.Write(jsBody); err != nil {
		_ = tmpFile.Close()
		t.Fatal(err)
	}
	_ = tmpFile.Close()
	committed, ok := mgr.CommitDiskTempFile("gbf", "/"+jsKey, map[string]string{
		"content-type": "application/javascript",
	}, tmpPath, int64(len(jsBody)), gen)
	if !ok || committed == nil {
		t.Fatal("CommitDiskTempFile failed")
	}
	finalPath, _ := mgr.resolvePathWithNamespace("gbf", jsKey)
	extBytes, err := os.ReadFile(finalPath + ".ext")
	if err != nil {
		t.Fatalf("read .ext after CommitDiskTempFile: %v", err)
	}
	meta, parsed := parseExtFile(extBytes)
	if !parsed || meta.ValidationLevel < CurrentTextValidationLevel {
		t.Fatalf("expected CommitDiskTempFile .ext ValidationLevel >= %d, got %+v", CurrentTextValidationLevel, meta)
	}
	probesBefore := mgr.ceBodyProbes.Load()
	if item, src := mgr.GetMetadataWithNamespace("gbf", "/"+jsKey); src == "" || item == nil {
		t.Fatal("expected metadata hit after CommitDiskTempFile")
	}
	if probesAfter := mgr.ceBodyProbes.Load(); probesAfter != probesBefore {
		t.Fatalf("expected 0 body probes after CommitDiskTempFile, got %d", probesAfter-probesBefore)
	}

	// 3. evictCorruptedDiskMetaFile must NOT delete a freshly rewritten healthy file (TOCTOU guard)
	shard, canonKey := mgr.tokenShardFor("gbf", jsKey)
	shard.mu.Lock()
	staleTok := opToken{gen: mgr.generation, seq: shard.seq, canonKey: canonKey}
	shard.mu.Unlock()
	fi, err := os.Stat(finalPath)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate concurrent replacement changing size/mtime before stale eviction runs
	newBody := []byte("window.__streamed = 'replaced-healthy';\n")
	if err := os.WriteFile(finalPath, newBody, 0644); err != nil {
		t.Fatal(err)
	}
	mgr.evictCorruptedDiskMetaFile("gbf", jsKey, finalPath, fi.ModTime().UnixNano(), fi.Size(), staleTok, false)
	if gotBytes, err := os.ReadFile(finalPath); err != nil || !bytes.Equal(gotBytes, newBody) {
		t.Fatalf("expected TOCTOU guard to preserve freshly replaced file, err=%v got=%q", err, string(gotBytes))
	}

	// 4. AuditAndRepair promotes healthy legacy text asset in memory so subsequent metadata lookup avoids re-probing
	legacyKey := "assets/1798448872/js/legacy_audit_promote.js"
	legacyPath, _ := mgr.resolvePathWithNamespace("gbf", legacyKey)
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0755); err != nil {
		t.Fatal(err)
	}
	legacyBody := []byte("console.log('legacy-healthy');")
	if err := os.WriteFile(legacyPath, legacyBody, 0644); err != nil {
		t.Fatal(err)
	}
	lfi, err := os.Stat(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDiskExtFile(legacyPath, diskMeta{
		ContentType: "application/javascript",
		Version:     1,
		Verified:    true,
		Size:        lfi.Size(),
		MTimeNano:   lfi.ModTime().UnixNano(),
		Namespace:   "gbf",
	}); err != nil {
		t.Fatal(err)
	}
	// Seed in-memory diskMeta with textValidated=false (like loading an older meta.idx)
	mgr.setDiskMeta(makeRAMKey("gbf", legacyKey), diskMetaEntry{
		namespace:     "gbf",
		mtimeNano:     lfi.ModTime().UnixNano(),
		size:          lfi.Size(),
		contentType:   "application/javascript",
		exists:        true,
		hasMeta:       true,
		verified:      true,
		textValidated: false,
		ceChecked:     true,
	})
	_ = mgr.AuditAndRepair()
	probesBeforeAuditHit := mgr.ceBodyProbes.Load()
	if item, src := mgr.GetMetadataWithNamespace("gbf", "/"+legacyKey); src == "" || item == nil {
		t.Fatal("expected metadata hit after AuditAndRepair promotion")
	}
	if probesAfterAuditHit := mgr.ceBodyProbes.Load(); probesAfterAuditHit != probesBeforeAuditHit {
		t.Fatalf("expected 0 body probes after AuditAndRepair promoted textValidated, got %d", probesAfterAuditHit-probesBeforeAuditHit)
	}
}

func TestASCIILowerTrimSpaceMatchesHTMLDetection(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want bool
	}{
		{"uppercase_doctype", []byte("  \t\n<!DOCTYPE HTML><html></html>"), true},
		{"unicode_space_prefix", []byte("\u00a0  <TITLE>502 BAD GATEWAY</TITLE>"), true},
		{"mixed_case_503", []byte("Error: 503 Service Unavailable"), true},
		{"non_ascii_binary_png", []byte("\x89PNG\r\n\x1a\n\xff\xfe\xc3\x80\x80\x90"), false},
		{"normal_js", []byte("define([],function(){return '<!DOCTYPE html>';});"), false},
	}
	for _, tc := range cases {
		var buf [512]byte
		got := isHTMLContent(asciiLowerTrimSpace(&buf, tc.in))
		if got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestGzipReaderPoolRecoveryAndConcurrency(t *testing.T) {
	validJS := gzipBytes(bytes.Repeat([]byte("var a = 1;\n"), 1200))
	nulTailJS := gzipBytes(append(bytes.Repeat([]byte("var b = 2;\n"), 1200), 0x00))
	htmlGzip := gzipBytes([]byte("  <!DOCTYPE HTML><TITLE>503 Service</TITLE>"))
	badHeader := []byte{0x1f, 0x8b, 0x08, 0x00, 0xff}
	truncated := validJS[:len(validJS)-12]
	emptyGzip := gzipBytes(nil)

	// Sequential poison-then-valid checks.
	for _, bad := range [][]byte{badHeader, truncated, emptyGzip, nulTailJS, htmlGzip} {
		if IsValidCacheContent("/assets/js/bad.js", "application/javascript", bad) {
			t.Fatalf("expected invalid gzip payload (len=%d) to fail", len(bad))
		}
		if !IsValidCacheContent("/assets/js/good.js", "application/javascript", validJS) {
			t.Fatalf("expected valid gzip payload to pass after invalid len=%d", len(bad))
		}
	}

	// Concurrent mixed valid/invalid validations exercise pool contention and Reset safety.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 64; i++ {
				if (i+id)%2 == 0 {
					if !IsValidCacheContent("/assets/js/good.js", "application/javascript", validJS) {
						t.Errorf("worker %d iter %d: expected valid gzip to pass", id, i)
						return
					}
				} else {
					if IsValidCacheContent("/assets/js/bad.js", "application/javascript", badHeader) {
						t.Errorf("worker %d iter %d: expected bad header to fail", id, i)
						return
					}
					if IsValidCacheContent("/assets/js/trunc.js", "application/javascript", truncated) {
						t.Errorf("worker %d iter %d: expected truncated gzip to fail", id, i)
						return
					}
					if IsValidCacheContent("/assets/js/nul.js", "application/javascript", nulTailJS) {
						t.Errorf("worker %d iter %d: expected tail-NUL gzip to fail", id, i)
						return
					}
					if IsValidCacheContent("/assets/js/html.js", "application/javascript", htmlGzip) {
						t.Errorf("worker %d iter %d: expected HTML gzip to fail", id, i)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
}



