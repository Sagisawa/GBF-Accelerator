package patcher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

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
						"browser_download_url": "https://github.com/Sagisawa/accMobile/releases/download/v0.2.0/ACC_Patch_v0.2.0_arm64.apk",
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
						"browser_download_url": "https://github.com/Sagisawa/accMobile/releases/download/v0.1.0/ACC_Patch_v0.1.0_arm64.apk",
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

func TestResolveLatestAccPatchReleaseRejectsMissingDigestAndBadURL(t *testing.T) {
	cases := []struct {
		name  string
		items []map[string]interface{}
	}{
		{
			name: "missing_digest",
			items: []map[string]interface{}{
				{
					"tag_name": "v0.1.0",
					"draft":    false,
					"assets": []map[string]interface{}{
						{
							"name":                 "ACC_Patch_v0.1.0_arm64.apk",
							"browser_download_url": "https://github.com/Sagisawa/accMobile/releases/download/v0.1.0/ACC_Patch_v0.1.0_arm64.apk",
							"digest":               "",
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
							"browser_download_url": "https://github.com/Sagisawa/accMobile/releases/download/v0.1.0/ACC_Patch_v0.1.0_arm64.apk",
							"digest":               "sha256:" + strings.Repeat("c", 64),
						},
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(tc.items)
			}))
			defer srv.Close()

			if _, err := resolveLatestAccPatchRelease(context.Background(), srv.URL, AccPatchDownloadPrefix); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestFetchAccPatchApkCachesVerifiedAndRejectsCorruptDownload(t *testing.T) {
	payload := []byte("fake-apk-payload-for-sha-test")
	sum := sha256.Sum256(payload)
	goodSha := hex.EncodeToString(sum[:])

	var downloadHits atomic.Int32
	var serveBad atomic.Bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/releases" {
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

	// 1. Corrupt download must fail and leave no saved file.
	serveBad.Store(true)
	if _, _, err := fetchAccPatchApkFromAPI(context.Background(), toolsDir, srv.URL+"/releases", srv.URL+"/download/", nil); err == nil {
		t.Fatal("expected sha256 mismatch error")
	}
	entries, _ := os.ReadDir(toolsDir)
	if len(entries) != 0 {
		t.Fatalf("expected clean toolsDir after corrupt download, found %d entries", len(entries))
	}

	// 2. Valid download succeeds and saves verified file.
	serveBad.Store(false)
	p1, rel, err := fetchAccPatchApkFromAPI(context.Background(), toolsDir, srv.URL+"/releases", srv.URL+"/download/", nil)
	if err != nil {
		t.Fatalf("unexpected download error: %v", err)
	}
	if rel.Tag != "v0.1.0" || filepath.Base(p1) != "acc-patch-v0.1.0-"+goodSha[:8]+".apk" {
		t.Fatalf("unexpected output path=%s rel=%+v", p1, rel)
	}
	hitsAfterFirst := downloadHits.Load()

	// 3. Second call reuses verified cached file without re-downloading.
	p2, _, err := fetchAccPatchApkFromAPI(context.Background(), toolsDir, srv.URL+"/releases", srv.URL+"/download/", nil)
	if err != nil {
		t.Fatalf("unexpected cache reuse error: %v", err)
	}
	if p2 != p1 || downloadHits.Load() != hitsAfterFirst {
		t.Fatalf("expected cache reuse without re-download: p1=%s p2=%s hitsBefore=%d hitsAfter=%d", p1, p2, hitsAfterFirst, downloadHits.Load())
	}
}
