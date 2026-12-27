//go:build windows

package desktop

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	bifReturnOnlyFSDirs = 0x0001
	bifNewDialogStyle   = 0x0040
	bifEditBox          = 0x0010
)

type browseInfo struct {
	hwndOwner      uintptr
	pidlRoot       uintptr
	pszDisplayName *uint16
	lpszTitle      *uint16
	ulFlags        uint32
	lpfn           uintptr
	lParam         uintptr
	iImage         int32
}

var (
	shell32              = syscall.NewLazyDLL("shell32.dll")
	shBrowseForFolderW   = shell32.NewProc("SHBrowseForFolderW")
	shGetPathFromIDListW = shell32.NewProc("SHGetPathFromIDListW")
	coTaskMemFree        = syscall.NewLazyDLL("ole32.dll").NewProc("CoTaskMemFree")

	user32                       = syscall.NewLazyDLL("user32.dll")
	getForegroundWindow          = user32.NewProc("GetForegroundWindow")
	getWindowThreadPID           = user32.NewProc("GetWindowThreadProcessId")
	kernel32                     = syscall.NewLazyDLL("kernel32.dll")
	getCurrentThreadID           = kernel32.NewProc("GetCurrentThreadId")
	attachThreadInput            = user32.NewProc("AttachThreadInput")
	setForegroundWindow          = user32.NewProc("SetForegroundWindow")
	showWindow                   = user32.NewProc("ShowWindow")
	bringWindowToTop             = user32.NewProc("BringWindowToTop")
	enumWindows                  = user32.NewProc("EnumWindows")
	getClassNameW                = user32.NewProc("GetClassNameW")
	setWindowPos                 = user32.NewProc("SetWindowPos")
	getWindowRect                = user32.NewProc("GetWindowRect")
	isWindowVisible              = user32.NewProc("IsWindowVisible")
	getDpiForWindow              = user32.NewProc("GetDpiForWindow")
	setThreadDpiAwarenessContext = user32.NewProc("SetThreadDpiAwarenessContext")
	monitorFromWindow            = user32.NewProc("MonitorFromWindow")
	getMonitorInfoW              = user32.NewProc("GetMonitorInfoW")
)

const (
	swShowNormal                         = 1
	swMaximize                           = 3
	swRestore                            = 9
	swpNoZOrder                          = 0x0004
	swpNoActivate                        = 0x0010
	dpiAwarenessContextPerMonitorAwareV2 = ^uintptr(3) // -4 in two's complement
	monitorDefaultToNearest              = 2
)

type rect struct {
	left, top, right, bottom int32
}

type monitorInfo struct {
	cbSize    uint32
	rcMonitor rect
	rcWork    rect
	dwFlags   uint32
}

var (
	enumExplorerOnce    sync.Once
	enumExplorerCB      uintptr
	enumExplorerMu      sync.Mutex
	enumExplorerCurrent map[uintptr]struct{}

	findAppWinOnce sync.Once
	findAppWinCB   uintptr
	findAppWinMu   sync.Mutex
	findAppWinTree *consoleSearch
)

func enumExplorerWindowsProc(hwnd uintptr, _ uintptr) uintptr {
	if enumExplorerCurrent == nil {
		return 1
	}
	var classBuf [64]uint16
	ret, _, _ := getClassNameW.Call(
		hwnd,
		uintptr(unsafe.Pointer(&classBuf[0])),
		uintptr(len(classBuf)),
	)
	if ret == 0 {
		return 1
	}
	className := syscall.UTF16ToString(classBuf[:ret])
	if className == "CabinetWClass" || className == "ExploreWClass" {
		enumExplorerCurrent[hwnd] = struct{}{}
	}
	return 1
}

func enumExplorerWindows() map[uintptr]struct{} {
	enumExplorerOnce.Do(func() {
		enumExplorerCB = syscall.NewCallback(enumExplorerWindowsProc)
	})

	windows := make(map[uintptr]struct{})
	enumExplorerMu.Lock()
	enumExplorerCurrent = windows
	defer func() {
		enumExplorerCurrent = nil
		enumExplorerMu.Unlock()
	}()

	_, _, _ = enumWindows.Call(enumExplorerCB, 0)
	return windows
}

