package patcher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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
)

var (
	accPatchTagPattern   = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	accPatchSha256Pat    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	accPatchFetchMu      sync.Mutex
	accPatchDownloadFunc = fetchAccPatchApkFromAPI
)

// AccPatchRelease holds verified release metadata for the standalone ACC Patch APK.
type AccPatchRelease struct {
	Tag         string `json:"tag"`
	AssetName   string `json:"asset_name"`
	DownloadURL string `json:"download_url"`
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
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

// ResolveLatestAccPatchRelease queries GitHub Releases (including pre-releases)
// and returns the newest non-draft ACC Patch arm64 APK metadata.
func ResolveLatestAccPatchRelease(ctx context.Context) (AccPatchRelease, error) {
	return resolveLatestAccPatchRelease(ctx, AccPatchReleasesAPI, AccPatchDownloadPrefix)
}

func resolveLatestAccPatchRelease(ctx context.Context, apiURL, allowedDownloadPrefix string) (AccPatchRelease, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return AccPatchRelease{}, fmt.Errorf("failed to build ACC Patch release query: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "GBF-Accelerator/"+config.AppVersion)

	client := buildDownloadHTTPClient(GetUpstreamProxy())
	resp, err := client.Do(req)
	if err != nil {
		return AccPatchRelease{}, fmt.Errorf("failed to query ACC Patch releases: %w", err)
	}
	defer resp.Body.Close()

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
			dlURL := strings.TrimSpace(a.BrowserDownloadURL)
			parsed, err := url.Parse(dlURL)
			if err != nil || !strings.HasPrefix(dlURL, allowedDownloadPrefix) {
				return AccPatchRelease{}, fmt.Errorf("untrusted ACC Patch download URL: %q", dlURL)
			}
			if !strings.HasPrefix(allowedDownloadPrefix, "http://127.0.0.1:") && !strings.EqualFold(parsed.Scheme, "https") {
				return AccPatchRelease{}, fmt.Errorf("ACC Patch download URL must use https")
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

			return AccPatchRelease{
				Tag:         tag,
				AssetName:   name,
				DownloadURL: dlURL,
				SHA256:      sha,
				Size:        a.Size,
			}, nil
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

// FetchAccPatchApk downloads (or reuses cached verified copy of) the latest ACC Patch arm64 APK.
func FetchAccPatchApk(ctx context.Context, toolsDir string) (string, AccPatchRelease, error) {
	return accPatchDownloadFunc(ctx, toolsDir, AccPatchReleasesAPI, AccPatchDownloadPrefix, ValidateAccPatchApk)
}

func fetchAccPatchApkFromAPI(
	ctx context.Context,
	toolsDir string,
	apiURL string,
	allowedDownloadPrefix string,
	validateFn func(string) error,
) (string, AccPatchRelease, error) {
	accPatchFetchMu.Lock()
	defer accPatchFetchMu.Unlock()

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 240*time.Second)
		defer cancel()
	}

	rel, err := resolveLatestAccPatchRelease(ctx, apiURL, allowedDownloadPrefix)
	if err != nil {
		return "", AccPatchRelease{}, err
	}

	if err := os.MkdirAll(toolsDir, 0755); err != nil {
		return "", AccPatchRelease{}, fmt.Errorf("failed to create tools directory: %w", err)
	}

	cacheFileName := fmt.Sprintf("acc-patch-%s-%s.apk", rel.Tag, rel.SHA256[:8])
	targetPath := filepath.Join(toolsDir, cacheFileName)

	// Reuse cached file only when cryptographic SHA-256 and manifest both pass.
	if _, err := os.Stat(targetPath); err == nil {
		if actualSha, shaErr := ComputeFileSHA256(targetPath); shaErr == nil && strings.EqualFold(actualSha, rel.SHA256) {
			if validateFn == nil || validateFn(targetPath) == nil {
				return targetPath, rel, nil
			}
		}
		_ = os.Remove(targetPath)
	}

	tempPath := targetPath + ".downloading"
	_ = os.Remove(tempPath)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rel.DownloadURL, nil)
	if err != nil {
		return "", AccPatchRelease{}, fmt.Errorf("failed to create ACC Patch download request: %w", err)
	}
	req.Header.Set("User-Agent", "GBF-Accelerator/"+config.AppVersion)

	client := buildDownloadHTTPClient(GetUpstreamProxy())
	resp, err := client.Do(req)
	if err != nil {
		return "", AccPatchRelease{}, fmt.Errorf("failed to download ACC Patch APK: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", AccPatchRelease{}, fmt.Errorf("ACC Patch download returned HTTP %d", resp.StatusCode)
	}

	outF, err := os.OpenFile(tempPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return "", AccPatchRelease{}, fmt.Errorf("failed to create temp file: %w", err)
	}
	keepTemp := false
	defer func() {
		_ = outF.Close()
		if !keepTemp {
			_ = os.Remove(tempPath)
		}
	}()

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(outF, hasher), io.LimitReader(resp.Body, maxAccPatchApkBytes+1))
	if err != nil {
		return "", AccPatchRelease{}, fmt.Errorf("ACC Patch download interrupted: %w", err)
	}
	if written > maxAccPatchApkBytes {
		return "", AccPatchRelease{}, fmt.Errorf("ACC Patch APK exceeded size limit")
	}
	if err := outF.Close(); err != nil {
		return "", AccPatchRelease{}, fmt.Errorf("failed to finalize downloaded APK: %w", err)
	}

	actualSha := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(actualSha, rel.SHA256) {
		return "", AccPatchRelease{}, fmt.Errorf("ACC Patch SHA-256 mismatch: expected %s, got %s", rel.SHA256, actualSha)
	}

	if validateFn != nil {
		if err := validateFn(tempPath); err != nil {
			return "", AccPatchRelease{}, fmt.Errorf("downloaded ACC Patch APK verification failed: %w", err)
		}
	}

	// Clean older cached ACC Patch APKs before moving the verified one into place.
	if entries, err := os.ReadDir(toolsDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasPrefix(e.Name(), "acc-patch-") && strings.HasSuffix(e.Name(), ".apk") && e.Name() != cacheFileName {
				_ = os.Remove(filepath.Join(toolsDir, e.Name()))
			}
		}
	}

	_ = os.Remove(targetPath)
	if err := os.Rename(tempPath, targetPath); err != nil {
		return "", AccPatchRelease{}, fmt.Errorf("failed to save ACC Patch APK: %w", err)
	}
	keepTemp = true

	return targetPath, rel, nil
}
