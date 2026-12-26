//go:build windows
// +build windows

package cert

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

const (
	certStoreProvSystemW        = uintptr(10)
	certEncodingX509AndPKCS7    = 0x00010001
	certStoreOpenExistingFlag   = 0x00004000
	certStoreReadOnlyFlag       = 0x00008000
	certSystemStoreCurrentUser  = 0x00010000
	certSystemStoreLocalMachine = 0x00020000
	certFindSHA1Hash            = 0x00010000
	certFindSubjectStrW         = 0x00080007
)

var (
	crypt32DLL                    = syscall.NewLazyDLL("crypt32.dll")
	procCertOpenStore             = crypt32DLL.NewProc("CertOpenStore")
	procCertFindCertificateInStore = crypt32DLL.NewProc("CertFindCertificateInStore")
	procCertFreeCertificateContext = crypt32DLL.NewProc("CertFreeCertificateContext")
	procCertCloseStore            = crypt32DLL.NewProc("CertCloseStore")
)

type cryptHashBlob struct {
	Size uint32
	Data *byte
}

func decodeSHA1Hex(raw string) (string, []byte, bool) {
	clean := strings.ToUpper(strings.TrimSpace(raw))
	if len(clean) != 40 {
		return "", nil, false
	}
	hashBytes, err := hex.DecodeString(clean)
	if err != nil || len(hashBytes) != 20 {
		return "", nil, false
	}
	return clean, hashBytes, true
}