func activateExplorerWindow(hwnd uintptr) bool {
	if hwnd == 0 {
		return false
	}

	foreground, _, _ := getForegroundWindow.Call()
	foregroundThread, _, _ := getWindowThreadPID.Call(foreground, 0)
	targetThread, _, _ := getWindowThreadPID.Call(hwnd, 0)
	currentThread, _, _ := getCurrentThreadID.Call()

	// Windows intentionally restricts background processes from stealing focus.
	// Link the caller's input queue to the foreground and target threads for
	// the duration of activation, then detach immediately.
	attachedForeground := false
	attachedTarget := false
	if foregroundThread != 0 && currentThread != 0 && foregroundThread != currentThread {
		ret, _, _ := attachThreadInput.Call(currentThread, foregroundThread, 1)
		attachedForeground = ret != 0
	}
	if targetThread != 0 && currentThread != 0 && targetThread != currentThread {
		ret, _, _ := attachThreadInput.Call(currentThread, targetThread, 1)
		attachedTarget = ret != 0
	}

	if attachedTarget {
		defer attachThreadInput.Call(currentThread, targetThread, 0)
	}
	if attachedForeground {
		defer attachThreadInput.Call(currentThread, foregroundThread, 0)
	}

	showWindow.Call(hwnd, swShowNormal)
	bringWindowToTop.Call(hwnd)
	ret, _, _ := setForegroundWindow.Call(hwnd)
	return ret != 0
}

func buildExplorerCmdLine(flag, targetPath string) string {
	clean := filepath.Clean(strings.TrimSpace(targetPath))
	clean = strings.ReplaceAll(clean, `"`, "")
	return fmt.Sprintf(`explorer.exe %s,"%s"`, flag, clean)
}

func newExplorerCommand(flag, targetPath string) *exec.Cmd {
	cmd := exec.Command("explorer.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: buildExplorerCmdLine(flag, targetPath),
	}
	return cmd
}

func openFolderNative(path string) error {
	before := enumExplorerWindows()

	cmd := newExplorerCommand("/n", path)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_ = cmd.Wait()
	}()

	// Explorer commonly delegates the command to the existing shell process,
	// so the spawned PID is not the window we need to activate. Find the new
	// Explorer top-level window instead.
	deadline := time.Now().Add(2 * time.Second)
	for {
		after := enumExplorerWindows()
		for hwnd := range after {
			if _, existed := before[hwnd]; existed {
				continue
			}
			if activateExplorerWindow(hwnd) {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return nil
		}
		time.Sleep(40 * time.Millisecond)
	}
}

func showInFolderNative(path string) error {
	fi, err := os.Stat(path)
	if err == nil && !fi.IsDir() {
		before := enumExplorerWindows()
		cmd := newExplorerCommand("/select", path)
		if startErr := cmd.Start(); startErr != nil {
			return startErr
		}
		go func() {
			_ = cmd.Wait()
		}()
		deadline := time.Now().Add(2 * time.Second)
		for {
			after := enumExplorerWindows()
			for hwnd := range after {
				if _, existed := before[hwnd]; existed {
					continue
				}
				if activateExplorerWindow(hwnd) {
					return nil
				}
			}
			if time.Now().After(deadline) {
				return nil
			}
			time.Sleep(40 * time.Millisecond)
		}
	}
	targetDir := path
	if err == nil && !fi.IsDir() {
		targetDir = filepath.Dir(path)
	} else if err != nil {
		targetDir = filepath.Dir(path)
	}
	return openFolderNative(targetDir)
}

// prepareAppURL appends standalone=1 to the query string if not already present.
func prepareAppURL(url string) string {
	appURL := url
	if !strings.Contains(appURL, "standalone=1") {
		if strings.Contains(appURL, "?") {
			appURL += "&standalone=1"
		} else {
			appURL += "?standalone=1"
		}
	}
	return appURL
}

// appModeUserDataDir returns a dedicated, stable user data directory for standalone App mode.
// This isolates the console from the user's daily Edge/Chrome browsing session, preventing
// ProcessSingleton from discarding window sizing command-line switches, and allows Chromium
// to naturally persist window placement in its profile.
func appModeUserDataDir() (string, error) {
	localAppData := os.Getenv("LocalAppData")
	if localAppData == "" {
		localAppData = os.TempDir()
	}
	dir := filepath.Join(localAppData, "GBF-Accelerator", "AppProfile")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	// Touch Chromium's "First Run" sentinel file to permanently suppress first-run wizards.
	sentinel := filepath.Join(dir, "First Run")
	if _, err := os.Stat(sentinel); errors.Is(err, os.ErrNotExist) {
		_ = os.WriteFile(sentinel, []byte{}, 0644)
	}
	return dir, nil
}

