package config

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// Standard error codes for cache directory validation
const (
	ErrCodeEmpty             = "ERR_EMPTY_PATH"
	ErrCodeRoot              = "ERR_ROOT_DIRECTORY"
	ErrCodeDriveRoot         = "ERR_DRIVE_ROOT"
	ErrCodeUNCRoot           = "ERR_UNC_ROOT"
	ErrCodeSystemDir         = "ERR_SYSTEM_DIRECTORY"
	ErrCodeUserProtectedDir  = "ERR_USER_PROTECTED_DIRECTORY"
	ErrCodeAncestorProtected = "ERR_ANCESTOR_PROTECTED_DIRECTORY"
	ErrCodeInvalidPath       = "ERR_INVALID_PATH"
	ErrCodeNotWritable       = "ERR_DIRECTORY_NOT_WRITABLE"
)

// CacheDirValidationError is a structured error returned when a candidate
// cache directory is rejected during configuration saving or modification.
type CacheDirValidationError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Path    string `json:"path"`
}

func (e *CacheDirValidationError) Error() string {
	return fmt.Sprintf("invalid cache directory %q (%s): %s", e.Path, e.Code, e.Message)
}

func dirErr(p, code, msg string) error {
	return &CacheDirValidationError{Code: code, Message: msg, Path: p}
}

// IsSystemJunk returns true if the filename represents OS metadata or system junk
// that should be ignored when determining if a directory is clean or empty,
// and should never be deleted by ClearAll.
func IsSystemJunk(name string) bool {
	base := strings.ToLower(filepath.Base(name))
	return base == ".ds_store" || strings.HasPrefix(base, "._") ||
		strings.Contains(" .spotlight-v100 .fseventsd .trashes thumbs.db desktop.ini $recycle.bin system volume information ", " "+base+" ")
}

// IsDirClean checks whether a directory exists and contains no non-junk files.
func IsDirClean(dirPath string) (bool, error) {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		if os.IsNotExist(err) {
			return true, nil
		}
		return false, err
	}
	for _, e := range entries {
		if !IsSystemJunk(e.Name()) {
			return false, nil
		}
	}
	return true, nil
}

// resolveSymlinksWithAncestors evaluates symlinks on the path. If the path does not
// yet exist on disk, it walks up to the nearest existing ancestor, evaluates symlinks
// on that ancestor, and re-attaches the trailing non-existent segments.
func resolveSymlinksWithAncestors(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	clean := filepath.Clean(p)
	for cur := filepath.Dir(clean); cur != clean && cur != "." && cur != ""; cur = filepath.Dir(cur) {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			if rel, err := filepath.Rel(cur, clean); err == nil {
				return filepath.Join(resolved, rel)
			}
			break
		}
	}
	return clean
}

// ValidateCacheDir validates that rawPath is a safe directory for storing cache.
func ValidateCacheDir(rawPath string) error {
	resolved := resolveSymlinksWithAncestors(rawPath)
	homeDir, _ := os.UserHomeDir()
	return ValidateCacheDirForPlatform(resolved, runtime.GOOS, homeDir, nil)
}

func normalizePath(p string, isWindows, caseInsensitive bool) string {
	s := strings.TrimSpace(p)
	if s == "" {
		return ""
	}
	if isWindows {
		s = strings.ReplaceAll(s, "\\", "/")
		if len(s) >= 8 && strings.EqualFold(s[:8], "//?/unc/") {
			s = "//" + s[8:]
		} else if strings.HasPrefix(s, "//?/") {
			s = s[4:]
		}
	}
	if caseInsensitive {
		s = strings.ToLower(s)
	}
	isUNC := isWindows && strings.HasPrefix(s, "//")
	s = path.Clean(s)
	if isUNC && !strings.HasPrefix(s, "//") {
		s = "/" + s
	}
	return s
}

func isSubpath(p, parent string) bool {
	return p == parent || strings.HasPrefix(p, parent+"/")
}

func isAtOrDirectChildOf(p, parent string) bool {
	if p == parent {
		return true
	}
	if !strings.HasPrefix(p, parent+"/") {
		return false
	}
	return !strings.Contains(p[len(parent)+1:], "/")
}

