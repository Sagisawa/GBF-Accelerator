//go:build windows

package cert

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const (
	sddlRevision1                    = 1
	seFileObject                     = 1
	daclSecurityInformation          = 0x00000004
	protectedDACLSecurityInformation = 0x80000000
	filePersistentACLs               = 0x00000008
	reparseTagNameSurrogateMask      = 0x20000000

	errWinInvalidFunction syscall.Errno = 1
	errWinNotSupported    syscall.Errno = 50
)

var (
	advapi32DLL = syscall.NewLazyDLL("advapi32.dll")
	kernel32DLL = syscall.NewLazyDLL("kernel32.dll")

	procConvertStringSDToSDW = advapi32DLL.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
	procConvertSDToStringSDW = advapi32DLL.NewProc("ConvertSecurityDescriptorToStringSecurityDescriptorW")
	procGetSDDacl            = advapi32DLL.NewProc("GetSecurityDescriptorDacl")
	procGetNamedSecurityInfo = advapi32DLL.NewProc("GetNamedSecurityInfoW")
	procSetNamedSecurityInfo = advapi32DLL.NewProc("SetNamedSecurityInfoW")

	procGetVolumePathNameW   = kernel32DLL.NewProc("GetVolumePathNameW")
	procGetVolumeInformation = kernel32DLL.NewProc("GetVolumeInformationW")

	currentUserSIDOnce sync.Once
	currentUserSIDVal  string
	currentUserSIDErr  error
)

func getCurrentUserSIDString() (string, error) {
	currentUserSIDOnce.Do(func() {
		tok, err := syscall.OpenCurrentProcessToken()
		if err != nil {
			currentUserSIDErr = fmt.Errorf("open current process token: %w", err)
			return
		}
		defer tok.Close()

		tu, err := tok.GetTokenUser()
		if err != nil {
			currentUserSIDErr = fmt.Errorf("query token user: %w", err)
			return
		}
		sid, err := tu.User.Sid.String()
		if err != nil {
			currentUserSIDErr = fmt.Errorf("format user SID: %w", err)
			return
		}
		currentUserSIDVal = sid
	})
	return currentUserSIDVal, currentUserSIDErr
}

func buildProtectedSDDL(userSID string, inheritable bool) string {
	flags := ""
	if inheritable {
		flags = "OICI"
	}
	principals := make([]string, 0, 3)
	addPrincipal := func(p string) {
		for _, existing := range principals {
			if strings.EqualFold(existing, p) {
				return
			}
		}
		principals = append(principals, p)
	}
	switch strings.ToUpper(strings.TrimSpace(userSID)) {
	case "S-1-5-18":
		addPrincipal("SY")
	case "S-1-5-32-544":
		addPrincipal("BA")
	default:
		addPrincipal(userSID)
	}
	addPrincipal("SY")
	addPrincipal("BA")

	var b strings.Builder
	b.WriteString("D:P")
	for _, p := range principals {
		b.WriteString("(A;")
		b.WriteString(flags)
		b.WriteString(";FA;;;")
		b.WriteString(p)
		b.WriteByte(')')
	}
	return b.String()
}

// isNameSurrogateReparseTag implements Microsoft's IsReparseTagNameSurrogate macro.
// It matches path-redirecting links (symlinks 0xA000000C, directory junctions / mount
// points 0xA0000003, etc.) while allowing non-redirecting filter tags such as OneDrive
// Cloud Files (0x9000xxxx) and CompactOS WOF compression (0x80000017).
func isNameSurrogateReparseTag(tag uint32) bool {
	return (tag & reparseTagNameSurrogateMask) != 0
}

