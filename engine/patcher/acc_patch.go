package patcher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"gbf-proxy/config"
)

const (
	AccPatchRepo           = "Sagisawa/accMobile"
	AccPatchPackageName    = "com.sagisawa.accmobile"
	AccPatchReleasesAPI    = "https://api.github.com/repos/" + AccPatchRepo + "/releases?per_page=10"
	AccPatchDownloadPrefix = "https://github.com/" + AccPatchRepo + "/releases/download/"

	maxAccPatchApkBytes     = 120 * 1024 * 1024
	maxAccPatchReleaseBytes = 2 * 1024 * 1024
	accPatchReleaseCacheTTL = 5 * time.Minute
	maxAccPatchRedirects    = 10
)

type accPatchReleaseCacheEntry struct {
	release   AccPatchRelease
	etag      string
	fetchedAt time.Time
}

var (
	accPatchTagPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	accPatchSha256Pat      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	accPatchFilePat        = regexp.MustCompile(`^acc-patch-([A-Za-z0-9][A-Za-z0-9._-]*)-([0-9a-f]{8})\.apk$`)
	accPatchFetchSem       = make(chan struct{}, 1)
	accPatchReleaseCacheMu sync.Mutex
	accPatchReleaseCache   = map[string]accPatchReleaseCacheEntry{}
	accPatchDownloadFunc   = fetchAccPatchApkFromAPI
)

// GetAccPatchDir returns the dedicated directory for cached ACC Patch APKs,
// isolated from tools/android so PC toolchain disk reporting and uninstallation stay independent.
func GetAccPatchDir() string {
	return filepath.Join(config.GetBaseDir(), "tools", "acc-patch")
}

// AccPatchRelease holds verified release metadata for the standalone ACC Patch APK.
type AccPatchRelease struct {
	Tag          string `json:"tag"`
	AssetName    string `json:"asset_name"`
	DownloadURL  string `json:"download_url"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
	FromFallback bool   `json:"from_fallback,omitempty"`
}

type githubReleaseItem struct {
	TagName string `json:"tag_name"`
	Draft   bool   `json:"draft"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
		Digest             string `json:"digest"`
		Size               int64  `json:"size"`
	} `json:"assets"`
}

func isAllowedAccPatchRedirectURL(u *url.URL, allowedDownloadPrefix string, allowAPIHost bool) bool {
	if u == nil {
		return false
	}
	if strings.HasPrefix(allowedDownloadPrefix, "http://127.0.0.1:") {
		allowedURL, err := url.Parse(allowedDownloadPrefix)
		if err != nil {
			return false
		}
		return strings.EqualFold(u.Scheme, allowedURL.Scheme) && strings.EqualFold(u.Host, allowedURL.Host)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if allowAPIHost && host == "api.github.com" {
		return true
	}
	return host == "github.com" || host == "githubusercontent.com" || strings.HasSuffix(host, ".githubusercontent.com")
}

func validateAccPatchDownloadURL(rawURL, allowedDownloadPrefix string) (string, error) {
	dlURL := strings.TrimSpace(rawURL)
	parsed, err := url.Parse(dlURL)
	if err != nil || !strings.HasPrefix(dlURL, allowedDownloadPrefix) || strings.Contains(parsed.Path, "..") {
		return "", fmt.Errorf("untrusted ACC Patch download URL: %q", dlURL)
	}
	if !isAllowedAccPatchRedirectURL(parsed, allowedDownloadPrefix, false) {
		return "", fmt.Errorf("ACC Patch download URL is not permitted: %q", dlURL)
	}
	return dlURL, nil
}

func buildAccPatchHTTPClient(allowedDownloadPrefix string) *http.Client {
	client := buildDownloadHTTPClient(GetUpstreamProxy())
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxAccPatchRedirects {
			return fmt.Errorf("stopped after %d redirects", maxAccPatchRedirects)
		}
		allowAPIHost := len(via) > 0 && strings.EqualFold(via[0].URL.Hostname(), "api.github.com")
		if !isAllowedAccPatchRedirectURL(req.URL, allowedDownloadPrefix, allowAPIHost) {
			return fmt.Errorf("blocked redirect to untrusted URL: %s", req.URL.Redacted())
		}
		if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[len(via)-1].URL.Host) {
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
		}
		return nil
	}
	return client
}

func getAccPatchCacheEntry(cacheKey string) (accPatchReleaseCacheEntry, bool) {
	accPatchReleaseCacheMu.Lock()
	defer accPatchReleaseCacheMu.Unlock()
	entry, ok := accPatchReleaseCache[cacheKey]
	return entry, ok
}