func isDarwinAppBundleContents(p string) bool {
	const prefix = "/applications/"
	if !strings.HasPrefix(p, prefix) {
		return false
	}
	rest := p[len(prefix):]
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return false
	}
	bundle := rest[:slash]
	if !strings.HasSuffix(bundle, ".app") {
		return false
	}
	sub := rest[slash+1:]
	return sub == "contents" || strings.HasPrefix(sub, "contents/")
}

func isDriveRoot(norm string) bool {
	return (len(norm) == 2 || (len(norm) == 3 && norm[2] == '/')) && norm[1] == ':' && ((norm[0] >= 'a' && norm[0] <= 'z') || (norm[0] >= 'A' && norm[0] <= 'Z'))
}

var (
	winSystemDirs = []string{
		"windows", "recovery", "$recycle.bin", "system volume information",
		"programdata/microsoft", "programdata/package cache",
	}
	winProgramFilesSysSubdirs = []string{
		"common files", "windowsapps", "modifiablewindowsapps",
		"windows defender", "windows defender advanced threat protection",
		"windows nt", "windowspowershell", "internet explorer",
		"windows mail", "windows media player", "windows photo viewer",
		"windows portable devices", "windows security",
	}
	winAppContainerDirs  = []string{"program files", "program files (x86)", "programdata"}
	unixStrictSysDirs    = []string{"/bin", "/sbin", "/usr", "/etc", "/dev", "/proc", "/sys", "/private/etc", "/system", "/library", "/applications/utilities"}
	unixAppContainerDirs = []string{"/applications"}
	unixAllowSubSys      = []string{"/var", "/tmp", "/private/var", "/private/tmp", "/private", "/users", "/home", "/volumes", "/mnt", "/media"}
	standardUserFolders  = []string{"desktop", "downloads", "documents", "pictures", "music", "videos", "movies"}
)

// ValidateCacheDirForPlatform is the platform-independent core validation logic.
func ValidateCacheDirForPlatform(rawPath, targetGOOS, homeDir string, evalSymlinks func(string) (string, error)) error {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return dirErr(rawPath, ErrCodeEmpty, "cache directory cannot be empty")
	}

	isWindows := targetGOOS == "windows"
	caseInsensitive := isWindows || targetGOOS == "darwin"

	resolved := trimmed
	if evalSymlinks != nil {
		if res, err := evalSymlinks(trimmed); err == nil && res != "" {
			resolved = res
		}
	}

	norm := normalizePath(resolved, isWindows, caseInsensitive)
	if norm == "/" || norm == "." || norm == "" {
		return dirErr(rawPath, ErrCodeRoot, "root directory (/) cannot be used as cache directory")
	}

	if isWindows {
		if isDriveRoot(norm) {
			return dirErr(rawPath, ErrCodeDriveRoot, "drive root (e.g. C:\\) cannot be used as cache directory")
		} else if strings.HasPrefix(norm, "//") && len(strings.Split(strings.Trim(norm, "/"), "/")) <= 2 {
			return dirErr(rawPath, ErrCodeUNCRoot, "network share root (e.g. \\\\server\\share) cannot be used as cache directory")
		}
	}

	checkPath, checkDirs, appContainerDirs, allowSubSys := norm, unixStrictSysDirs, unixAppContainerDirs, unixAllowSubSys
	if isWindows {
		checkDirs, appContainerDirs, allowSubSys = winSystemDirs, winAppContainerDirs, []string{"users"}
		if len(norm) >= 2 && norm[1] == ':' {
			checkPath = strings.TrimPrefix(norm[2:], "/")
		}
	}
	for _, sys := range checkDirs {
		if isSubpath(checkPath, sys) {
			return dirErr(rawPath, ErrCodeSystemDir, fmt.Sprintf("system directory %q cannot be used as cache directory", resolved))
		}
	}
	if isWindows {
		for _, pf := range []string{"program files", "program files (x86)"} {
			for _, sub := range winProgramFilesSysSubdirs {
				if isSubpath(checkPath, pf+"/"+sub) {
					return dirErr(rawPath, ErrCodeSystemDir, fmt.Sprintf("system directory %q cannot be used as cache directory", resolved))
				}
			}
		}
	} else if targetGOOS == "darwin" && isDarwinAppBundleContents(checkPath) {
		return dirErr(rawPath, ErrCodeSystemDir, fmt.Sprintf("system directory %q cannot be used as cache directory", resolved))
	}
	for _, container := range appContainerDirs {
		if isAtOrDirectChildOf(checkPath, container) {
			return dirErr(rawPath, ErrCodeSystemDir, fmt.Sprintf("application container directory %q cannot be used directly as cache directory; please choose a dedicated subdirectory inside an application folder", resolved))
		}
	}
	if homeDir != "" {
		if normHome := normalizePath(homeDir, isWindows, caseInsensitive); normHome != "" {
			if norm == normHome {
				return dirErr(rawPath, ErrCodeUserProtectedDir, "user home directory cannot be used directly as cache directory; please choose a dedicated subdirectory")
			} else if !isDriveRoot(norm) && norm != "/" && norm != "" && strings.HasPrefix(normHome, norm+"/") {
				return dirErr(rawPath, ErrCodeAncestorProtected, fmt.Sprintf("ancestor directory %q of user home cannot be used as cache directory", resolved))
			}
			for _, folder := range standardUserFolders {
				if strings.EqualFold(norm, normHome+"/"+folder) {
					return dirErr(rawPath, ErrCodeUserProtectedDir, fmt.Sprintf("standard user folder %q cannot be used directly as cache directory; please choose a dedicated subdirectory", folder))
				}
			}
		}
	}

	for _, sys := range allowSubSys {
		if checkPath == sys {
			return dirErr(rawPath, ErrCodeSystemDir, fmt.Sprintf("system root directory %q cannot be used as cache directory; please use a dedicated subdirectory", resolved))
		}
	}

	return nil
}