func rejectReparsePoint(path, label string) error {
	pathPtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("encode %s path: %w", label, err)
	}
	attrs, err := syscall.GetFileAttributes(pathPtr)
	if err != nil {
		return fmt.Errorf("stat %s attributes: %w", label, err)
	}
	if attrs&syscall.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
		return nil
	}

	// Query the exact reparse tag so OneDrive Files On-Demand and CompactOS
	// filter tags are not misclassified as symlinks or directory junctions.
	queryPath := strings.TrimRight(path, `\/`)
	if queryPath == "" {
		queryPath = path
	}
	queryPtr, err := syscall.UTF16PtrFromString(queryPath)
	if err != nil {
		return fmt.Errorf("encode %s path for reparse tag query: %w", label, err)
	}
	var fd syscall.Win32finddata
	h, err := syscall.FindFirstFile(queryPtr, &fd)
	if err != nil {
		return fmt.Errorf("query %s reparse tag: %w", label, err)
	}
	_ = syscall.FindClose(h)

	if isNameSurrogateReparseTag(fd.Reserved0) {
		return fmt.Errorf("%s must not be a reparse point (tag 0x%08x)", label, fd.Reserved0)
	}
	return nil
}

func volumeSupportsPersistentACLs(absPath string) bool {
	pathPtr, err := syscall.UTF16PtrFromString(absPath)
	if err != nil {
		return true
	}
	volBuf := make([]uint16, len(absPath)+16)
	if len(volBuf) < syscall.MAX_PATH+1 {
		volBuf = make([]uint16, syscall.MAX_PATH+1)
	}
	r1, _, _ := procGetVolumePathNameW.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		uintptr(unsafe.Pointer(&volBuf[0])),
		uintptr(len(volBuf)),
	)
	if r1 == 0 {
		return true
	}
	var fsFlags uint32
	r2, _, _ := procGetVolumeInformation.Call(
		uintptr(unsafe.Pointer(&volBuf[0])),
		0, 0, 0, 0,
		uintptr(unsafe.Pointer(&fsFlags)),
		0, 0,
	)
	if r2 == 0 {
		return true
	}
	return (fsFlags & filePersistentACLs) != 0
}

func isUnsupportedACLError(err error) bool {
	return errors.Is(err, errWinNotSupported) || errors.Is(err, errWinInvalidFunction)
}

func readObjectDACLSDDL(pathPtr *uint16) (string, error) {
	var sd uintptr
	r1, _, _ := procGetNamedSecurityInfo.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		seFileObject,
		daclSecurityInformation,
		0, 0, 0, 0,
		uintptr(unsafe.Pointer(&sd)),
	)
	if r1 != 0 {
		return "", syscall.Errno(r1)
	}
	if sd == 0 {
		return "", nil
	}
	defer syscall.LocalFree(syscall.Handle(sd))

	var sddlPtr *uint16
	var sddlLen uint32
	r2, _, callErr := procConvertSDToStringSDW.Call(
		sd,
		sddlRevision1,
		daclSecurityInformation,
		uintptr(unsafe.Pointer(&sddlPtr)),
		uintptr(unsafe.Pointer(&sddlLen)),
	)
	if r2 == 0 {
		return "", callErr
	}
	if sddlPtr == nil || sddlLen == 0 {
		return "", nil
	}
	defer syscall.LocalFree(syscall.Handle(unsafe.Pointer(sddlPtr)))
	return syscall.UTF16ToString(unsafe.Slice(sddlPtr, int(sddlLen))), nil
}

func sddlMatchesProtectedDACL(currentSDDL, targetSDDL string) bool {
	cur := strings.ToUpper(strings.TrimSpace(currentSDDL))
	want := strings.ToUpper(strings.TrimSpace(targetSDDL))
	if !strings.HasPrefix(cur, "D:") || !strings.HasPrefix(want, "D:") {
		return false
	}
	curIdx := strings.IndexByte(cur, '(')
	wantIdx := strings.IndexByte(want, '(')
	if curIdx < 2 || wantIdx < 2 {
		return false
	}
	curFlags := cur[2:curIdx]
	if !strings.ContainsRune(curFlags, 'P') {
		return false
	}
	return cur[curIdx:] == want[wantIdx:]
}