// buildAppWindowArgs builds the Chromium App-mode command-line arguments.
// Maximized and explicit window size are mutually exclusive so the saved state is deterministic.
func buildAppWindowArgs(appURL, userDataDir string, width, height int, maximized bool) []string {
	args := []string{
		fmt.Sprintf("--app=%s", appURL),
		fmt.Sprintf("--user-data-dir=%s", userDataDir),
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-sync",
		"--disable-background-mode",
		"--disable-features=msFirstRunExperience,msEdgeWelcomeExperience,msSignInPrompt",
	}
	if maximized {
		return append(args, "--start-maximized")
	}
	if width < 400 {
		width = 880
	}
	if height < 400 {
		height = 640
	}
	return append(args, fmt.Sprintf("--window-size=%d,%d", width, height))
}

type processLink struct{ pid, parent uint32 }

// findProcessTreePIDs returns all process IDs belonging to the process tree rooted at rootPID.
// Chromium uses a multi-process architecture where the main browser window might be created
// by a child process of the launcher.
func findProcessTreePIDs(rootPID uint32) map[uint32]struct{} {
	tree := map[uint32]struct{}{rootPID: {}}
	if rootPID == 0 {
		return tree
	}
	snapshot, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return tree
	}
	defer syscall.CloseHandle(snapshot)

	var entry syscall.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := syscall.Process32First(snapshot, &entry); err != nil {
		return tree
	}
	var links []processLink
	for {
		links = append(links, processLink{entry.ProcessID, entry.ParentProcessID})
		if err := syscall.Process32Next(snapshot, &entry); err != nil {
			break
		}
	}
	expandProcessTree(tree, links)
	return tree
}

// Toolhelp does not guarantee that a parent precedes its children.
func expandProcessTree(tree map[uint32]struct{}, links []processLink) {
	for {
		n := len(tree)
		for _, link := range links {
			if _, ok := tree[link.parent]; ok {
				tree[link.pid] = struct{}{}
			}
		}
		if len(tree) == n {
			return
		}
	}
}

type consoleSearch struct {
	tree    map[uint32]struct{}
	before  []uintptr
	windows []uintptr
}

func (s *consoleSearch) consider(hwnd uintptr, pid uint32, match func(uintptr, uint32) bool) {
	if _, ok := s.tree[pid]; ok && !slices.Contains(s.before, hwnd) && match(hwnd, pid) {
		s.windows = append(s.windows, hwnd)
	}
}

func findAppWindowInTreeProc(hwnd uintptr, _ uintptr) uintptr {
	findAppWinTree.consider(hwnd, windowPID(hwnd), isConsoleWindow)
	return 1
}

// Filter by title during enumeration. A larger log or DevTools window
// must not hide the actual console. Reuse one callback for all snapshots.
func enumerateConsoles(tree map[uint32]struct{}, before []uintptr) []uintptr {
	findAppWinOnce.Do(func() { findAppWinCB = syscall.NewCallback(findAppWindowInTreeProc) })
	search := &consoleSearch{tree: tree, before: before}
	findAppWinMu.Lock()
	findAppWinTree = search
	defer func() { findAppWinTree = nil; findAppWinMu.Unlock() }()
	enumWindows.Call(findAppWinCB, 0)
	return search.windows
}

func findAppWindowInTree(tree map[uint32]struct{}, before ...uintptr) uintptr {
	if windows := enumerateConsoles(tree, before); len(windows) > 0 {
		return windows[0]
	}
	return 0
}