// CheckCacheDirWritable verifies that rawPath exists as a writable directory or can be
// created under its nearest existing ancestor without leaving probe artifacts on disk.
func CheckCacheDirWritable(rawPath string) error {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return dirErr(rawPath, ErrCodeEmpty, "cache directory cannot be empty")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		abs = filepath.Clean(trimmed)
	}

	fi, statErr := os.Stat(abs)
	if statErr == nil {
		if !fi.IsDir() {
			return dirErr(rawPath, ErrCodeNotWritable, fmt.Sprintf("cache path %q is a file, not a directory", rawPath))
		}
		f, err := os.CreateTemp(abs, ".gbf_write_probe.*")
		if err != nil {
			return dirErr(rawPath, ErrCodeNotWritable, fmt.Sprintf("cache directory %q is not writable (check folder permissions): %v", rawPath, err))
		}
		name := f.Name()
		_ = f.Close()
		_ = os.Remove(name)
		return nil
	}
	if !os.IsNotExist(statErr) {
		return dirErr(rawPath, ErrCodeNotWritable, fmt.Sprintf("cannot access cache directory %q: %v", rawPath, statErr))
	}

	cur := filepath.Dir(abs)
	var parentFi os.FileInfo
	var parentErr error
	for {
		parentFi, parentErr = os.Stat(cur)
		if parentErr == nil || !os.IsNotExist(parentErr) {
			break
		}
		next := filepath.Dir(cur)
		if next == cur {
			break
		}
		cur = next
	}
	if parentErr != nil {
		return dirErr(rawPath, ErrCodeNotWritable, fmt.Sprintf("parent directory %q cannot host cache directory %q: %v", cur, rawPath, parentErr))
	}
	if !parentFi.IsDir() {
		return dirErr(rawPath, ErrCodeNotWritable, fmt.Sprintf("parent path %q is not a directory for %q", cur, rawPath))
	}

	probeDir, err := os.MkdirTemp(cur, ".gbf_write_probe.*")
	if err != nil {
		return dirErr(rawPath, ErrCodeNotWritable, fmt.Sprintf("cannot create cache directory under %q (permission denied or read-only): %v", cur, err))
	}
	defer os.RemoveAll(probeDir)

	if err := os.WriteFile(filepath.Join(probeDir, "probe"), []byte("ok"), 0644); err != nil {
		return dirErr(rawPath, ErrCodeNotWritable, fmt.Sprintf("cannot write files under %q: %v", cur, err))
	}
	return nil
}
