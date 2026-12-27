//go:build windows

package desktop

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	allowSetForegroundWindow = user32.NewProc("AllowSetForegroundWindow")
	findWindowExW            = user32.NewProc("FindWindowExW")
	getWindowTextW           = user32.NewProc("GetWindowTextW")
	isIconic                 = user32.NewProc("IsIconic")
	consoleWindow            consoleWindowState
)

// Only protect state transitions. Browser probing, Win32 calls and window
// discovery run outside mu. A concurrent click joins the pending launch.
type consoleWindowState struct {
	mu        sync.Mutex
	launching bool
	hwnd      uintptr
	pid       uint32
	url       string
}

type consoleOps struct {
	activate func(uintptr, uint32) bool
	browser  func() string
	profile  func() (string, error)
	fallback func(string) error
}

func nativeConsoleOps() consoleOps {
	return consoleOps{activateConsole, findAppBrowserWindows, appModeUserDataDir, OpenBrowser}
}

func (w *consoleWindowState) open(url string, width, height int, maximized bool, ops consoleOps) error {
	if !w.mu.TryLock() {
		return nil
	}
	if w.launching {
		w.mu.Unlock()
		return nil
	}
	// Another local client can change the control port without navigating
	// this window. Only reuse the address we actually launched.
	hwnd, pid, same := w.hwnd, w.pid, w.url == url
	w.url, w.launching = url, true
	w.mu.Unlock()

	// Reuse must not probe the file system, registry or browser profile.
	if same && hwnd != 0 && ops.activate(hwnd, pid) {
		w.finish(hwnd, pid)
		return nil
	}
	browser := ops.browser()
	if browser == "" {
		w.finish(0, 0)
		return ops.fallback(url)
	}
	profile, err := ops.profile()
	if err != nil {
		w.finish(0, 0)
		return fmt.Errorf("failed to create standalone browser profile: %w", err)
	}
	// Normalize short names and directory junctions once, before launch.
	if canonical, err := filepath.EvalSymlinks(profile); err == nil {
		profile = canonical
	}
	before := profileConsoles(profileBrowserPID(profile))
	args := buildAppWindowArgs(prepareAppURL(url), profile, width, height, maximized)
	cmd := exec.Command(browser, args...)
	if err := cmd.Start(); err != nil {
		w.finish(0, 0)
		return ops.fallback(url)
	}
	pid = uint32(cmd.Process.Pid)
	// The browser may outlive window discovery. Never block its waiter.
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	go w.restoreAppWindowGeometry(pid, profile, before, done, width, height, maximized)
	return nil
}

func (w *consoleWindowState) finish(hwnd uintptr, pid uint32) {
	w.mu.Lock()
	w.hwnd, w.pid, w.launching = hwnd, pid, false
	w.mu.Unlock()
}

// Edge may exit successfully before its replacement registers the profile.
// This grace period is inside the overall discovery timeout.
const consoleRelaunchGrace = 1200 * time.Millisecond

func waitForConsole(pid uint32, done <-chan error, owner func() uint32,
	snapshot func(uint32) map[uint32]struct{}, scan func(map[uint32]struct{}, uint32) bool) {
	timeout := time.NewTimer(6 * time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()

	var graceUntil time.Time
	delegated := false
	for {
		select {
		case err := <-done:
			done = nil
			if err == nil {
				graceUntil = time.Now().Add(consoleRelaunchGrace)
			}
		default:
		}

		profilePID := owner()
		var tree map[uint32]struct{}
		if !delegated || profilePID == 0 {
			tree = snapshot(pid)
			if done == nil {
				// Keep the old PID as the ancestry root, never as a window owner.
				delete(tree, pid)
				delegated = len(tree) == 0 && profilePID != 0
			}
		}
		if len(tree) != 0 || profilePID != 0 {
			if scan(tree, profilePID) {
				return
			}
		} else if done == nil && !time.Now().Before(graceUntil) {
			return
		}

		select {
		case <-timeout.C:
			return
		case <-tick.C:
		}
	}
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

// Keep in sync with header.documentTitle in web/src/i18n/locales/{zh,en,ja}.ts.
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

// Two instances launching simultaneously into the same AppProfile may
// still see the same new window. Preserve the shared profile and placement.
func profileConsoles(pid uint32) []uintptr {
	if pid == 0 {
		return nil
	}
	return enumerateConsoles(map[uint32]struct{}{pid: {}}, nil)
}

func activateConsole(hwnd uintptr, pid uint32) bool {
	if !isConsoleWindow(hwnd, pid) {
		return false
	}
	// SW_RESTORE would unmaximize an already visible console.
	if minimized, _, _ := isIconic.Call(hwnd); minimized != 0 {
		showWindow.Call(hwnd, swRestore)
	}
	if ok, _, _ := setForegroundWindow.Call(hwnd); ok == 0 && isConsoleWindow(hwnd, pid) {
		allowSetForegroundWindow.Call(uintptr(pid))
		bringWindowToTop.Call(hwnd)
		setForegroundWindow.Call(hwnd)
	}
	// Windows can deny foreground activation. The console still exists.
	return true
}