func regRootCertExists(root syscall.Handle, cleanSHA1 string) bool {
	if _, _, ok := decodeSHA1Hex(cleanSHA1); !ok {
		return false
	}
	subkey, err := syscall.UTF16PtrFromString(`Software\Microsoft\SystemCertificates\Root\Certificates\` + cleanSHA1)
	if err != nil {
		return false
	}
	var h syscall.Handle
	if err := syscall.RegOpenKeyEx(root, subkey, 0, syscall.KEY_READ, &h); err != nil {
		return false
	}
	_ = syscall.RegCloseKey(h)
	return true
}

func openReadOnlyRootStore(systemStoreFlag uint32) uintptr {
	storeName, err := syscall.UTF16PtrFromString("ROOT")
	if err != nil {
		return 0
	}
	store, _, _ := procCertOpenStore.Call(
		certStoreProvSystemW,
		0,
		0,
		uintptr(systemStoreFlag|certStoreOpenExistingFlag|certStoreReadOnlyFlag),
		uintptr(unsafe.Pointer(storeName)),
	)
	runtime.KeepAlive(storeName)
	return store
}

func storeContainsCert(systemStoreFlag uint32, findType uint32, findPara unsafe.Pointer) bool {
	store := openReadOnlyRootStore(systemStoreFlag)
	if store == 0 {
		return false
	}
	defer procCertCloseStore.Call(store, 0)

	ctx, _, _ := procCertFindCertificateInStore.Call(
		store,
		certEncodingX509AndPKCS7,
		0,
		uintptr(findType),
		uintptr(findPara),
		0,
	)
	if ctx == 0 {
		return false
	}
	procCertFreeCertificateContext.Call(ctx)
	return true
}

func storeContainsCertBySHA1(systemStoreFlag uint32, rawSHA1 string) bool {
	_, hashBytes, ok := decodeSHA1Hex(rawSHA1)
	if !ok {
		return false
	}
	blob := cryptHashBlob{
		Size: uint32(len(hashBytes)),
		Data: &hashBytes[0],
	}
	found := storeContainsCert(systemStoreFlag, certFindSHA1Hash, unsafe.Pointer(&blob))
	runtime.KeepAlive(hashBytes)
	runtime.KeepAlive(&blob)
	return found
}

func storeContainsCertBySubject(systemStoreFlag uint32, subjectSubstr string) bool {
	trimmed := strings.TrimSpace(subjectSubstr)
	if trimmed == "" {
		return false
	}
	substrPtr, err := syscall.UTF16PtrFromString(trimmed)
	if err != nil {
		return false
	}
	found := storeContainsCert(systemStoreFlag, certFindSubjectStrW, unsafe.Pointer(substrPtr))
	runtime.KeepAlive(substrPtr)
	return found
}

func inspectCAInstall(sha1 string, _ string) (bool, string) {
	store := detectCAStore(sha1)
	return store != "", store
}

func isCAInstalled(sha1 string, caPath string) bool {
	installed, _ := inspectCAInstall(sha1, caPath)
	return installed
}

// detectCAStore reports which Root store hive contains the given SHA-1
// thumbprint: "HKCU" (current user) or "HKLM" (local machine). Returns ""
// when the thumbprint is not found in either store.
//
// Uses native Win32 Registry and CryptoAPI calls in-process instead of
// spawning external reg.exe / certutil.exe subprocesses.
func detectCAStore(sha1 string) string {
	cleanSHA1, _, ok := decodeSHA1Hex(sha1)
	if !ok {
		return ""
	}

	// 1. Registry fast path: HKCU first, then HKLM
	if regRootCertExists(syscall.HKEY_CURRENT_USER, cleanSHA1) {
		return "HKCU"
	}
	if regRootCertExists(syscall.HKEY_LOCAL_MACHINE, cleanSHA1) {
		return "HKLM"
	}

	// 2. CryptoAPI fallback (covers Group Policy / Enterprise / virtualized Root stores).
	// Check LOCAL_MACHINE before CURRENT_USER because the Current User logical Root
	// store merges Local Machine certificates as well.
	if storeContainsCertBySHA1(certSystemStoreLocalMachine, cleanSHA1) {
		return "HKLM"
	}
	if storeContainsCertBySHA1(certSystemStoreCurrentUser, cleanSHA1) {
		return "HKCU"
	}
	return ""
}

func installCA(caPath string) error {
	cmd := exec.Command("certutil", "-addstore", "-user", "Root", caPath)
	// NOTE: do NOT set SysProcAttr.HideWindow here. certutil must be allowed
	// to show the native Windows certificate security confirmation dialog so
	// the user can explicitly approve installing the Root CA (v1.6 parity).
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("certutil addstore failed: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func uninstallCA(sha1 string) error {
	cleanSHA1 := strings.ToUpper(strings.TrimSpace(sha1))
	if cleanSHA1 == "" {
		return fmt.Errorf("empty sha1 thumbprint")
	}

	// 1. Remove through the certificate store API first (certutil -delstore).
	//    The native Windows confirmation dialog must stay visible here (no
	//    SysProcAttr.HideWindow), matching v1.6 behavior. Deleting only via a
	//    raw registry write instead makes CryptoAPI treat the next addstore of
	//    the same certificate as a silent re-add, which suppresses the Root CA
	//    security warning on the following install.
	cmd := exec.Command("certutil", "-f", "-user", "-delstore", "Root", cleanSHA1)
	cmd.Stdin = bytes.NewReader([]byte("y\r\n"))
	delErr := cmd.Run()

	// 2. Registry cleanup as secondary fallback (HKCU / HKLM). Only runs after
	//    a successful store-level deletion, so a dialog dismissed by the user
	//    never leaves the store bypassed in a half-removed state.
	if delErr == nil {
		for _, hive := range []string{"HKCU", "HKLM"} {
			regPath := fmt.Sprintf(`%s\Software\Microsoft\SystemCertificates\Root\Certificates\%s`, hive, cleanSHA1)
			delCmd := exec.Command("reg", "delete", regPath, "/f")
			delCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
			_ = delCmd.Run()
		}
	}

	if delErr != nil {
		return fmt.Errorf("certutil delstore failed: %w", delErr)
	}
	return nil
}

func checkLegacyLeakedCAInstalled() bool {
	if regRootCertExists(syscall.HKEY_CURRENT_USER, LegacyLeakedCASHA1) {
		return true
	}
	if regRootCertExists(syscall.HKEY_LOCAL_MACHINE, LegacyLeakedCASHA1) {
		return true
	}
	// Current User logical Root store includes both user and machine Root stores.
	if storeContainsCertBySHA1(certSystemStoreCurrentUser, LegacyLeakedCASHA1) {
		return true
	}
	return storeContainsCertBySubject(certSystemStoreCurrentUser, "GBF Speed CA")
}

func cleanLegacyLeakedCA() error {
	_ = uninstallCA(LegacyLeakedCASHA1)

	// Also delete by name "GBF Speed CA"
	cmd := exec.Command("certutil", "-f", "-user", "-delstore", "Root", "GBF Speed CA")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Stdin = bytes.NewReader([]byte("y\r\n"))
	_ = cmd.Run()

	return nil
}
