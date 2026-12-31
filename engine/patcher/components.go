package patcher

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"gbf-proxy/config"
)

// Release-injected Xposed module metadata. Defaults match the latest pinned
// module for local development and tests; release CI overrides them via
// Go -ldflags -X after building xposed-release.apk.
var (
	CanonicalModuleSHA256 = "5159ac6394bf500cac74f86750f1135f0a8b2a0f14eb94afb4c06e63f6166c7b"
	CanonicalModuleSize   = "4933016"
	AssetsTag             = "v2.6.1"
)

const (
	CanonicalLicensesSHA256             = "07ebff9961f23ed45efad65eedc8359ece9345fe212a943fdd82353b8b0a2f9f"
	CanonicalPlatformToolsWindowsSHA256 = "e79e5d613cda3912f8dbf77a1ec1b2eaf5de96d93b7fca0a88d9b97c4253ee25"
	CanonicalPlatformToolsDarwinSHA256  = "ee39ad5967e95c2a07f04dbcbde96b1a0c916ba376096db5d2f498b7727a5d1d"
	CanonicalJreWindowsSHA256           = "c7677f06a0a92f593d13c3640718efad034a2ae57bf6e35a813c40399d35a277"
	GitHubRepo                          = "Sagisawa/GBF-Accelerator"
	AssetsRepo                          = "Sagisawa/GBF-Accelerator-Assets"
	ToolchainAssetsTag                  = "v2.3.0"
)

func canonicalModuleSizeBytes() int64 {
	if n, err := strconv.ParseInt(strings.TrimSpace(CanonicalModuleSize), 10, 64); err == nil && n > 0 {
		return n
	}
	return 4933016
}

var (
	proxyMu              sync.RWMutex
	defaultUpstreamProxy string
	canonicalModuleMu    sync.Mutex
)

// SetUpstreamProxy configures the proxy URL to use for downloading companion tools and assets from GitHub.
func SetUpstreamProxy(proxy string) {
	proxyMu.Lock()
	defer proxyMu.Unlock()
	defaultUpstreamProxy = strings.TrimSpace(proxy)
}

// GetUpstreamProxy returns the currently configured proxy URL for downloads.
func GetUpstreamProxy() string {
	proxyMu.RLock()
	defer proxyMu.RUnlock()
	return defaultUpstreamProxy
}

func buildDownloadHTTPClient(proxyURL string) *http.Client {
	transport := &http.Transport{
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: false},
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	}

	if proxyURL == "" {
		proxyURL = GetUpstreamProxy()
	}

	if proxyURL != "" && proxyURL != "auto" && proxyURL != "none" && proxyURL != "direct" {
		if u, err := url.Parse(proxyURL); err == nil {
			transport.Proxy = http.ProxyURL(u)
		} else {
			transport.Proxy = http.ProxyFromEnvironment
		}
	} else {
		transport.Proxy = http.ProxyFromEnvironment
	}

	return &http.Client{
		Transport: transport,
		Timeout:   0, // Streaming download timeouts are governed by context
	}
}

// DisableSystemTools temporarily disables fallback discovery of host system Java
// (JAVA_HOME, Android Studio JBR, system PATH) and host system ADB (C:\platform-tools, SDK, PATH).
// When true, the engine strictly requires the isolated portable tools inside tools/android and jre.
var DisableSystemTools = false

func isSystemToolsDisabled() bool {
	if v := os.Getenv("GBF_DISABLE_SYSTEM_TOOLS"); v != "" {
		return v == "1" || strings.EqualFold(v, "true")
	}
	return DisableSystemTools
}

