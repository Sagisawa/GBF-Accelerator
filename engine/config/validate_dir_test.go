package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type cacheDirGroup struct {
	paths   []string
	wantErr bool
	errCode string
}

func runCacheDirTests(t *testing.T, targetGOOS, homeDir string, groups []cacheDirGroup) {
	t.Helper()
	for _, g := range groups {
		for _, p := range g.paths {
			err := ValidateCacheDirForPlatform(p, targetGOOS, homeDir, nil)
			vErr, ok := err.(*CacheDirValidationError)
			if (!g.wantErr && err != nil) || (g.wantErr && (!ok || (g.errCode != "" && vErr.Code != g.errCode))) {
				t.Errorf("[%s] %q: wantErr=%v code=%s, got %v", targetGOOS, p, g.wantErr, g.errCode, err)
			}
		}
	}
}

func TestValidateCacheDir_Platforms(t *testing.T) {
	unixCommonSys := []string{"/bin", "/sbin", "/usr", "/usr/bin", "/usr/local/bin", "/etc", "/var", "/tmp", "/mnt", "/media"}
	linuxUserProtected := []string{"/home/testuser"}
	for _, d := range []string{"Downloads", "Desktop", "Documents", "Pictures", "Music", "Videos"} {
		linuxUserProtected = append(linuxUserProtected, "/home/testuser/"+d, "/home/testuser/"+strings.ToLower(d))
	}
	for _, tc := range []struct {
		goos   string
		home   string
		groups []cacheDirGroup
	}{
		{goos: "windows", home: `C:\Users\TestUser`, groups: []cacheDirGroup{
			{paths: []string{`\`, `/`, `.`, `C:\..`, `\\?\`}, wantErr: true, errCode: ErrCodeRoot},
			{paths: []string{`C:\`, `c:\`, `C:/`, `C:`, `D:\`, `\\?\C:\`, `\\?\C:/`}, wantErr: true, errCode: ErrCodeDriveRoot},
			{paths: []string{`\\fileserver\share`, `\\fileserver\share\`, `//fileserver/share`, `\\?\UNC\fileserver\share`, `\\`, `//`, `\\?\UNC\`, `\\fileserver`, `\\fileserver\`}, wantErr: true, errCode: ErrCodeUNCRoot},
			{paths: []string{`\\fileserver\share\gbf_cache`, `\\?\UNC\fileserver\share\gbf_cache`, `\\fileserver\share\games\cache`}, wantErr: false},
			{paths: []string{`C:\Windows`, `c:\windows`, `C:\Windows\System32`, `C:\Program Files`, `C:\Program Files (x86)`, `C:\Program Files\Common Files`, `C:\ProgramData`, `C:\Recovery`, `C:\$Recycle.Bin`, `D:\$Recycle.Bin`, `C:\System Volume Information`, `D:\System Volume Information`}, wantErr: true, errCode: ErrCodeSystemDir},
			{paths: []string{`D:\Program Files`, `D:\Program Files\Acgpower`, `C:\Program Files\Acgpower`, `C:\Program Files (x86)\Acgpower`, `C:\ProgramData\Acgpower`, `C:\Program Files\Common Files\Microsoft Shared`, `C:\Program Files (x86)\Common Files\System`, `C:\Program Files\WindowsApps\App\cache`, `C:\Program Files\Windows Defender\cache`, `C:\Program Files (x86)\Windows Defender\cache`, `C:\ProgramData\Microsoft\Windows\cache`}, wantErr: true, errCode: ErrCodeSystemDir},
			{paths: []string{`C:\Users\TestUser`, `c:\users\testuser`, `C:\Users\TestUser\Downloads`, `C:\Users\TestUser\Desktop`, `C:\Users\TestUser\Documents`, `C:\Users\TestUser\Pictures`, `C:\Users\TestUser\Music`, `C:\Users\TestUser\Videos`}, wantErr: true, errCode: ErrCodeUserProtectedDir},
			{paths: []string{`C:\Users`}, wantErr: true, errCode: ErrCodeAncestorProtected},
			{paths: []string{`C:\Users\TestUser\Downloads\ACGPower\cache`, `C:\Users\TestUser\Desktop\my_cache`, `D:\Games\GBF\cache`, `cache\gbf\https`, `C:\Users\TestUser\Downloads_temp`, `C:\Users\TestUser\Desktop2`, `C:\Users_backup`, `C:\Users\OtherUser\cache`, `D:\Program Files\Acgpower\cache\gbf\https`, `C:\Program Files\Acgpower\cache\gbf\https`, `C:\Program Files (x86)\Acgpower\cache\gbf\https`, `D:\Program Files\GBF Accelerator Browser\data\cache\gbf\https`, `C:\ProgramData\GBF-Accelerator\cache\gbf\https`}, wantErr: false},
			{paths: []string{`D:\Users`}, wantErr: true, errCode: ErrCodeSystemDir},
		}},
		{goos: "darwin", home: "/Users/testuser", groups: []cacheDirGroup{
			{paths: []string{"/"}, wantErr: true, errCode: ErrCodeRoot},
			{paths: append([]string{"/System", "/System/Library", "/Library", "/Applications", "/Applications/ACGPower", "/Applications/ACGPower.app", "/Applications/Safari.app/Contents", "/Applications/Safari.app/Contents/MacOS", "/Applications/Utilities", "/Applications/Utilities/Terminal.app/Contents", "/private/var", "/private/tmp", "/home", "/Volumes"}, unixCommonSys...), wantErr: true, errCode: ErrCodeSystemDir},
			{paths: []string{"/Users"}, wantErr: true, errCode: ErrCodeAncestorProtected},
			{paths: []string{"/Volumes/SSD/cache", "/mnt/disk/cache", "/media/usb/cache", "/home/other/cache", "/tmp/gbf_cache", "/private/tmp/gbf_cache", "/var/folders/zz/zyxvpxvq6csfxvn_n0000000000000/T/test12345/cache", "/private/var/folders/zz/zyxvpxvq6csfxvn_n0000000000000/T/test12345/cache", "/Applications/ACGPower/cache/gbf", "/Applications/ACGPower.app/cache/gbf"}, wantErr: false},
			{paths: []string{"/Users/testuser", "/Users/testuser/Downloads", "/Users/testuser/Desktop", "/Users/testuser/Documents"}, wantErr: true, errCode: ErrCodeUserProtectedDir},
			{paths: []string{"/Users/testuser/Downloads/ACGPower/cache", "/Users/testuser/Library/Application Support/GBF-Accelerator/cache", "/Users/testuser/Downloads_other"}, wantErr: false},
		}},
		{goos: "linux", home: "/home/testuser", groups: []cacheDirGroup{
			{paths: []string{"/", "."}, wantErr: true, errCode: ErrCodeRoot},
			{paths: unixCommonSys, wantErr: true, errCode: ErrCodeSystemDir},
			{paths: []string{"/mnt/disk/cache", "/media/usb/cache", "/home/other/cache", "/tmp/gbf_cache", "/home/testuser/Downloads/ACGPower/cache", "/home/testuser/Desktop/my_cache", "/home/testuser/Downloads_temp"}, wantErr: false},
			{paths: linuxUserProtected, wantErr: true, errCode: ErrCodeUserProtectedDir},
			{paths: []string{"/home"}, wantErr: true, errCode: ErrCodeAncestorProtected},
		}},
	} {
		t.Run(tc.goos, func(t *testing.T) { runCacheDirTests(t, tc.goos, tc.home, tc.groups) })
	}
}

func TestValidateCacheDir_SymlinkAncestorFallback(t *testing.T) {
	tmpDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(tmpDir); err == nil { tmpDir = resolved }
	parent := filepath.Join(tmpDir, "existing_parent")
	_ = os.MkdirAll(parent, 0755)
	child := filepath.Join(parent, "nonexistent", "sub", "cache")
	if resolved := resolveSymlinksWithAncestors(child); !strings.HasPrefix(resolved, parent) || ValidateCacheDir(child) != nil {
		t.Errorf("symlink ancestor fallback failed for %s (resolved=%s)", child, resolved)
	}
}

func TestIsSystemJunk(t *testing.T) {
	for name, want := range map[string]bool{
		".DS_Store": true, "._foo.png": true, "._bar.js": true, ".Spotlight-V100": true, ".spotlight-v100": true,
		".fseventsd": true, ".Trashes": true, "Thumbs.db": true, "thumbs.db": true, "desktop.ini": true,
		"DESKTOP.INI": true, "$RECYCLE.BIN": true, "$recycle.bin": true, "System Volume Information": true,
		"system volume information": true, "doc.txt": false, "notes.pdf": false, "btn.png": false,
		"app.js": false, "style.css": false, "data.csv": false, "Thumbs.db.bak": false,
	} {
		if IsSystemJunk(name) != want {
			t.Errorf("IsSystemJunk(%q) = %v, want %v", name, !want, want)
		}
	}
}

func TestIsDirClean(t *testing.T) {
	tmpDir := t.TempDir()
	if clean, err := IsDirClean(tmpDir); err != nil || !clean { t.Errorf("expected empty dir clean, got %v", err) }
	for _, name := range []string{".DS_Store", "Thumbs.db", "desktop.ini"} { _ = os.WriteFile(filepath.Join(tmpDir, name), []byte("junk"), 0644) }
	if clean, err := IsDirClean(tmpDir); err != nil || !clean { t.Errorf("expected dir with junk to be clean, got clean=%v, err=%v", clean, err) }
	_ = os.WriteFile(filepath.Join(tmpDir, "user_document.txt"), []byte("hello"), 0644)
	if clean, err := IsDirClean(tmpDir); err != nil || clean { t.Errorf("expected dir with user file NOT to be clean, got clean=%v, err=%v", clean, err) }
}

func TestCheckCacheDirWritable(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. Existing writable directory passes and leaves no probe artifacts
	existing := filepath.Join(tmpDir, "existing")
	if err := os.MkdirAll(existing, 0755); err != nil {
		t.Fatalf("mkdir existing: %v", err)
	}
	if err := CheckCacheDirWritable(existing); err != nil {
		t.Fatalf("expected existing writable dir to pass, got: %v", err)
	}
	if entries, err := os.ReadDir(existing); err != nil || len(entries) != 0 {
		t.Fatalf("expected no leftover probe files in %s, got entries=%v err=%v", existing, entries, err)
	}

	// 2. Non-existent nested directory under writable parent passes without creating target
	nested := filepath.Join(tmpDir, "Acgpower", "cache", "gbf", "https")
	if err := CheckCacheDirWritable(nested); err != nil {
		t.Fatalf("expected non-existent nested dir under writable parent to pass, got: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "Acgpower")); !os.IsNotExist(err) {
		t.Fatalf("CheckCacheDirWritable should not prematurely create %s", nested)
	}

	// 3. Regular file blocking path or ancestor fails with ErrCodeNotWritable
	blocker := filepath.Join(tmpDir, "blocker")
	if err := os.WriteFile(blocker, []byte("file"), 0644); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	for _, blocked := range []string{blocker, filepath.Join(blocker, "cache", "gbf", "https")} {
		err := CheckCacheDirWritable(blocked)
		vErr, ok := err.(*CacheDirValidationError)
		if !ok || vErr.Code != ErrCodeNotWritable {
			t.Errorf("CheckCacheDirWritable(%q): want %s, got %v", blocked, ErrCodeNotWritable, err)
		}
	}

	// 4. Read-only parent directory on POSIX fails with ErrCodeNotWritable (unless root)
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		roDir := filepath.Join(tmpDir, "readonly_parent")
		if err := os.MkdirAll(roDir, 0555); err != nil {
			t.Fatalf("mkdir roDir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0755) })
		err := CheckCacheDirWritable(filepath.Join(roDir, "cache", "gbf", "https"))
		vErr, ok := err.(*CacheDirValidationError)
		if !ok || vErr.Code != ErrCodeNotWritable {
			t.Errorf("CheckCacheDirWritable under read-only dir: want %s, got %v", ErrCodeNotWritable, err)
		}
	}
}

