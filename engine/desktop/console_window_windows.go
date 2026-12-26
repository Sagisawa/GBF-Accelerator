//go:build windows

package desktop

import (
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

var (
	findWindowExW  = user32.NewProc("FindWindowExW")
	getWindowTextW = user32.NewProc("GetWindowTextW")
	isIconic       = user32.NewProc("IsIconic")
	consoleWindow  consoleWindowState
)

// Only one standalone console is launched by this process. The launch lock
// spans asynchronous window discovery, not just cmd.Start. Never wait for
// Chromium on the tray message loop.
type consoleWindowState struct {
	mu   sync.Mutex
	hwnd uintptr
	pid  uint32
	url  string
}

func (w *consoleWindowState) open(browser, profile, url string, width, height int, maximized bool) error {
	if !w.mu.TryLock() {
		return nil
	}
	if w.activate(url) {
		w.mu.Unlock()
		return nil
	}

	profilePID := profileBrowserPID(profile)
	before := profileConsoles(profilePID)
	args := buildAppWindowArgs(prepareAppURL(url), profile, width, height, maximized)
	cmd := exec.Command(browser, args...)
	if err := cmd.Start(); err != nil {
		w.mu.Unlock()
		return err
	}
	pid := uint32(cmd.Process.Pid)
	go func() { _ = cmd.Wait() }()
	w.url, w.hwnd, w.pid = url, 0, 0
	// Discovery releases the lock when the HWND is ready or times out.
	go w.restoreAppWindowGeometry(pid, profilePID, before, width, height, maximized)
	return nil
}

func windowPID(hwnd uintptr) uint32 {
	var pid uint32
	if hwnd != 0 {
		getWindowThreadPID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	}
	return pid
}

// Chromium may hand --app off to an existing browser process, for example
// when the detached log window is still open. Look up the singleton for our
// exact user data directory, never an arbitrary Edge/Chrome process.
func profileBrowserPID(dir string) uint32 {
	const hwndMessage = ^uintptr(2) // HWND_MESSAGE (-3)
	class, _ := syscall.UTF16PtrFromString("Chrome_MessageWindow")
	name, err := syscall.UTF16PtrFromString(dir)
	if err != nil || dir == "" {
		return 0
	}
	hwnd, _, _ := findWindowExW.Call(hwndMessage, 0, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(name)))
	return windowPID(hwnd)
}

func isConsoleTitle(title string) bool {
	switch title {
	case "GBF-Accelerator 控制台", "GBF-Accelerator Console", "GBF-Accelerator コンソール":
		return true
	}
	return false
}

func isConsoleWindow(hwnd uintptr, pid uint32) bool {
	if pid == 0 || windowPID(hwnd) != pid {
		return false
	}
	if visible, _, _ := isWindowVisible.Call(hwnd); visible == 0 {
		return false
	}
	var buf [128]uint16
	n, _, _ := getClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if syscall.UTF16ToString(buf[:n]) != "Chrome_WidgetWin_1" {
		return false
	}
	n, _, _ = getWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return isConsoleTitle(syscall.UTF16ToString(buf[:n]))
}

// Snapshot existing windows before launching. A different accelerator
// instance may use the same browser profile but a different control port.
func profileConsoles(pid uint32) []uintptr {
	if pid == 0 {
		return nil
	}
	class, _ := syscall.UTF16PtrFromString("Chrome_WidgetWin_1")
	var windows []uintptr
	var hwnd uintptr
	for {
		hwnd, _, _ = findWindowExW.Call(0, hwnd, uintptr(unsafe.Pointer(class)), 0)
		if hwnd == 0 {
			return windows
		}
		if isConsoleWindow(hwnd, pid) {
			windows = append(windows, hwnd)
		}
	}
}

func (w *consoleWindowState) activate(url string) bool {
	if w.url != url || !isConsoleWindow(w.hwnd, w.pid) {
		return false
	}
	// SW_RESTORE would unmaximize an already visible console.
	if minimized, _, _ := isIconic.Call(w.hwnd); minimized != 0 {
		showWindow.Call(w.hwnd, swRestore)
	}
	setForegroundWindow.Call(w.hwnd)
	// Windows can deny foreground activation. The console still exists.
	return true
}