// applyWindowGeometry applies the persisted size or maximized state to the window HWND
// using the effective Per-Monitor V2 DPI scaling.
func applyWindowGeometry(hwnd uintptr, width, height int, maximized bool) bool {
	if hwnd == 0 {
		return false
	}

	if maximized {
		showWindow.Call(hwnd, swMaximize)
		return true
	}

	if width < 400 {
		width = 880
	}
	if height < 400 {
		height = 640
	}

	var r rect
	ret, _, _ := getWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
	if ret == 0 {
		return false
	}

	// Chromium outerWidth/outerHeight are CSS pixels. Convert to physical pixels via effective DPI.
	dpi := uint32(96)
	if getDpiForWindow.Find() == nil {
		if v, _, _ := getDpiForWindow.Call(hwnd); v >= 48 && v <= 768 {
			dpi = uint32(v)
		}
	}
	expectedW := int32((width*int(dpi) + 48) / 96)
	expectedH := int32((height*int(dpi) + 48) / 96)

	// Calculate centered coordinates within the active monitor's working area (excluding taskbar).
	targetX := r.left
	targetY := r.top
	if monitorFromWindow.Find() == nil && getMonitorInfoW.Find() == nil {
		hMon, _, _ := monitorFromWindow.Call(hwnd, monitorDefaultToNearest)
		if hMon != 0 {
			var mi monitorInfo
			mi.cbSize = uint32(unsafe.Sizeof(mi))
			if ret, _, _ := getMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi))); ret != 0 {
				workW := mi.rcWork.right - mi.rcWork.left
				workH := mi.rcWork.bottom - mi.rcWork.top
				if workW > expectedW {
					targetX = mi.rcWork.left + (workW-expectedW)/2
				} else {
					targetX = mi.rcWork.left
				}
				if workH > expectedH {
					targetY = mi.rcWork.top + (workH-expectedH)/2
				} else {
					targetY = mi.rcWork.top
				}
			}
		}
	}

	showWindow.Call(hwnd, swRestore)
	_, _, _ = setWindowPos.Call(
		hwnd,
		0,
		uintptr(targetX),
		uintptr(targetY),
		uintptr(expectedW),
		uintptr(expectedH),
		uintptr(swpNoZOrder),
	)
	bringWindowToTop.Call(hwnd)
	setForegroundWindow.Call(hwnd)

	// Short verification loop: verify HWND bounds via GetWindowRect
	for i := 0; i < 8; i++ {
		time.Sleep(50 * time.Millisecond)
		var cur rect
		if v, _, _ := getWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&cur))); v == 0 {
			break
		}
		curW := cur.right - cur.left
		curH := cur.bottom - cur.top
		if absInt32(curW-expectedW) <= 4 && absInt32(curH-expectedH) <= 4 {
			return true
		}
		// Re-apply if Chromium layout reset the bounds
		_, _, _ = setWindowPos.Call(
			hwnd,
			0,
			uintptr(targetX),
			uintptr(targetY),
			uintptr(expectedW),
			uintptr(expectedH),
			uintptr(swpNoZOrder),
		)
	}
	return true
}

func (w *consoleWindowState) restoreAppWindowGeometry(pid uint32, profile string, before []uintptr, done <-chan error, width, height int, maximized bool) {
	var hwnd uintptr
	var owner uint32
	defer func() { w.finish(hwnd, owner) }()

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if setThreadDpiAwarenessContext.Find() == nil {
		oldCtx, _, _ := setThreadDpiAwarenessContext.Call(dpiAwarenessContextPerMonitorAwareV2)
		if oldCtx != 0 {
			defer setThreadDpiAwarenessContext.Call(oldCtx)
		}
	}

	scan := func(tree map[uint32]struct{}, profilePID uint32) bool {
		if tree == nil {
			tree = make(map[uint32]struct{})
		}
		if profilePID != 0 {
			tree[profilePID] = struct{}{}
		}
		candidate := findAppWindowInTree(tree, before...)
		if candidate == 0 {
			return false
		}
		candidatePID := windowPID(candidate)
		if _, ok := tree[candidatePID]; !ok || !isConsoleWindow(candidate, candidatePID) {
			return false
		}
		if !applyWindowGeometry(candidate, width, height, maximized) || !isConsoleWindow(candidate, candidatePID) {
			return false
		}
		hwnd, owner = candidate, candidatePID
		return true
	}
	waitForConsole(pid, done, func() uint32 { return profileBrowserPID(profile) }, findProcessTreePIDs, scan)
}

func absInt32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

// openAppWindow launches Microsoft Edge, Google Chrome, or Chromium-based browsers in standalone App mode (--app=<url>).
// This opens a clean, borderless native window with Win32 title bar and no address bar or tabs.
func openAppWindow(url string) error {
	return openAppWindowWithGeometry(url, 880, 640, false)
}

// openAppWindowWithGeometry launches the standalone App window using persisted geometry.
func openAppWindowWithGeometry(url string, width, height int, maximized bool) error {
	return consoleWindow.open(url, width, height, maximized, nativeConsoleOps())
}

