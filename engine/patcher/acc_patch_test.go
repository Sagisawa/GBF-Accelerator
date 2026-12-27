package patcher

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func buildSyntheticAXML(pkgName string) []byte {
	strs := []string{"", "manifest", "package", pkgName}
	var strData bytes.Buffer
	offsets := make([]uint32, len(strs))
	for i, s := range strs {
		offsets[i] = uint32(strData.Len())
		strData.WriteByte(byte(len(s)))
		strData.WriteByte(byte(len(s)))
		strData.WriteString(s)
		strData.WriteByte(0)
	}
	for strData.Len()%4 != 0 {
		strData.WriteByte(0)
	}

	stringsStart := uint32(28 + len(strs)*4)
	spSize := stringsStart + uint32(strData.Len())

	var sp bytes.Buffer
	_ = binary.Write(&sp, binary.LittleEndian, uint32(0x001C0001))
	_ = binary.Write(&sp, binary.LittleEndian, spSize)
	_ = binary.Write(&sp, binary.LittleEndian, uint32(len(strs)))
	_ = binary.Write(&sp, binary.LittleEndian, uint32(0))
	_ = binary.Write(&sp, binary.LittleEndian, uint32(1<<8)) // UTF-8
	_ = binary.Write(&sp, binary.LittleEndian, stringsStart)
	_ = binary.Write(&sp, binary.LittleEndian, uint32(0))
	for _, off := range offsets {
		_ = binary.Write(&sp, binary.LittleEndian, off)
	}
	sp.Write(strData.Bytes())

	var elem bytes.Buffer
	_ = binary.Write(&elem, binary.LittleEndian, uint32(0x00100102)) // START_TAG
	_ = binary.Write(&elem, binary.LittleEndian, uint32(56))
	_ = binary.Write(&elem, binary.LittleEndian, uint32(1))
	_ = binary.Write(&elem, binary.LittleEndian, uint32(0xFFFFFFFF))
	_ = binary.Write(&elem, binary.LittleEndian, uint32(0xFFFFFFFF))
	_ = binary.Write(&elem, binary.LittleEndian, uint32(1)) // "manifest"
	_ = binary.Write(&elem, binary.LittleEndian, uint16(0x14))
	_ = binary.Write(&elem, binary.LittleEndian, uint16(0x14))
	_ = binary.Write(&elem, binary.LittleEndian, uint16(1))
	_ = binary.Write(&elem, binary.LittleEndian, uint16(0))
	_ = binary.Write(&elem, binary.LittleEndian, uint16(0))
	_ = binary.Write(&elem, binary.LittleEndian, uint16(0))
	// Attribute: package=pkgName
	_ = binary.Write(&elem, binary.LittleEndian, uint32(0xFFFFFFFF))
	_ = binary.Write(&elem, binary.LittleEndian, uint32(2)) // "package"
	_ = binary.Write(&elem, binary.LittleEndian, uint32(3)) // pkgName
	_ = binary.Write(&elem, binary.LittleEndian, uint16(8))
	_ = binary.Write(&elem, binary.LittleEndian, uint8(0))
	_ = binary.Write(&elem, binary.LittleEndian, uint8(3))
	_ = binary.Write(&elem, binary.LittleEndian, uint32(3))

	var doc bytes.Buffer
	totalSize := uint32(8 + sp.Len() + elem.Len())
	_ = binary.Write(&doc, binary.LittleEndian, uint32(0x00080003))
	_ = binary.Write(&doc, binary.LittleEndian, totalSize)
	doc.Write(sp.Bytes())
	doc.Write(elem.Bytes())
	return doc.Bytes()
}