func applyProtectedDACL(absPath, targetSDDL string) error {
	pathPtr, err := syscall.UTF16PtrFromString(absPath)
	if err != nil {
		return err
	}

	// Fast path: skip disk ACL write when the object already carries the exact protected DACL.
	if currentSDDL, err := readObjectDACLSDDL(pathPtr); err == nil && sddlMatchesProtectedDACL(currentSDDL, targetSDDL) {
		return nil
	}

	sddlPtr, err := syscall.UTF16PtrFromString(targetSDDL)
	if err != nil {
		return err
	}
	var sd uintptr
	r1, _, callErr := procConvertStringSDToSDW.Call(
		uintptr(unsafe.Pointer(sddlPtr)),
		sddlRevision1,
		uintptr(unsafe.Pointer(&sd)),
		0,
	)
	if r1 == 0 {
		return fmt.Errorf("parse SDDL: %w", callErr)
	}
	defer syscall.LocalFree(syscall.Handle(sd))

	var daclPresent int32
	var dacl uintptr
	var daclDefaulted int32
	r2, _, callErr := procGetSDDacl.Call(
		sd,
		uintptr(unsafe.Pointer(&daclPresent)),
		uintptr(unsafe.Pointer(&dacl)),
		uintptr(unsafe.Pointer(&daclDefaulted)),
	)
	if r2 == 0 || daclPresent == 0 {
		return fmt.Errorf("extract DACL from security descriptor: %w", callErr)
	}

	r3, _, _ := procSetNamedSecurityInfo.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		seFileObject,
		daclSecurityInformation|protectedDACLSecurityInformation,
		0, 0,
		dacl,
		0,
	)
	if r3 != 0 {
		errno := syscall.Errno(r3)
		if isUnsupportedACLError(errno) {
			return nil
		}
		return errno
	}
	return nil
}

// protectPrivateKeyDirectory restricts the certificate directory and any existing
// ca.key on Windows NTFS volumes to the current user, SYSTEM, and local Administrators
// using native Win32 security APIs (no PowerShell subprocess overhead).
// Volumes without persistent ACL support (e.g. FAT32/exFAT portable drives) are
// skipped gracefully after verifying no reparse point is present.
func protectPrivateKeyDirectory(dir string) error {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := rejectReparsePoint(absDir, "certificate directory"); err != nil {
		return fmt.Errorf("protect CA private key permissions: %w", err)
	}

	keyPath := filepath.Join(absDir, "ca.key")
	keyExists := false
	if _, statErr := os.Lstat(keyPath); statErr == nil {
		keyExists = true
		if err := rejectReparsePoint(keyPath, "private key"); err != nil {
			return fmt.Errorf("protect CA private key permissions: %w", err)
		}
	}

	if !volumeSupportsPersistentACLs(absDir) {
		return nil
	}

	userSID, err := getCurrentUserSIDString()
	if err != nil {
		return fmt.Errorf("protect CA private key permissions: %w", err)
	}

	if err := applyProtectedDACL(absDir, buildProtectedSDDL(userSID, true)); err != nil {
		return fmt.Errorf("protect CA certificate directory permissions: %w", err)
	}
	if keyExists {
		if err := applyProtectedDACL(keyPath, buildProtectedSDDL(userSID, false)); err != nil {
			return fmt.Errorf("protect CA private key permissions: %w", err)
		}
	}
	return nil
}

// protectPrivateKeyFile applies a protected non-inheriting DACL directly to ca.key.
func protectPrivateKeyFile(keyPath string) error {
	absKey, err := filepath.Abs(keyPath)
	if err != nil {
		return err
	}
	if err := rejectReparsePoint(absKey, "private key"); err != nil {
		return fmt.Errorf("protect CA private key permissions: %w", err)
	}
	if !volumeSupportsPersistentACLs(filepath.Dir(absKey)) {
		return nil
	}
	userSID, err := getCurrentUserSIDString()
	if err != nil {
		return fmt.Errorf("protect CA private key permissions: %w", err)
	}
	if err := applyProtectedDACL(absKey, buildProtectedSDDL(userSID, false)); err != nil {
		return fmt.Errorf("protect CA private key permissions: %w", err)
	}
	return nil
}