// findAppBrowserWindows searches standard install locations, system registry, and PATH for Edge, Chrome, or Brave.
func findAppBrowserWindows() string {
	var candidates []string

	progFiles86 := os.Getenv("ProgramFiles(x86)")
	progFiles := os.Getenv("ProgramFiles")
	localAppData := os.Getenv("LocalAppData")

	if progFiles86 != "" {
		candidates = append(candidates,
			filepath.Join(progFiles86, "Microsoft", "Edge", "Application", "msedge.exe"),
			filepath.Join(progFiles86, "Google", "Chrome", "Application", "chrome.exe"),
			filepath.Join(progFiles86, "BraveSoftware", "Brave-Browser", "Application", "brave.exe"),
		)
	}
	if progFiles != "" {
		candidates = append(candidates,
			filepath.Join(progFiles, "Microsoft", "Edge", "Application", "msedge.exe"),
			filepath.Join(progFiles, "Google", "Chrome", "Application", "chrome.exe"),
			filepath.Join(progFiles, "BraveSoftware", "Brave-Browser", "Application", "brave.exe"),
		)
	}
	if localAppData != "" {
		candidates = append(candidates,
			filepath.Join(localAppData, "Microsoft", "Edge", "Application", "msedge.exe"),
			filepath.Join(localAppData, "Google", "Chrome", "Application", "chrome.exe"),
			filepath.Join(localAppData, "BraveSoftware", "Brave-Browser", "Application", "brave.exe"),
			filepath.Join(localAppData, "Chromium", "Application", "chrome.exe"),
		)
	}

	// Hardcoded standard locations as fallback
	candidates = append(candidates,
		`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
		`C:\Program Files\Microsoft\Edge\Application\msedge.exe`,
		`C:\Program Files\Google\Chrome\Application\chrome.exe`,
		`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
		`C:\Program Files\BraveSoftware\Brave-Browser\Application\brave.exe`,
	)

	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}

	// Query Windows registry as fallback with hidden window to prevent console flashes
	regKeys := []string{
		`HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\msedge.exe`,
		`HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\chrome.exe`,
		`HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\brave.exe`,
		`HKCU\SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\msedge.exe`,
		`HKCU\SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\chrome.exe`,
		`HKCU\SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\brave.exe`,
	}
	for _, key := range regKeys {
		cmd := exec.Command("reg", "query", key, "/ve")
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		out, err := cmd.Output()
		if err == nil {
			lines := strings.Split(string(out), "\n")
			for _, line := range lines {
				if strings.Contains(line, "REG_SZ") {
					parts := strings.SplitN(line, "REG_SZ", 2)
					if len(parts) == 2 {
						p := strings.Trim(strings.TrimSpace(parts[1]), "\"")
						if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
							return p
						}
					}
				}
			}
		}
	}

	// Look in system PATH
	for _, bin := range []string{"msedge.exe", "chrome.exe", "brave.exe"} {
		if p, err := exec.LookPath(bin); err == nil {
			return p
		}
	}

	return ""
}

// ChooseFolder displays the native Windows shell folder picker.
// The active foreground window is used as the dialog owner so the picker
// stays in front of the GUI that initiated the request.
func ChooseFolder(prompt string) (string, error) {
	if prompt == "" {
		prompt = "选择保存目录"
	}

	title, err := syscall.UTF16PtrFromString(prompt)
	if err != nil {
		return "", err
	}

	displayName := make([]uint16, syscall.MAX_PATH)
	pathBuffer := make([]uint16, syscall.MAX_PATH)

	owner, _, _ := getForegroundWindow.Call()
	bi := browseInfo{
		hwndOwner:      owner,
		pszDisplayName: &displayName[0],
		lpszTitle:      title,
		ulFlags:        bifReturnOnlyFSDirs | bifNewDialogStyle | bifEditBox,
	}

	pidl, _, _ := shBrowseForFolderW.Call(uintptr(unsafe.Pointer(&bi)))
	if pidl == 0 {
		return "", nil
	}
	defer coTaskMemFree.Call(pidl)

	ok, _, callErr := shGetPathFromIDListW.Call(
		pidl,
		uintptr(unsafe.Pointer(&pathBuffer[0])),
	)
	if ok == 0 {
		if callErr != syscall.Errno(0) {
			return "", callErr
		}
		return "", errors.New("failed to resolve selected folder path")
	}

	return strings.TrimSpace(syscall.UTF16ToString(pathBuffer)), nil
}

func waitForShutdown(tray Tray, sigCh <-chan os.Signal, quitChan <-chan struct{}) {
	select {
	case <-sigCh:
		fmt.Println("\n[*] Received shutdown signal...")
	case <-quitChan:
		fmt.Println("\n[*] Received desktop quit command...")
	}
}