func writeSyntheticApk(t *testing.T, apkPath, pkgName string, payloadSize int) {
	t.Helper()
	f, err := os.Create(apkPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	zw := zip.NewWriter(f)
	mw, err := zw.Create("AndroidManifest.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mw.Write(buildSyntheticAXML(pkgName)); err != nil {
		t.Fatal(err)
	}
	if payloadSize > 0 {
		pw, err := zw.CreateHeader(&zip.FileHeader{Name: "classes.dex", Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pw.Write(make([]byte, payloadSize)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestResolveLatestAccPatchReleaseSelectsPreReleaseAndValidates(t *testing.T) {
	validSha := strings.Repeat("a", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		items := []map[string]interface{}{
			{
				"tag_name": "v0.2.0",
				"draft":    true,
				"assets": []map[string]interface{}{
					{
						"name":                 "ACC_Patch_v0.2.0_arm64.apk",
						"browser_download_url": "https://github.com/Sagisawa/ACC-Patch/releases/download/v0.2.0/ACC_Patch_v0.2.0_arm64.apk",
						"digest":               "sha256:" + validSha,
						"size":                 2048,
					},
				},
			},
			{
				"tag_name": "v0.1.0",
				"draft":    false,
				"assets": []map[string]interface{}{
					{
						"name":                 "ACC_Patch_v0.1.0_arm64.apk",
						"browser_download_url": "https://github.com/Sagisawa/ACC-Patch/releases/download/v0.1.0/ACC_Patch_v0.1.0_arm64.apk",
						"digest":               "sha256:" + validSha,
						"size":                 28331609,
					},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(items)
	}))
	defer srv.Close()

	rel, err := resolveLatestAccPatchRelease(context.Background(), srv.URL, AccPatchDownloadPrefix)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rel.Tag != "v0.1.0" || rel.AssetName != "ACC_Patch_v0.1.0_arm64.apk" || rel.SHA256 != validSha {
		t.Fatalf("unexpected release metadata: %+v", rel)
	}
}

func TestResolveLatestAccPatchReleaseRejectsInvalidMetadata(t *testing.T) {
	cases := []struct {
		name   string
		status int
		raw    string
		items  []map[string]interface{}
	}{
		{
			name:   "http_403",
			status: http.StatusForbidden,
			raw:    `{"message":"rate limit"}`,
		},
		{
			name:   "oversized_json",
			status: http.StatusOK,
			raw:    strings.Repeat(" ", maxAccPatchReleaseBytes+16),
		},
		{
			name: "missing_digest",
			items: []map[string]interface{}{
				{
					"tag_name": "v0.1.0",
					"draft":    false,
					"assets": []map[string]interface{}{
						{
							"name":                 "ACC_Patch_v0.1.0_arm64.apk",
							"browser_download_url": "https://github.com/Sagisawa/ACC-Patch/releases/download/v0.1.0/ACC_Patch_v0.1.0_arm64.apk",
							"digest":               "",
						},
					},
				},
			},
		},
		{
			name: "invalid_digest_hex",
			items: []map[string]interface{}{
				{
					"tag_name": "v0.1.0",
					"draft":    false,
					"assets": []map[string]interface{}{
						{
							"name":                 "ACC_Patch_v0.1.0_arm64.apk",
							"browser_download_url": "https://github.com/Sagisawa/ACC-Patch/releases/download/v0.1.0/ACC_Patch_v0.1.0_arm64.apk",
							"digest":               "sha256:not-valid-hex",
						},
					},
				},
			},
		},
		{
			name: "oversized_asset",
			items: []map[string]interface{}{
				{
					"tag_name": "v0.1.0",
					"draft":    false,
					"assets": []map[string]interface{}{
						{
							"name":                 "ACC_Patch_v0.1.0_arm64.apk",
							"browser_download_url": "https://github.com/Sagisawa/ACC-Patch/releases/download/v0.1.0/ACC_Patch_v0.1.0_arm64.apk",
							"digest":               "sha256:" + strings.Repeat("a", 64),
							"size":                 maxAccPatchApkBytes + 1,
						},
					},
				},
			},
		},
		{
			name: "untrusted_url",
			items: []map[string]interface{}{
				{
					"tag_name": "v0.1.0",
					"draft":    false,
					"assets": []map[string]interface{}{
						{
							"name":                 "ACC_Patch_v0.1.0_arm64.apk",
							"browser_download_url": "https://evil.example/ACC_Patch_v0.1.0_arm64.apk",
							"digest":               "sha256:" + strings.Repeat("b", 64),
						},
					},
				},
			},
		},
		{
			name: "traversal_tag",
			items: []map[string]interface{}{
				{
					"tag_name": "../v0.1.0",
					"draft":    false,
					"assets": []map[string]interface{}{
						{
							"name":                 "ACC_Patch_v0.1.0_arm64.apk",
							"browser_download_url": "https://github.com/Sagisawa/ACC-Patch/releases/download/v0.1.0/ACC_Patch_v0.1.0_arm64.apk",
							"digest":               "sha256:" + strings.Repeat("c", 64),
						},
					},
				},
			},
		},
		{
			name: "leading_dash_tag",
			items: []map[string]interface{}{
				{
					"tag_name": "-v0.1.0",
					"draft":    false,
					"assets": []map[string]interface{}{
						{
							"name":                 "ACC_Patch_v0.1.0_arm64.apk",
							"browser_download_url": "https://github.com/Sagisawa/ACC-Patch/releases/download/-v0.1.0/ACC_Patch_v0.1.0_arm64.apk",
							"digest":               "sha256:" + strings.Repeat("d", 64),
						},
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.raw))
					return
				}
				_ = json.NewEncoder(w).Encode(tc.items)
			}))
			defer srv.Close()

			if _, err := resolveLatestAccPatchRelease(context.Background(), srv.URL, AccPatchDownloadPrefix); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestResolveLatestAccPatchReleaseTTLCacheAndETag304(t *testing.T) {
	validSha := strings.Repeat("e", 64)
	var apiHits atomic.Int32
	var seenIfNoneMatch atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit := apiHits.Add(1)
		if hit == 1 {
			w.Header().Set("ETag", `"etag-v1"`)
			items := []map[string]interface{}{
				{
					"tag_name": "v0.1.0",
					"draft":    false,
					"assets": []map[string]interface{}{
						{
							"name":                 "ACC_Patch_v0.1.0_arm64.apk",
							"browser_download_url": "https://github.com/Sagisawa/ACC-Patch/releases/download/v0.1.0/ACC_Patch_v0.1.0_arm64.apk",
							"digest":               "sha256:" + validSha,
							"size":                 2048,
						},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(items)
			return
		}
		seenIfNoneMatch.Store(r.Header.Get("If-None-Match"))
		w.WriteHeader(http.StatusNotModified)
	}))
	defer srv.Close()

	// 1. First fetch hits API and populates TTL cache.
	rel1, err := resolveLatestAccPatchRelease(context.Background(), srv.URL, AccPatchDownloadPrefix)
	if err != nil {
		t.Fatalf("first resolve error: %v", err)
	}
	// 2. Second fetch within TTL skips network call entirely.
	rel2, err := resolveLatestAccPatchRelease(context.Background(), srv.URL, AccPatchDownloadPrefix)
	if err != nil {
		t.Fatalf("cached resolve error: %v", err)
	}
	if apiHits.Load() != 1 || rel2 != rel1 {
		t.Fatalf("expected TTL cache hit without second API request: hits=%d rel1=%+v rel2=%+v", apiHits.Load(), rel1, rel2)
	}

	// 3. Expire TTL and verify conditional ETag 304 refreshes cache without failing.
	cacheKey := srv.URL + "|" + AccPatchDownloadPrefix
	t.Cleanup(func() { deleteAccPatchCacheEntry(cacheKey) })
	entry, ok := getAccPatchCacheEntry(cacheKey)
	if !ok {
		t.Fatal("expected cache entry to exist")
	}
	entry.fetchedAt = time.Now().Add(-accPatchReleaseCacheTTL - time.Second)
	setAccPatchCacheEntry(cacheKey, entry)

	rel3, err := resolveLatestAccPatchRelease(context.Background(), srv.URL, AccPatchDownloadPrefix)
	if err != nil {
		t.Fatalf("304 revalidate error: %v", err)
	}
	if apiHits.Load() != 2 || rel3 != rel1 {
		t.Fatalf("expected ETag revalidation hit: hits=%d rel3=%+v", apiHits.Load(), rel3)
	}
	if got, _ := seenIfNoneMatch.Load().(string); got != `"etag-v1"` {
		t.Fatalf("expected If-None-Match=%q, got %q", `"etag-v1"`, got)
	}
}

func TestIsAllowedAccPatchRedirectURL(t *testing.T) {
	cases := []struct {
		target   string
		prefix   string
		allowAPI bool
		allow    bool
	}{
		{"https://objects.githubusercontent.com/github-production-release-asset/foo", AccPatchDownloadPrefix, false, true},
		{"https://github.com/Sagisawa/ACC-Patch/releases/download/v0.1.0/a.apk", AccPatchDownloadPrefix, false, true},
		{"https://api.github.com/repositories/123/releases", AccPatchDownloadPrefix, true, true},
		{"https://api.github.com/repositories/123/releases", AccPatchDownloadPrefix, false, false},
		{"http://api.github.com/repositories/123/releases", AccPatchDownloadPrefix, true, false},
		{"http://objects.githubusercontent.com/downgrade", AccPatchDownloadPrefix, false, false},
		{"https://evil.example/a.apk", AccPatchDownloadPrefix, true, false},
		{"https://notgithubusercontent.com/a.apk", AccPatchDownloadPrefix, false, false},
		{"http://127.0.0.1:12345/blob", "http://127.0.0.1:12345/download/", false, true},
		{"http://127.0.0.1:54321/other", "http://127.0.0.1:12345/download/", false, false},
	}
	for _, tc := range cases {
		u, err := url.Parse(tc.target)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.target, err)
		}
		if got := isAllowedAccPatchRedirectURL(u, tc.prefix, tc.allowAPI); got != tc.allow {
			t.Errorf("isAllowedAccPatchRedirectURL(%q, %q, allowAPI=%v) = %v, want %v", tc.target, tc.prefix, tc.allowAPI, got, tc.allow)
		}
	}
}

func TestFindVerifiedLocalAccPatchDoesNotDowngradeFailedStaleHash(t *testing.T) {
	dir := t.TempDir()
	// Create a file whose first 8 SHA-256 hex chars match its filename, while full SHA-256 differs from stale.
	content := []byte("tampered-payload")
	sum := sha256.Sum256(content)
	actualSha := hex.EncodeToString(sum[:])
	sha8 := actualSha[:8]
	staleSha := sha8 + strings.Repeat("f", 56)

	apkPath := filepath.Join(dir, "acc-patch-v0.1.0-"+sha8+".apk")
	if err := os.WriteFile(apkPath, content, 0644); err != nil {
		t.Fatal(err)
	}

	stale := &AccPatchRelease{
		Tag:    "v0.1.0",
		SHA256: staleSha,
	}
	if p, rel, ok := findVerifiedLocalAccPatch(dir, stale, nil); ok {
		t.Fatalf("expected failed full-hash check not to fall back to 8-hex prefix match: path=%s rel=%+v", p, rel)
	}
}

func TestFetchAccPatchApkEvictsCacheOn404AndHashMismatch(t *testing.T) {
	payload := []byte("valid-asset-payload")
	sum := sha256.Sum256(payload)
	goodSha := hex.EncodeToString(sum[:])

	var apiHits atomic.Int32
	var dlStatus atomic.Int32
	dlStatus.Store(http.StatusNotFound)
	var serveCorrupt atomic.Bool

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/releases" {
			apiHits.Add(1)
			items := []map[string]interface{}{
				{
					"tag_name": "v0.1.0",
					"draft":    false,
					"assets": []map[string]interface{}{
						{
							"name":                 "ACC_Patch_v0.1.0_arm64.apk",
							"browser_download_url": srv.URL + "/download/ACC_Patch_v0.1.0_arm64.apk",
							"digest":               "sha256:" + goodSha,
							"size":                 len(payload),
						},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(items)
			return
		}
		if st := int(dlStatus.Load()); st != http.StatusOK {
			w.WriteHeader(st)
			return
		}
		if serveCorrupt.Load() {
			_, _ = w.Write([]byte("wrong-content-bytes"))
			return
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	apiURL := srv.URL + "/releases"
	dlPrefix := srv.URL + "/download/"
	cacheKey := apiURL + "|" + dlPrefix
	t.Cleanup(func() { deleteAccPatchCacheEntry(cacheKey) })

	// 1. Download 404 must evict TTL cache entry.
	if _, _, err := fetchAccPatchApkFromAPI(context.Background(), t.TempDir(), apiURL, dlPrefix, nil); err == nil {
		t.Fatal("expected HTTP 404 error")
	}
	if _, ok := getAccPatchCacheEntry(cacheKey); ok {
		t.Fatal("expected cache entry evicted after HTTP 404 download error")
	}

	// 2. Hash/size mismatch must also evict TTL cache entry.
	dlStatus.Store(http.StatusOK)
	serveCorrupt.Store(true)
	if _, _, err := fetchAccPatchApkFromAPI(context.Background(), t.TempDir(), apiURL, dlPrefix, nil); err == nil {
		t.Fatal("expected mismatch error")
	}
	if apiHits.Load() != 2 {
		t.Fatalf("expected fresh API query after 404 eviction, got apiHits=%d", apiHits.Load())
	}
	if _, ok := getAccPatchCacheEntry(cacheKey); ok {
		t.Fatal("expected cache entry evicted after size/hash mismatch")
	}

	// 3. Subsequent retry re-queries API and succeeds cleanly.
	serveCorrupt.Store(false)
	if _, _, err := fetchAccPatchApkFromAPI(context.Background(), t.TempDir(), apiURL, dlPrefix, nil); err != nil {
		t.Fatalf("unexpected error on clean retry: %v", err)
	}
	if apiHits.Load() != 3 {
		t.Fatalf("expected fresh API query after mismatch eviction, got apiHits=%d", apiHits.Load())
	}
}

func TestFetchAccPatchApkCachesVerifiedFallbackAndCleansOld(t *testing.T) {
	payload := []byte("fake-apk-payload-for-sha-test")
	sum := sha256.Sum256(payload)
	goodSha := hex.EncodeToString(sum[:])

	var downloadHits atomic.Int32
	var serveBad atomic.Bool
	var apiStatus atomic.Int32
	apiStatus.Store(http.StatusOK)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/releases" {
			st := int(apiStatus.Load())
			if st != http.StatusOK {
				w.WriteHeader(st)
				return
			}
			items := []map[string]interface{}{
				{
					"tag_name": "v0.1.0",
					"draft":    false,
					"assets": []map[string]interface{}{
						{
							"name":                 "ACC_Patch_v0.1.0_arm64.apk",
							"browser_download_url": srv.URL + "/download/ACC_Patch_v0.1.0_arm64.apk",
							"digest":               "sha256:" + goodSha,
							"size":                 len(payload),
						},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(items)
			return
		}
		downloadHits.Add(1)
		if serveBad.Load() {
			_, _ = w.Write([]byte("corrupted-bytes"))
			return
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	toolsDir := t.TempDir()
	apiURL := srv.URL + "/releases"
	dlPrefix := srv.URL + "/download/"
	oldFile := filepath.Join(toolsDir, "acc-patch-v0.0.9-00000000.apk")
	if err := os.WriteFile(oldFile, []byte("old-version"), 0644); err != nil {
		t.Fatal(err)
	}

	// 1. Corrupt download must fail, remove temp file, and keep the old cached file intact.
	serveBad.Store(true)
	if _, _, err := fetchAccPatchApkFromAPI(context.Background(), toolsDir, apiURL, dlPrefix, nil); err == nil {
		t.Fatal("expected mismatch error")
	}
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatalf("expected old cached file preserved after failed download: %v", err)
	}
	entries, _ := os.ReadDir(toolsDir)
	if len(entries) != 1 {
		t.Fatalf("expected only old cached file after corrupt download, found %d entries", len(entries))
	}

	// 2. validateFn failure must also reject save and preserve old cached file.
	serveBad.Store(false)
	if _, _, err := fetchAccPatchApkFromAPI(context.Background(), toolsDir, apiURL, dlPrefix, func(string) error {
		return errors.New("bad manifest")
	}); err == nil {
		t.Fatal("expected validateFn error")
	}
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatalf("expected old cached file preserved after validation failure: %v", err)
	}

	// 3. Valid download saves verified file and removes older cached APK only after rename.
	p1, rel, err := fetchAccPatchApkFromAPI(context.Background(), toolsDir, apiURL, dlPrefix, nil)
	if err != nil {
		t.Fatalf("unexpected download error: %v", err)
	}
	if rel.Tag != "v0.1.0" || rel.FromFallback || filepath.Base(p1) != "acc-patch-v0.1.0-"+goodSha[:8]+".apk" {
		t.Fatalf("unexpected output path=%s rel=%+v", p1, rel)
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("expected old cached file cleaned up after successful rename")
	}
	hitsAfterFirst := downloadHits.Load()

	// 4. Second call reuses verified cached file without re-downloading.
	p2, _, err := fetchAccPatchApkFromAPI(context.Background(), toolsDir, apiURL, dlPrefix, nil)
	if err != nil {
		t.Fatalf("unexpected cache reuse error: %v", err)
	}
	if p2 != p1 || downloadHits.Load() != hitsAfterFirst {
		t.Fatalf("expected cache reuse without re-download: p1=%s p2=%s hitsBefore=%d hitsAfter=%d", p1, p2, hitsAfterFirst, downloadHits.Load())
	}

	// 5. When cache expires and GitHub API returns 403 rate limit, fall back to verified local APK.
	cacheKey := apiURL + "|" + dlPrefix
	entry, _ := getAccPatchCacheEntry(cacheKey)
	entry.fetchedAt = time.Now().Add(-accPatchReleaseCacheTTL - time.Second)
	setAccPatchCacheEntry(cacheKey, entry)
	apiStatus.Store(http.StatusForbidden)

	p3, relFb, err := fetchAccPatchApkFromAPI(context.Background(), toolsDir, apiURL, dlPrefix, nil)
	if err != nil {
		t.Fatalf("expected local fallback on HTTP 403, got error: %v", err)
	}
	if p3 != p1 || !relFb.FromFallback || relFb.Tag != "v0.1.0" {
		t.Fatalf("unexpected fallback result: path=%s rel=%+v", p3, relFb)
	}

	// 6. On HTTP 403 with empty cache directory, return error.
	emptyDir := t.TempDir()
	deleteAccPatchCacheEntry(cacheKey)
	t.Cleanup(func() { deleteAccPatchCacheEntry(cacheKey) })
	if _, _, err := fetchAccPatchApkFromAPI(context.Background(), emptyDir, apiURL, dlPrefix, nil); err == nil {
		t.Fatal("expected error on HTTP 403 with no local cache")
	}
}

func TestFetchAccPatchApkRespectsContextWhileSemaphoreHeld(t *testing.T) {
	accPatchFetchSem <- struct{}{}
	defer func() { <-accPatchFetchSem }()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, _, err := fetchAccPatchApkFromAPI(ctx, t.TempDir(), "http://127.0.0.1:1/unused", "http://127.0.0.1:1/", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("semaphore wait took too long: %v", elapsed)
	}
}

func TestValidateAccPatchApk(t *testing.T) {
	dir := t.TempDir()

	validApk := filepath.Join(dir, "valid.apk")
	writeSyntheticApk(t, validApk, AccPatchPackageName, 1100*1024)
	if err := ValidateAccPatchApk(validApk); err != nil {
		t.Fatalf("expected valid synthetic APK to pass, got: %v", err)
	}

	wrongPkgApk := filepath.Join(dir, "wrongpkg.apk")
	writeSyntheticApk(t, wrongPkgApk, "com.example.other", 1100*1024)
	if err := ValidateAccPatchApk(wrongPkgApk); err == nil {
		t.Fatal("expected wrong package name APK to fail")
	}

	tooSmallApk := filepath.Join(dir, "small.apk")
	writeSyntheticApk(t, tooSmallApk, AccPatchPackageName, 1024)
	if err := ValidateAccPatchApk(tooSmallApk); err == nil {
		t.Fatal("expected oversized-check/too-small APK to fail")
	}

	corruptApk := filepath.Join(dir, "corrupt.apk")
	if err := os.WriteFile(corruptApk, make([]byte, 1100*1024), 0644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAccPatchApk(corruptApk); err == nil {
		t.Fatal("expected corrupt non-ZIP APK to fail")
	}
}