type ComponentSpec struct {
	ID          string `json:"id"`
	FileName    string `json:"file_name"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	URL         string `json:"url"`
	Description string `json:"description"`
}

type ComponentStatus struct {
	ID          string `json:"id"`
	FileName    string `json:"file_name"`
	Path        string `json:"path"`
	Installed   bool   `json:"installed"`
	Verified    bool   `json:"verified"`
	Size        int64  `json:"size"`
	ExpectedSHA string `json:"expected_sha256"`
	ActualSHA   string `json:"actual_sha256,omitempty"`
	Error       string `json:"error,omitempty"`
}

type ComponentsManifest struct {
	Version     string            `json:"version"`
	InstalledAt string            `json:"installed_at"`
	Components  map[string]string `json:"components"` // ID -> SHA256
}

type DownloadProgress struct {
	Active          bool    `json:"active"`
	CurrentFile     string  `json:"current_file"`
	FileIndex       int     `json:"file_index"`
	TotalFiles      int     `json:"total_files"`
	DownloadedBytes int64   `json:"downloaded_bytes"`
	TotalBytes      int64   `json:"total_bytes"`
	Percent         float64 `json:"percent"`
	SpeedBytesSec   int64   `json:"speed_bytes_sec"`
	Stage           string  `json:"stage"` // "idle", "downloading", "verifying", "done", "error"
	Error           string  `json:"error"`
	ErrorDetails    string  `json:"error_details,omitempty"`
	IsPermissionErr bool    `json:"is_permission_error,omitempty"`
	Done            bool    `json:"done"`
}

// GetAndroidToolsDir returns the canonical directory where Android components live.
func GetAndroidToolsDir() string {
	return filepath.Join(config.GetBaseDir(), "tools", "android")
}

// GetDefaultComponentSpecs returns the authoritative component metadata.
func GetDefaultComponentSpecs() []ComponentSpec {
	moduleReleaseURL := "https://github.com/" + AssetsRepo + "/releases/download/" + AssetsTag + "/"
	toolchainReleaseURL := "https://github.com/" + AssetsRepo + "/releases/download/" + ToolchainAssetsTag + "/"
	return []ComponentSpec{
		{
			ID:          "lspatch",
			FileName:    "lspatch.jar",
			Size:        12106851,
			SHA256:      CanonicalLSPatchSHA256,
			URL:         toolchainReleaseURL + "lspatch.jar",
			Description: "LSPatch Portable 核心 (" + CanonicalLSPatchVersion + ")",
		},
		{
			ID:          "module",
			FileName:    "xposed-release.apk",
			Size:        canonicalModuleSizeBytes(),
			SHA256:      CanonicalModuleSHA256,
			URL:         moduleReleaseURL + "xposed-release.apk",
			Description: "GBF-Accelerator Xposed Module (" + AssetsTag + ")",
		},
		{
			ID:          "licenses",
			FileName:    "THIRD_PARTY_LICENSES.md",
			Size:        1800,
			SHA256:      CanonicalLicensesSHA256,
			URL:         toolchainReleaseURL + "THIRD_PARTY_LICENSES.md",
			Description: "第三方开源许可协议",
		},
	}
}

// GetFullEnvironmentSpecs returns the full closed-loop Android environment specification
// including LSPatch, Xposed module, licenses, and (on supported platforms) platform-tools (ADB) and portable JRE.
func GetFullEnvironmentSpecs() []ComponentSpec {
	return fullEnvironmentSpecsForPlatform(runtime.GOOS, runtime.GOARCH)
}

func fullEnvironmentSpecsForPlatform(goos, goarch string) []ComponentSpec {
	toolchainReleaseURL := "https://github.com/" + AssetsRepo + "/releases/download/" + ToolchainAssetsTag + "/"
	specs := GetDefaultComponentSpecs()

	// Managed platform-tools archive is only included on platforms with pinned canonical SHA-256 checksums.
	switch goos {
	case "darwin":
		specs = append(specs, ComponentSpec{
			ID:          "platform-tools",
			FileName:    "platform-tools-darwin.zip",
			Size:        16110554,
			SHA256:      CanonicalPlatformToolsDarwinSHA256,
			URL:         toolchainReleaseURL + "platform-tools-darwin.zip",
			Description: "Android 平台调试工具 (ADB)",
		})
	case "windows":
		specs = append(specs, ComponentSpec{
			ID:          "platform-tools",
			FileName:    "platform-tools-windows.zip",
			Size:        2890617,
			SHA256:      CanonicalPlatformToolsWindowsSHA256,
			URL:         toolchainReleaseURL + "platform-tools-windows.zip",
			Description: "Android 平台调试工具 (ADB)",
		})
	}

	if goos == "windows" {
		specs = append(specs, ComponentSpec{
			ID:          "jre",
			FileName:    "jre-windows-x64.zip",
			Size:        75796951,
			SHA256:      CanonicalJreWindowsSHA256,
			URL:         toolchainReleaseURL + "jre-windows-x64.zip",
			Description: "便携 Java 21+ 运行环境 (JBR / OpenJDK)",
		})
	} else if goos == "darwin" && goarch == "arm64" {
		specs = append(specs, ComponentSpec{
			ID:          "jre",
			FileName:    "jre-macos-arm64.zip",
			Size:        204381527,
			SHA256:      "3b1ac55c9f7a1e730e9c89d75fbf984456e06048836d55f05a5ce25696833e5d",
			URL:         toolchainReleaseURL + "jre-macos-arm64.zip",
			Description: "便携 Java 21+ 运行环境 (Eclipse Temurin / OpenJDK)",
		})
	}

	return specs
}

// ComputeFileSHA256 calculates the lowercase hex SHA-256 checksum of a file.
func ComputeFileSHA256(filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// CheckComponents verifies whether Android Patch components are installed and uncorrupted.
func CheckComponents(toolsDir string, exeDir string) (allInstalled bool, allVerified bool, statuses []ComponentStatus, errStr string) {
	return CheckComponentsWithSpecs(toolsDir, exeDir, GetDefaultComponentSpecs())
}

// CheckComponentsWithSpecs verifies components against a specified list of ComponentSpecs.
func CheckComponentsWithSpecs(toolsDir string, exeDir string, specs []ComponentSpec) (allInstalled bool, allVerified bool, statuses []ComponentStatus, errStr string) {
	statuses = make([]ComponentStatus, 0, len(specs))
	installedCount := 0
	verifiedCount := 0
	var errs []string

	for _, spec := range specs {
		st := ComponentStatus{
			ID:          spec.ID,
			FileName:    spec.FileName,
			ExpectedSHA: spec.SHA256,
		}

		// Candidate search paths: 1) toolsDir, 2) exeDir/tools/android, 3) exeDir
		candidates := []string{
			filepath.Join(toolsDir, spec.FileName),
		}
		if exeDir != "" && exeDir != toolsDir {
			candidates = append(candidates,
				filepath.Join(exeDir, "tools", "android", spec.FileName),
				filepath.Join(exeDir, spec.FileName),
			)
		}

		var foundPath string
		var foundFi os.FileInfo
		if spec.SHA256 != "" {
			for _, c := range candidates {
				if fi, err := os.Stat(c); err == nil && !fi.IsDir() && fi.Size() > 0 {
					if sha, err := ComputeFileSHA256(c); err == nil && strings.EqualFold(sha, spec.SHA256) {
						foundPath = c
						foundFi = fi
						break
					}
				}
			}
		}
		if foundPath == "" {
			for _, c := range candidates {
				if fi, err := os.Stat(c); err == nil && !fi.IsDir() && fi.Size() > 0 {
					foundPath = c
					foundFi = fi
					break
				}
			}
		}

		if foundPath == "" {
			st.Installed = false
			st.Verified = false
			st.Error = fmt.Sprintf("文件未安装: %s", spec.FileName)
			statuses = append(statuses, st)
			continue
		}

		st.Installed = true
		st.Path = foundPath
		st.Size = foundFi.Size()
		installedCount++

		actualSHA, err := ComputeFileSHA256(foundPath)
		if err != nil {
			st.Verified = false
			st.Error = fmt.Sprintf("计算校验和失败: %v", err)
			errs = append(errs, st.Error)
			statuses = append(statuses, st)
			continue
		}

		st.ActualSHA = actualSHA
		if spec.SHA256 != "" && !strings.EqualFold(actualSHA, spec.SHA256) {
			st.Verified = false
			st.Error = fmt.Sprintf("哈希校验不匹配: 期望 %s, 实际 %s", spec.SHA256, actualSHA)
			errs = append(errs, fmt.Sprintf("%s 校验失败", spec.FileName))
		} else if spec.SHA256 == "" {
			st.Verified = false
			st.Error = "缺少预设SHA-256校验和"
			errs = append(errs, fmt.Sprintf("%s 缺少预设SHA-256校验和", spec.FileName))
		} else {
			st.Verified = true
			verifiedCount++
		}

		statuses = append(statuses, st)
	}

	allInstalled = (installedCount == len(specs))
	allVerified = (verifiedCount == len(specs))
	if len(errs) > 0 {
		errStr = strings.Join(errs, "; ")
	}

	return allInstalled, allVerified, statuses, errStr
}

// DownloadComponents performs streaming download, SHA-256 verification, and atomic placement using default specs.
func DownloadComponents(
	ctx context.Context,
	toolsDir string,
	customURLs map[string]string,
	progressFn func(DownloadProgress),
) error {
	return DownloadComponentsWithSpecs(ctx, toolsDir, GetDefaultComponentSpecs(), customURLs, progressFn)
}

// DownloadComponentsWithSpecs performs streaming download, SHA-256 verification, and atomic placement.
// If any error occurs or context is cancelled, unfinished (.tmp) files are strictly removed.
func DownloadComponentsWithSpecs(
	ctx context.Context,
	toolsDir string,
	specs []ComponentSpec,
	customURLs map[string]string,
	progressFn func(DownloadProgress),
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 15*time.Minute)
		defer cancel()
	}
	if err := os.MkdirAll(toolsDir, 0755); err != nil {
		prog := DownloadProgress{
			Active: false,
			Stage:  "error",
		}
		if IsPermissionError(err) {
			prog.Error = ErrPermissionUserNotice
			prog.ErrorDetails = err.Error()
			prog.IsPermissionErr = true
		} else {
			prog.Error = err.Error()
		}
		if progressFn != nil {
			progressFn(prog)
		}
		return fmt.Errorf("failed to create tools directory: %w", err)
	}

	if len(specs) == 0 {
		specs = GetDefaultComponentSpecs()
	}
	var totalTargetBytes int64 = 0
	for _, s := range specs {
		totalTargetBytes += s.Size
	}

	prog := DownloadProgress{
		Active:          true,
		TotalFiles:      len(specs),
		TotalBytes:      totalTargetBytes,
		DownloadedBytes: 0,
		Percent:         0.0,
		Stage:           "downloading",
	}

	if progressFn != nil {
		progressFn(prog)
	}

	client := buildDownloadHTTPClient("")

	downloadedMap := make(map[string]string)

	for i, spec := range specs {
		select {
		case <-ctx.Done():
			prog.Active = false
			prog.Stage = "error"
			prog.Error = "下载已被用户取消"
			if progressFn != nil {
				progressFn(prog)
			}
			return ctx.Err()
		default:
		}

		prog.FileIndex = i + 1
		prog.CurrentFile = spec.FileName
		targetPath := filepath.Join(toolsDir, spec.FileName)

		// 1. If file already exists and passes SHA-256, verify any archive payload is also
		// unpacked before skipping so a prior extraction failure cannot get stuck.
		if fi, err := os.Stat(targetPath); err == nil && !fi.IsDir() && fi.Size() > 0 {
			if spec.SHA256 != "" {
				if existingSHA, err := ComputeFileSHA256(targetPath); err == nil && strings.EqualFold(existingSHA, spec.SHA256) {
					if spec.ID == "platform-tools" && strings.HasSuffix(spec.FileName, ".zip") {
						adbName := "adb"
						if runtime.GOOS == "windows" {
							adbName = "adb.exe"
						}
						if fiAdb, aErr := os.Stat(filepath.Join(toolsDir, "platform-tools", adbName)); aErr != nil || fiAdb.IsDir() || fiAdb.Size() == 0 {
							if err := unzipArchive(targetPath, toolsDir); err != nil {
								return fmt.Errorf("failed to extract %s: %w", spec.FileName, err)
							}
						}
					} else if spec.ID == "jre" && strings.HasSuffix(spec.FileName, ".zip") {
						jreDir := filepath.Join(config.GetBaseDir(), "jre")
						javaName := "java"
						if runtime.GOOS == "windows" {
							javaName = "java.exe"
						}
						hasJava := false
						_ = filepath.WalkDir(jreDir, func(p string, d os.DirEntry, wErr error) error {
							if wErr != nil || d.IsDir() {
								return nil
							}
							if d.Name() == javaName && filepath.Base(filepath.Dir(p)) == "bin" {
								hasJava = true
								return filepath.SkipAll
							}
							return nil
						})
						if !hasJava {
							if err := os.MkdirAll(jreDir, 0755); err != nil {
								return fmt.Errorf("failed to create jre directory: %w", err)
							}
							if err := unzipArchive(targetPath, jreDir); err != nil {
								return fmt.Errorf("failed to extract %s: %w", spec.FileName, err)
							}
						}
					}
					prog.DownloadedBytes += spec.Size
					prog.Percent = float64(prog.DownloadedBytes) / float64(totalTargetBytes) * 100
					downloadedMap[spec.ID] = existingSHA
					if progressFn != nil {
						progressFn(prog)
					}
					continue
				}
			}
		}

		// 1.1 Check if environment runtime is already satisfied without needing archive download
		if !isSystemToolsDisabled() {
			if spec.ID == "platform-tools" {
				if adbFound, _, _, _ := CheckAdb(toolsDir, ""); adbFound {
					prog.DownloadedBytes += spec.Size
					prog.Percent = float64(prog.DownloadedBytes) / float64(totalTargetBytes) * 100
					downloadedMap[spec.ID] = "installed"
					if progressFn != nil {
						progressFn(prog)
					}
					continue
				}
			} else if spec.ID == "jre" {
				if _, _, err := FindJavaRuntime(""); err == nil {
					prog.DownloadedBytes += spec.Size
					prog.Percent = float64(prog.DownloadedBytes) / float64(totalTargetBytes) * 100
					downloadedMap[spec.ID] = "installed"
					if progressFn != nil {
						progressFn(prog)
					}
					continue
				}
			}
		}

		// 1.2 Check local candidate locations to avoid external network download
		var localCandidate string
		if !isSystemToolsDisabled() {
			switch spec.ID {
			case "module":
				if modPath, err := FindModuleApk("", ""); err == nil && modPath != targetPath {
					if sha, err := ComputeFileSHA256(modPath); err == nil && strings.EqualFold(sha, spec.SHA256) {
						localCandidate = modPath
					}
				}
			case "lspatch":
				if jarPath, err := FindLSPatchJar("", ""); err == nil && jarPath != targetPath {
					if sha, err := ComputeFileSHA256(jarPath); err == nil && strings.EqualFold(sha, spec.SHA256) {
						localCandidate = jarPath
					}
				}
			case "licenses":
				licCandidates := []string{
					filepath.Join(toolsDir, "..", "..", "tools", "gbf-acc-patcher", "THIRD_PARTY_LICENSES.md"),
					filepath.Join(config.GetBaseDir(), "..", "..", "tools", "gbf-acc-patcher", "THIRD_PARTY_LICENSES.md"),
					filepath.Join(config.GetBaseDir(), "..", "tools", "gbf-acc-patcher", "THIRD_PARTY_LICENSES.md"),
					filepath.Join("tools", "gbf-acc-patcher", "THIRD_PARTY_LICENSES.md"),
					filepath.Join(config.GetBaseDir(), "release", "THIRD_PARTY_LICENSES.md"),
					filepath.Join(config.GetBaseDir(), "..", "release", "THIRD_PARTY_LICENSES.md"),
				}
				for _, cand := range licCandidates {
					if cand != targetPath {
						if sha, err := ComputeFileSHA256(cand); err == nil && strings.EqualFold(sha, spec.SHA256) {
							localCandidate = cand
							break
						}
					}
				}
			case "platform-tools":
				ptCandidates := []string{
					filepath.Join(config.GetBaseDir(), "release", spec.FileName),
					filepath.Join(config.GetBaseDir(), "..", "release", spec.FileName),
					filepath.Join(toolsDir, "..", "..", "release", spec.FileName),
					filepath.Join("release", spec.FileName),
				}
				for _, cand := range ptCandidates {
					if cand != targetPath {
						if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && fi.Size() > 0 {
							if spec.SHA256 != "" {
								if sha, err := ComputeFileSHA256(cand); err == nil && strings.EqualFold(sha, spec.SHA256) {
									localCandidate = cand
									break
								}
							}
						}
					}
				}
			case "jre":
				jreCandidates := []string{
					filepath.Join(config.GetBaseDir(), "release", spec.FileName),
					filepath.Join(config.GetBaseDir(), "..", "release", spec.FileName),
					filepath.Join(toolsDir, "..", "..", "release", spec.FileName),
					filepath.Join("release", spec.FileName),
				}
				for _, cand := range jreCandidates {
					if cand != targetPath {
						if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && fi.Size() > 0 {
							if spec.SHA256 != "" {
								if sha, err := ComputeFileSHA256(cand); err == nil && strings.EqualFold(sha, spec.SHA256) {
									localCandidate = cand
									break
								}
							}
						}
					}
				}
			}
		}

		if localCandidate != "" {
			if err := copyFile(localCandidate, targetPath); err != nil {
				prog.Active = false
				prog.Stage = "error"
				if IsPermissionError(err) {
					prog.Error = ErrPermissionUserNotice
					prog.ErrorDetails = err.Error()
					prog.IsPermissionErr = true
				} else {
					prog.Error = err.Error()
					prog.ErrorDetails = ""
					prog.IsPermissionErr = false
				}
				if progressFn != nil {
					progressFn(prog)
				}
				return fmt.Errorf("failed to copy local %s: %w", spec.FileName, err)
			}
			if spec.ID == "platform-tools" && strings.HasSuffix(spec.FileName, ".zip") {
				if err := unzipArchive(targetPath, toolsDir); err != nil {
					prog.Active = false
					prog.Stage = "error"
					if IsPermissionError(err) {
						prog.Error = ErrPermissionUserNotice
						prog.ErrorDetails = err.Error()
						prog.IsPermissionErr = true
					} else {
						prog.Error = err.Error()
						prog.ErrorDetails = ""
						prog.IsPermissionErr = false
					}
					if progressFn != nil {
						progressFn(prog)
					}
					return fmt.Errorf("failed to extract local %s: %w", spec.FileName, err)
				}
			} else if spec.ID == "jre" && strings.HasSuffix(spec.FileName, ".zip") {
				jreDir := filepath.Join(config.GetBaseDir(), "jre")
				if err := os.MkdirAll(jreDir, 0755); err != nil {
					prog.Active = false
					prog.Stage = "error"
					if IsPermissionError(err) {
						prog.Error = ErrPermissionUserNotice
						prog.ErrorDetails = err.Error()
						prog.IsPermissionErr = true
					} else {
						prog.Error = err.Error()
						prog.ErrorDetails = ""
						prog.IsPermissionErr = false
					}
					if progressFn != nil {
						progressFn(prog)
					}
					return fmt.Errorf("failed to create jre directory: %w", err)
				}
				if err := unzipArchive(targetPath, jreDir); err != nil {
					prog.Active = false
					prog.Stage = "error"
					if IsPermissionError(err) {
						prog.Error = ErrPermissionUserNotice
						prog.ErrorDetails = err.Error()
						prog.IsPermissionErr = true
					} else {
						prog.Error = err.Error()
						prog.ErrorDetails = ""
						prog.IsPermissionErr = false
					}
					if progressFn != nil {
						progressFn(prog)
					}
					return fmt.Errorf("failed to extract local %s: %w", spec.FileName, err)
				}
			}
			actualSHA := spec.SHA256
			if actualSHA == "" {
				actualSHA, _ = ComputeFileSHA256(targetPath)
			}
			prog.DownloadedBytes += spec.Size
			prog.Percent = float64(prog.DownloadedBytes) / float64(totalTargetBytes) * 100
			downloadedMap[spec.ID] = actualSHA
			if progressFn != nil {
				progressFn(prog)
			}
			continue
		}

		if strings.TrimSpace(spec.SHA256) == "" {
			err := fmt.Errorf("missing expected SHA-256 checksum for %s", spec.FileName)
			prog.Active = false
			prog.Stage = "error"
			prog.Error = err.Error()
			prog.ErrorDetails = ""
			prog.IsPermissionErr = false
			if progressFn != nil {
				progressFn(prog)
			}
			return err
		}

		// 2. Resolve URL
		downloadURL := spec.URL
		if customURLs != nil && customURLs[spec.ID] != "" {
			downloadURL = customURLs[spec.ID]
		}

		tempPath := filepath.Join(toolsDir, spec.FileName+".tmp")
		_ = os.Remove(tempPath) // Remove any previous stale temp file

		cleanupTemp := func() {
			_ = os.Remove(tempPath)
		}

		// 3. Download stream to temp file
		err := func() error {
			defer func() {
				// Safety cleanup if error occurred
			}()

			req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
			if err != nil {
				cleanupTemp()
				return fmt.Errorf("failed to create request for %s: %w", spec.FileName, err)
			}
			req.Header.Set("User-Agent", "GBF-Accelerator/"+config.AppVersion)

			resp, err := client.Do(req)
			if err != nil {
				cleanupTemp()
				return fmt.Errorf("failed to download %s: %w", spec.FileName, err)
			}
			defer resp.Body.Close()

			if resp.StatusCode == http.StatusNotFound {
				cleanupTemp()
				return fmt.Errorf("failed to download %s: HTTP 404 Not Found (当前版本 v%s 尚未在 GitHub Release 发布，请使用已包含工具的本地完整包)", spec.FileName, config.AppVersion)
			}

			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				cleanupTemp()
				return fmt.Errorf("failed to download %s: HTTP %d %s", spec.FileName, resp.StatusCode, resp.Status)
			}

			outF, err := os.Create(tempPath)
			if err != nil {
				cleanupTemp()
				return fmt.Errorf("failed to create temp file for %s: %w", spec.FileName, err)
			}
			defer outF.Close()

			hasher := sha256.New()
			multiWriter := io.MultiWriter(outF, hasher)

			// Read with progress tracking
			buf := make([]byte, 64*1024)
			var fileDownloaded int64 = 0
			lastTime := time.Now()
			var bytesSinceLastTime int64 = 0

			for {
				select {
				case <-ctx.Done():
					_ = outF.Close()
					cleanupTemp()
					return ctx.Err()
				default:
				}

				n, readErr := resp.Body.Read(buf)
				if n > 0 {
					if _, writeErr := multiWriter.Write(buf[:n]); writeErr != nil {
						_ = outF.Close()
						cleanupTemp()
						return fmt.Errorf("failed to write data for %s: %w", spec.FileName, writeErr)
					}

					fileDownloaded += int64(n)
					prog.DownloadedBytes += int64(n)
					bytesSinceLastTime += int64(n)

					now := time.Now()
					elapsed := now.Sub(lastTime)
					if elapsed >= 300*time.Millisecond {
						prog.SpeedBytesSec = int64(float64(bytesSinceLastTime) / elapsed.Seconds())
						lastTime = now
						bytesSinceLastTime = 0
					}

					prog.Percent = float64(prog.DownloadedBytes) / float64(totalTargetBytes) * 100
					if prog.Percent > 99.0 && i < len(specs)-1 {
						prog.Percent = 99.0
					}
					if progressFn != nil {
						progressFn(prog)
					}
				}

				if readErr == io.EOF {
					break
				}
				if readErr != nil {
					_ = outF.Close()
					cleanupTemp()
					return fmt.Errorf("read error during download of %s: %w", spec.FileName, readErr)
				}
			}

			_ = outF.Close()

			// 4. Verify SHA-256
			prog.Stage = "verifying"
			if progressFn != nil {
				progressFn(prog)
			}

			actualSHA := hex.EncodeToString(hasher.Sum(nil))
			if spec.SHA256 == "" {
				cleanupTemp()
				_ = os.Remove(targetPath)
				return fmt.Errorf("missing expected SHA-256 checksum for %s", spec.FileName)
			}
			if !strings.EqualFold(actualSHA, spec.SHA256) {
				cleanupTemp()
				_ = os.Remove(targetPath)
				return fmt.Errorf("checksum validation failed for %s: expected %s, got %s", spec.FileName, spec.SHA256, actualSHA)
			}

			// 5. Atomic rename to target (do not remove prior valid target before rename succeeds)
			if err := os.Rename(tempPath, targetPath); err != nil {
				cleanupTemp()
				return fmt.Errorf("failed to finalize component %s: %w", spec.FileName, err)
			}

			// Automatically unpack archives into their canonical tool locations
			if spec.ID == "platform-tools" && strings.HasSuffix(spec.FileName, ".zip") {
				if err := unzipArchive(targetPath, toolsDir); err != nil {
					return fmt.Errorf("failed to extract %s: %w", spec.FileName, err)
				}
			} else if spec.ID == "jre" && strings.HasSuffix(spec.FileName, ".zip") {
				jreDir := filepath.Join(config.GetBaseDir(), "jre")
				if err := os.MkdirAll(jreDir, 0755); err != nil {
					return fmt.Errorf("failed to create jre directory: %w", err)
				}
				if err := unzipArchive(targetPath, jreDir); err != nil {
					return fmt.Errorf("failed to extract %s: %w", spec.FileName, err)
				}
			}

			downloadedMap[spec.ID] = actualSHA
			prog.Stage = "downloading"
			return nil
		}()

		if err != nil {
			prog.Active = false
			prog.Stage = "error"
			if IsPermissionError(err) {
				prog.Error = ErrPermissionUserNotice
				prog.ErrorDetails = err.Error()
				prog.IsPermissionErr = true
			} else {
				prog.Error = err.Error()
				prog.ErrorDetails = ""
				prog.IsPermissionErr = false
			}
			if progressFn != nil {
				progressFn(prog)
			}
			return err
		}
	}

	// 6. Write manifest.json
	manifest := ComponentsManifest{
		Version:     config.AppVersion,
		InstalledAt: time.Now().UTC().Format(time.RFC3339),
		Components:  downloadedMap,
	}
	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err == nil {
		if err := os.WriteFile(filepath.Join(toolsDir, "manifest.json"), manifestData, 0644); err != nil {
			prog.Active = false
			prog.Stage = "error"
			if IsPermissionError(err) {
				prog.Error = ErrPermissionUserNotice
				prog.ErrorDetails = err.Error()
				prog.IsPermissionErr = true
			} else {
				prog.Error = err.Error()
				prog.ErrorDetails = ""
				prog.IsPermissionErr = false
			}
			if progressFn != nil {
				progressFn(prog)
			}
			return fmt.Errorf("failed to write manifest.json: %w", err)
		}
	}

	prog.Active = false
	prog.Done = true
	prog.Stage = "done"
	prog.Percent = 100.0
	prog.SpeedBytesSec = 0
	if progressFn != nil {
		progressFn(prog)
	}

	return nil
}

// HostAppReleaseName returns the canonical release file name for the Android host app asset.
func HostAppReleaseName() string {
	return fmt.Sprintf("GBF_Accelerator_v%s_Android.apk", config.AppVersion)
}

const CanonicalHostAppPackageName = "com.sagisawa.gbfaccelerator"

// ValidateHostAppApk verifies that an APK file is structurally valid and carries the
// canonical GBF-Accelerator Android host package name.
//
// NOTE (Audit M-02): This function performs structural sanity checks (file size,
// AXML manifest parsing, and canonical package name). It does NOT perform cryptographic
// integrity or APK signature verification. Full mitigation requires cryptographic
// verification for official release APKs against trusted SHA-256 or release signing certificate.
func ValidateHostAppApk(apkPath string) error {
	fi, err := os.Stat(apkPath)
	if err != nil {
		return err
	}
	if fi.IsDir() || fi.Size() <= 1024*1024 {
		return fmt.Errorf("invalid host app APK size (%d bytes)", fi.Size())
	}
	info, err := parseApkManifestInfo(apkPath)
	if err != nil {
		return fmt.Errorf("invalid host app APK manifest: %w", err)
	}
	if info.PackageName != CanonicalHostAppPackageName {
		return fmt.Errorf("unexpected host app package name %q (want %q)", info.PackageName, CanonicalHostAppPackageName)
	}
	return nil
}

// FindOrFetchHostApp locates the GBF-Accelerator Android Host App APK locally,
// or on-demand downloads it from the official GitHub Release asset if not present locally.
// Note: This is strictly called on-demand when the user explicitly triggers installation.
func FindOrFetchHostApp(ctx context.Context, toolsDir string, exeDir string) (string, error) {
	candidates := []string{
		filepath.Join(toolsDir, HostAppReleaseName()),
		filepath.Join(toolsDir, "GBF_Accelerator_Android.apk"),
		filepath.Join(toolsDir, "app-release.apk"),
		filepath.Join(exeDir, "release", HostAppReleaseName()),
		filepath.Join(exeDir, "release", "app-release.apk"),
		filepath.Join(exeDir, "..", "release", HostAppReleaseName()),
		filepath.Join(exeDir, "..", "android", "app", "build", "outputs", "apk", "release", "app-release.apk"),
		filepath.Join(exeDir, "..", "android", "app", "build", "outputs", "apk", "debug", "app-debug.apk"),
	}

	for _, cand := range candidates {
		if err := ValidateHostAppApk(cand); err == nil {
			return cand, nil
		}
	}

	// Not found locally -> On-demand download from project Release assets
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 15*time.Minute)
		defer cancel()
	}
	if err := os.MkdirAll(toolsDir, 0755); err != nil {
		return "", fmt.Errorf("failed to create tools directory: %w", err)
	}

	targetPath := filepath.Join(toolsDir, HostAppReleaseName())
	tempPath := targetPath + ".downloading"
	_ = os.Remove(tempPath)

	tag := "v" + config.AppVersion
	downloadURL := fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", GitHubRepo, tag, HostAppReleaseName())

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 180*time.Second)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", fmt.Errorf("failed to build download request: %w", err)
	}
	req.Header.Set("User-Agent", "GBF-Accelerator/"+config.AppVersion)

	client := buildDownloadHTTPClient(GetUpstreamProxy())
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to download Android app (%s): %w", downloadURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to download Android app: HTTP %d from %s", resp.StatusCode, downloadURL)
	}

	outF, err := os.OpenFile(tempPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return "", fmt.Errorf("failed to create temp file: %w", err)
	}
	defer func() {
		_ = outF.Close()
		_ = os.Remove(tempPath)
	}()

	if _, err := io.Copy(outF, resp.Body); err != nil {
		return "", fmt.Errorf("download interrupted: %w", err)
	}
	_ = outF.Close()

	if err := ValidateHostAppApk(tempPath); err != nil {
		return "", fmt.Errorf("downloaded Android app failed verification: %w", err)
	}

	if err := os.Rename(tempPath, targetPath); err != nil {
		return "", fmt.Errorf("failed to save Android app to target path: %w", err)
	}

	return targetPath, nil
}

// FetchCanonicalModule downloads the authoritative xposed-release.apk from GitHub Assets release,
// validates its cryptographic SHA-256 against CanonicalModuleSHA256, and atomically places it into toolsDir.
func FetchCanonicalModule(ctx context.Context, toolsDir string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
	}
	if toolsDir == "" {
		toolsDir = GetAndroidToolsDir()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 15*time.Minute)
		defer cancel()
	}
	if err := os.MkdirAll(toolsDir, 0755); err != nil {
		return "", fmt.Errorf("failed to create tools directory: %w", err)
	}

	targetPath := filepath.Join(toolsDir, "xposed-release.apk")
	tmpFile, err := os.CreateTemp(toolsDir, "xposed-release-*.apk.tmp")
	if err != nil {
		return "", fmt.Errorf("failed to create temp file: %w", err)
	}
	tempPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer func() {
		_ = os.Remove(tempPath)
	}()

	downloadURL := fmt.Sprintf("https://github.com/%s/releases/download/%s/xposed-release.apk", AssetsRepo, AssetsTag)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", fmt.Errorf("failed to build download request: %w", err)
	}
	req.Header.Set("User-Agent", "GBF-Accelerator/"+config.AppVersion)

	client := buildDownloadHTTPClient(GetUpstreamProxy())
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to download canonical module from %s: %w", downloadURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to download canonical module: HTTP %d from %s", resp.StatusCode, downloadURL)
	}

	outF, err := os.OpenFile(tempPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return "", fmt.Errorf("failed to create temp file: %w", err)
	}

	hasher := sha256.New()
	mw := io.MultiWriter(outF, hasher)

	if _, err := io.Copy(mw, resp.Body); err != nil {
		_ = outF.Close()
		return "", fmt.Errorf("download of canonical module interrupted: %w", err)
	}
	_ = outF.Close()

	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(actualSHA, CanonicalModuleSHA256) {
		return "", fmt.Errorf("canonical module hash mismatch: expected %s, got %s", CanonicalModuleSHA256, actualSHA)
	}

	if err := os.Rename(tempPath, targetPath); err != nil {
		return "", fmt.Errorf("failed to finalize canonical module to %s: %w", targetPath, err)
	}

	return targetPath, nil
}

// EnsureCanonicalModule locates the Xposed module APK that matches CanonicalModuleSHA256.
// If not found locally or if the local version is outdated/corrupted, it automatically
// fetches the latest canonical module from GitHub Assets and updates toolsDir.
func EnsureCanonicalModule(ctx context.Context, toolsDir string, exeDir string, logFn func(string)) (string, error) {
	canonicalModuleMu.Lock()
	defer canonicalModuleMu.Unlock()

	if toolsDir == "" {
		toolsDir = GetAndroidToolsDir()
	}

	// 1. Check all local candidates for a match with CanonicalModuleSHA256
	candidates := []string{
		filepath.Join(toolsDir, "xposed-release.apk"),
		filepath.Join(exeDir, "tools", "android", "xposed-release.apk"),
		filepath.Join(exeDir, "xposed-release.apk"),
		filepath.Join("tools", "android", "xposed-release.apk"),
		filepath.Join("bin", "tools", "android", "xposed-release.apk"),
		filepath.Join(exeDir, "android", "xposed", "build", "outputs", "apk", "release", "xposed-release.apk"),
		filepath.Join(exeDir, "..", "..", "android", "xposed", "build", "outputs", "apk", "release", "xposed-release.apk"),
		filepath.Join(exeDir, "..", "android", "xposed", "build", "outputs", "apk", "release", "xposed-release.apk"),
		filepath.Join("android", "xposed", "build", "outputs", "apk", "release", "xposed-release.apk"),
	}

	for _, cand := range candidates {
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && fi.Size() > 0 {
			if sha, err := ComputeFileSHA256(cand); err == nil && strings.EqualFold(sha, CanonicalModuleSHA256) {
				targetPath := filepath.Join(toolsDir, "xposed-release.apk")
				if cand != targetPath {
					_ = os.MkdirAll(toolsDir, 0755)
					_ = copyFile(cand, targetPath)
					return targetPath, nil
				}
				return cand, nil
			}
		}
	}

	// 2. None matched the canonical hash -> local module is missing or outdated.
	if logFn != nil {
		logFn(fmt.Sprintf("检测到内嵌模块非最新版本 (需要 v%s, SHA: %.8s...)，正在自动下载最新官方模块...", AssetsTag, CanonicalModuleSHA256))
	}

	path, err := FetchCanonicalModule(ctx, toolsDir)
	if err != nil {
		return "", err
	}

	if logFn != nil {
		logFn(fmt.Sprintf("已成功下载并校验最新 Xposed 内嵌模块 (v%s)", AssetsTag))
	}

	return path, nil
}

// InstallAllComponents downloads, validates, and sets up all components for the complete Android environment.
func InstallAllComponents(
	ctx context.Context,
	toolsDir string,
	customURLs map[string]string,
	progressFn func(DownloadProgress),
) error {
	specs := GetFullEnvironmentSpecs()
	return DownloadComponentsWithSpecs(ctx, toolsDir, specs, customURLs, progressFn)
}

// StopAdbSafely stops the ADB server process to allow clean uninstallation.
// It strictly targets managed ADB instances inside toolsDir or exeDir, avoiding
// terminating user or external system ADB daemons.
func StopAdbSafely() {
	toolsDir := GetAndroidToolsDir()
	exeDir := ""
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}
	if adbPath, err := FindAdb(toolsDir, exeDir); err == nil {
		if isPathContained(toolsDir, adbPath) || (exeDir != "" && isPathContained(exeDir, adbPath)) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, adbPath, "kill-server")
			prepareCmd(cmd)
			_ = cmd.Run()
		}
	}

	if runtime.GOOS == "windows" {
		stopManagedWindowsAdb(toolsDir, exeDir)
	}
}

func stopManagedWindowsAdb(toolsDir, exeDir string) {
	if runtime.GOOS != "windows" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command",
		`Get-CimInstance Win32_Process -Filter "Name = 'adb.exe'" | Select-Object -Property ProcessId, ExecutablePath | ConvertTo-Json`)
	prepareCmd(cmd)
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return
	}

	type procInfo struct {
		ProcessId      int    `json:"ProcessId"`
		ExecutablePath string `json:"ExecutablePath"`
	}

	var procs []procInfo
	trimmed := strings.TrimSpace(string(out))
	if strings.HasPrefix(trimmed, "[") {
		_ = json.Unmarshal([]byte(trimmed), &procs)
	} else if strings.HasPrefix(trimmed, "{") {
		var single procInfo
		if err := json.Unmarshal([]byte(trimmed), &single); err == nil {
			procs = append(procs, single)
		}
	}

	for _, p := range procs {
		if p.ProcessId <= 4 || p.ExecutablePath == "" {
			continue
		}
		if isPathContained(toolsDir, p.ExecutablePath) || (exeDir != "" && isPathContained(exeDir, p.ExecutablePath)) {
			kCtx, kCancel := context.WithTimeout(context.Background(), 2*time.Second)
			kCmd := exec.CommandContext(kCtx, "taskkill", "/F", "/PID", strconv.Itoa(p.ProcessId))
			prepareCmd(kCmd)
			_ = kCmd.Run()
			kCancel()
		}
	}
}

// UninstallAllComponents safely stops any active ADB daemons and recursively purges
// the tools/android and jre runtime directories, returning freed file count and total bytes.
func UninstallAllComponents() (int, int64, error) {
	StopAdbSafely()

	var totalFiles int
	var totalBytes int64

	countAndRemove := func(dir string) {
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			return
		}
		_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
			if err == nil && info != nil && !info.IsDir() {
				totalFiles++
				totalBytes += info.Size()
			}
			return nil
		})
		_ = os.RemoveAll(dir)
	}

	toolsDir := GetAndroidToolsDir()
	countAndRemove(toolsDir)

	jreDir := filepath.Join(config.GetBaseDir(), "jre")
	countAndRemove(jreDir)

	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		if exeDir != config.GetBaseDir() {
			countAndRemove(filepath.Join(exeDir, "tools", "android"))
			countAndRemove(filepath.Join(exeDir, "jre"))
		}
	}

	return totalFiles, totalBytes, nil
}