func setAccPatchCacheEntry(cacheKey string, entry accPatchReleaseCacheEntry) {
	accPatchReleaseCacheMu.Lock()
	defer accPatchReleaseCacheMu.Unlock()
	accPatchReleaseCache[cacheKey] = entry
}

func deleteAccPatchCacheEntry(cacheKey string) {
	accPatchReleaseCacheMu.Lock()
	defer accPatchReleaseCacheMu.Unlock()
	delete(accPatchReleaseCache, cacheKey)
}

// ResolveLatestAccPatchRelease queries GitHub Releases (including pre-releases)
// and returns the newest non-draft ACC Patch arm64 APK metadata.
func ResolveLatestAccPatchRelease(ctx context.Context) (AccPatchRelease, error) {
	return resolveLatestAccPatchRelease(ctx, AccPatchReleasesAPI, AccPatchDownloadPrefix)
}

func resolveLatestAccPatchRelease(ctx context.Context, apiURL, allowedDownloadPrefix string) (AccPatchRelease, error) {
	client := buildAccPatchHTTPClient(allowedDownloadPrefix)
	defer client.CloseIdleConnections()
	return resolveLatestAccPatchReleaseWithClient(ctx, client, apiURL, allowedDownloadPrefix)
}

func resolveLatestAccPatchReleaseWithClient(ctx context.Context, client *http.Client, apiURL, allowedDownloadPrefix string) (AccPatchRelease, error) {
	cacheKey := apiURL + "|" + allowedDownloadPrefix
	cached, hasCached := getAccPatchCacheEntry(cacheKey)
	if hasCached && time.Since(cached.fetchedAt) < accPatchReleaseCacheTTL {
		return cached.release, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return AccPatchRelease{}, fmt.Errorf("failed to build ACC Patch release query: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "GBF-Accelerator/"+config.AppVersion)
	if hasCached && cached.etag != "" {
		req.Header.Set("If-None-Match", cached.etag)
	}

	resp, err := client.Do(req)
	if err != nil {
		return AccPatchRelease{}, fmt.Errorf("failed to query ACC Patch releases: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified && hasCached {
		cached.fetchedAt = time.Now()
		if etag := strings.TrimSpace(resp.Header.Get("ETag")); etag != "" {
			cached.etag = etag
		}
		setAccPatchCacheEntry(cacheKey, cached)
		return cached.release, nil
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return AccPatchRelease{}, fmt.Errorf("ACC Patch release query returned HTTP %d", resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAccPatchReleaseBytes+1))
	if err != nil {
		return AccPatchRelease{}, fmt.Errorf("failed to read ACC Patch release response: %w", err)
	}
	if len(raw) > maxAccPatchReleaseBytes {
		return AccPatchRelease{}, fmt.Errorf("ACC Patch release response exceeded size cap")
	}

	var releases []githubReleaseItem
	if err := json.Unmarshal(raw, &releases); err != nil {
		return AccPatchRelease{}, fmt.Errorf("failed to parse ACC Patch release JSON: %w", err)
	}

	for _, rel := range releases {
		if rel.Draft {
			continue
		}
		tag := strings.TrimSpace(rel.TagName)
		if tag == "" || !accPatchTagPattern.MatchString(tag) || strings.Contains(tag, "..") {
			continue
		}
		for _, a := range rel.Assets {
			name := strings.TrimSpace(a.Name)
			if !strings.HasPrefix(name, "ACC_Patch_") || !strings.HasSuffix(name, "_arm64.apk") {
				continue
			}
			dlURL, err := validateAccPatchDownloadURL(a.BrowserDownloadURL, allowedDownloadPrefix)
			if err != nil {
				return AccPatchRelease{}, err
			}

			digest := strings.TrimSpace(a.Digest)
			if !strings.HasPrefix(strings.ToLower(digest), "sha256:") {
				return AccPatchRelease{}, fmt.Errorf("release %s asset %s is missing sha256 digest", tag, name)
			}
			sha := strings.ToLower(strings.TrimSpace(digest[len("sha256:"):]))
			if !accPatchSha256Pat.MatchString(sha) {
				return AccPatchRelease{}, fmt.Errorf("release %s asset %s has invalid sha256 digest", tag, name)
			}
			if a.Size < 0 || a.Size > maxAccPatchApkBytes {
				return AccPatchRelease{}, fmt.Errorf("release %s asset %s has invalid size (%d bytes)", tag, name, a.Size)
			}

			resolved := AccPatchRelease{
				Tag:         tag,
				AssetName:   name,
				DownloadURL: dlURL,
				SHA256:      sha,
				Size:        a.Size,
			}
			setAccPatchCacheEntry(cacheKey, accPatchReleaseCacheEntry{
				release:   resolved,
				etag:      strings.TrimSpace(resp.Header.Get("ETag")),
				fetchedAt: time.Now(),
			})
			return resolved, nil
		}
	}

	return AccPatchRelease{}, fmt.Errorf("no valid ACC_Patch_*_arm64.apk release asset found")
}

// ValidateAccPatchApk verifies structural size, AXML manifest validity, and exact package name.
func ValidateAccPatchApk(apkPath string) error {
	fi, err := os.Stat(apkPath)
	if err != nil {
		return err
	}
	if fi.IsDir() || fi.Size() <= 1024*1024 {
		return fmt.Errorf("invalid ACC Patch APK size (%d bytes)", fi.Size())
	}
	info, err := parseApkManifestInfo(apkPath)
	if err != nil {
		return fmt.Errorf("invalid ACC Patch APK manifest: %w", err)
	}
	if info.PackageName != AccPatchPackageName {
		return fmt.Errorf("unexpected ACC Patch package name %q (want %q)", info.PackageName, AccPatchPackageName)
	}
	return nil
}

func findVerifiedLocalAccPatch(targetDir string, stale *AccPatchRelease, validateFn func(string) error) (string, AccPatchRelease, bool) {
	failedStalePath := ""
	if stale != nil && accPatchTagPattern.MatchString(stale.Tag) && !strings.Contains(stale.Tag, "..") && accPatchSha256Pat.MatchString(stale.SHA256) {
		p := filepath.Join(targetDir, fmt.Sprintf("acc-patch-%s-%s.apk", stale.Tag, stale.SHA256[:8]))
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			if actualSha, shaErr := ComputeFileSHA256(p); shaErr == nil && strings.EqualFold(actualSha, stale.SHA256) {
				if validateFn == nil || validateFn(p) == nil {
					rel := *stale
					rel.FromFallback = true
					return p, rel, true
				}
			}
			// Never downgrade a failed full-hash check for the stale entry to an 8-hex prefix match below.
			failedStalePath = filepath.Clean(p)
		}
	}

	entries, err := os.ReadDir(targetDir)
	if err != nil {
		return "", AccPatchRelease{}, false
	}

	type localCandidate struct {
		path    string
		name    string
		tag     string
		sha8    string
		size    int64
		modTime time.Time
	}
	var cands []localCandidate
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := accPatchFilePat.FindStringSubmatch(e.Name())
		if m == nil || strings.Contains(m[1], "..") {
			continue
		}
		fi, err := e.Info()
		if err != nil || fi.IsDir() {
			continue
		}
		cands = append(cands, localCandidate{
			path:    filepath.Join(targetDir, e.Name()),
			name:    e.Name(),
			tag:     m[1],
			sha8:    m[2],
			size:    fi.Size(),
			modTime: fi.ModTime(),
		})
	}
	sort.Slice(cands, func(i, j int) bool {
		return cands[i].modTime.After(cands[j].modTime)
	})

	for _, c := range cands {
		if failedStalePath != "" && filepath.Clean(c.path) == failedStalePath {
			continue
		}
		actualSha, shaErr := ComputeFileSHA256(c.path)
		if shaErr != nil || !strings.HasPrefix(strings.ToLower(actualSha), c.sha8) {
			continue
		}
		if validateFn != nil && validateFn(c.path) != nil {
			continue
		}
		return c.path, AccPatchRelease{
			Tag:          c.tag,
			AssetName:    c.name,
			SHA256:       strings.ToLower(actualSha),
			Size:         c.size,
			FromFallback: true,
		}, true
	}

	return "", AccPatchRelease{}, false
}

// FetchAccPatchApk downloads (or reuses cached verified copy of) the latest ACC Patch arm64 APK.
func FetchAccPatchApk(ctx context.Context, targetDir string) (string, AccPatchRelease, error) {
	if strings.TrimSpace(targetDir) == "" {
		targetDir = GetAccPatchDir()
	}
	return accPatchDownloadFunc(ctx, targetDir, AccPatchReleasesAPI, AccPatchDownloadPrefix, ValidateAccPatchApk)
}

func accPatchCacheFileName(rel AccPatchRelease) string {
	return fmt.Sprintf("acc-patch-%s-%s.apk", rel.Tag, rel.SHA256[:8])
}

func reuseCachedAccPatch(targetPath string, expectedSHA string, validateFn func(string) error) bool {
	if _, err := os.Stat(targetPath); err != nil {
		return false
	}
	if actualSha, shaErr := ComputeFileSHA256(targetPath); shaErr == nil && strings.EqualFold(actualSha, expectedSHA) {
		if validateFn == nil || validateFn(targetPath) == nil {
			return true
		}
	}
	_ = os.Remove(targetPath)
	return false
}

func downloadAndVerifyAccPatch(
	ctx context.Context,
	client *http.Client,
	rel AccPatchRelease,
	targetDir string,
	cacheKey string,
	validateFn func(string) error,
) (string, error) {
	// Pre-flight write access check before starting a potentially large download.
	if err := testDirectoryWriteAccess(targetDir); err != nil {
		return "", fmt.Errorf("failed to access ACC Patch cache directory: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rel.DownloadURL, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create ACC Patch download request: %w", err)
	}
	req.Header.Set("User-Agent", "GBF-Accelerator/"+config.AppVersion)

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to download ACC Patch APK: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
			deleteAccPatchCacheEntry(cacheKey)
		}
		return "", fmt.Errorf("ACC Patch download returned HTTP %d", resp.StatusCode)
	}

	tmpFile, err := os.CreateTemp(targetDir, "acc-patch-*.apk.tmp")
	if err != nil {
		return "", fmt.Errorf("failed to create temp file: %w", err)
	}
	tempPath := tmpFile.Name()
	keepTemp := false
	defer func() {
		_ = tmpFile.Close()
		if !keepTemp {
			_ = os.Remove(tempPath)
		}
	}()

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmpFile, hasher), io.LimitReader(resp.Body, maxAccPatchApkBytes+1))
	if err != nil {
		return "", fmt.Errorf("ACC Patch download interrupted: %w", err)
	}
	if written > maxAccPatchApkBytes {
		return "", fmt.Errorf("ACC Patch APK exceeded size limit")
	}
	if rel.Size > 0 && written != rel.Size {
		deleteAccPatchCacheEntry(cacheKey)
		return "", fmt.Errorf("ACC Patch size mismatch: expected %d bytes, got %d bytes", rel.Size, written)
	}
	if err := tmpFile.Close(); err != nil {
		return "", fmt.Errorf("failed to finalize downloaded APK: %w", err)
	}

	actualSha := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(actualSha, rel.SHA256) {
		deleteAccPatchCacheEntry(cacheKey)
		return "", fmt.Errorf("ACC Patch SHA-256 mismatch: expected %s, got %s", rel.SHA256, actualSha)
	}

	if validateFn != nil {
		if err := validateFn(tempPath); err != nil {
			return "", fmt.Errorf("downloaded ACC Patch APK verification failed: %w", err)
		}
	}

	keepTemp = true
	return tempPath, nil
}

func commitAccPatchFile(tempPath, targetPath, cacheFileName, targetDir string) error {
	if err := os.Rename(tempPath, targetPath); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("failed to save ACC Patch APK: %w", err)
	}
	// Clean older cached ACC Patch APKs only after the new verified file is safely in place.
	if entries, err := os.ReadDir(targetDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasPrefix(e.Name(), "acc-patch-") && strings.HasSuffix(e.Name(), ".apk") && e.Name() != cacheFileName {
				_ = os.Remove(filepath.Join(targetDir, e.Name()))
			}
		}
	}
	return nil
}

func fetchAccPatchApkFromAPI(
	ctx context.Context,
	targetDir string,
	apiURL string,
	allowedDownloadPrefix string,
	validateFn func(string) error,
) (string, AccPatchRelease, error) {
	select {
	case accPatchFetchSem <- struct{}{}:
		defer func() { <-accPatchFetchSem }()
	case <-ctx.Done():
		return "", AccPatchRelease{}, ctx.Err()
	}

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 240*time.Second)
		defer cancel()
	}

	client := buildAccPatchHTTPClient(allowedDownloadPrefix)
	defer client.CloseIdleConnections()

	cacheKey := apiURL + "|" + allowedDownloadPrefix
	rel, err := resolveLatestAccPatchReleaseWithClient(ctx, client, apiURL, allowedDownloadPrefix)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			var stalePtr *AccPatchRelease
			if cached, ok := getAccPatchCacheEntry(cacheKey); ok {
				r := cached.release
				stalePtr = &r
			}
			if fbPath, fbRel, ok := findVerifiedLocalAccPatch(targetDir, stalePtr, validateFn); ok {
				return fbPath, fbRel, nil
			}
		}
		return "", AccPatchRelease{}, err
	}

	cacheFileName := accPatchCacheFileName(rel)
	targetPath := filepath.Join(targetDir, cacheFileName)
	if reuseCachedAccPatch(targetPath, rel.SHA256, validateFn) {
		return targetPath, rel, nil
	}

	tempPath, err := downloadAndVerifyAccPatch(ctx, client, rel, targetDir, cacheKey, validateFn)
	if err != nil {
		return "", AccPatchRelease{}, err
	}
	if err := commitAccPatchFile(tempPath, targetPath, cacheFileName, targetDir); err != nil {
		return "", AccPatchRelease{}, err
	}
	return targetPath, rel, nil
}
