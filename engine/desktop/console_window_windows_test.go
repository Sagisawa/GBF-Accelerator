//go:build windows

package desktop

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func TestConsoleWindowIdentity(t *testing.T) {
	for _, title := range []string{"GBF-Accelerator 控制台", "GBF-Accelerator Console", "GBF-Accelerator コンソール"} {
		if !isConsoleTitle(title) {
			t.Errorf("missing console title %q", title)
		}
	}
	for _, title := range []string{"", "Live Traffic & Core Logs - GBF-Accelerator", "GBF-Accelerator Console - Google Chrome"} {
		if isConsoleTitle(title) {
			t.Errorf("unexpected console title %q", title)
		}
	}
	if isConsoleWindow(0, 0) {
		t.Fatal("null handle accepted")
	}
}

func TestConsoleWindowPendingLaunch(t *testing.T) {
	var w consoleWindowState
	w.mu.Lock()
	defer w.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- w.open("", "", "http://127.0.0.1:8125/", 880, 640, false) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("duplicate launch blocked the tray")
	}
}

// Opt in with GBF_ACCELERATOR_UI_TESTS=1. Use a private Chromium profile and
// local page, without connecting to a running accelerator or a game server.
func TestConsoleWindowReuseWindows(t *testing.T) {
	requireUIEnvironment(t)
	browser := findAppBrowserWindows()
	if browser == "" {
		t.Skip("standalone browser unavailable")
	}
	dir := t.TempDir()
	profile := filepath.Join(dir, "AppProfile")
	if err := os.Mkdir(profile, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profile, "First Run"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	var consoleWindow consoleWindowState
	page := filepath.Join(dir, "console.html")
	if err := os.WriteFile(page, []byte("<title>GBF-Accelerator Console</title><h1>GBF-Accelerator Console</h1>"), 0600); err != nil {
		t.Fatal(err)
	}
	target := (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(page)}).String()
	open := func() {
		t.Helper()
		if err := consoleWindow.open(browser, profile, target, 880, 640, false); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(label string, ready func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !ready() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s", label)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	windows := func() []uintptr { return profileConsoles(profileBrowserPID(profile)) }
	const logTitle = "Live Traffic & Core Logs - GBF-Accelerator"
	logWindow := func() uintptr {
		title, _ := syscall.UTF16PtrFromString(logTitle)
		owner := profileBrowserPID(profile)
		var hwnd uintptr
		for owner != 0 {
			hwnd, _, _ = findWindowExW.Call(0, hwnd, 0, uintptr(unsafe.Pointer(title)))
			if hwnd == 0 || windowPID(hwnd) == owner {
				break
			}
		}
		return hwnd
	}
	closeWindow := func(hwnd uintptr) { procPostMessageW.Call(hwnd, wmClose, 0, 0) }
	defer func() {
		for _, hwnd := range windows() {
			closeWindow(hwnd)
		}
		if logs := logWindow(); logs != 0 {
			closeWindow(logs)
		}
		wait("isolated browser shutdown", func() bool { return profileBrowserPID(profile) == 0 })
		wait("release profile files", func() bool { return os.RemoveAll(profile) == nil })
	}()
	ready := func() bool {
		if !consoleWindow.mu.TryLock() {
			return false
		}
		defer consoleWindow.mu.Unlock()
		ws := windows()
		return len(ws) == 1 && consoleWindow.hwnd == ws[0] && isConsoleWindow(ws[0], consoleWindow.pid)
	}
	open()
	open()
	wait("initial window", ready)
	hwnd := windows()[0]
	t.Logf("standalone HWND %d", hwnd)
	showWindow.Call(hwnd, 6) // SW_MINIMIZE
	wait("minimize", func() bool { v, _, _ := isIconic.Call(hwnd); return v != 0 })
	open()
	wait("restore original", func() bool { v, _, _ := isIconic.Call(hwnd); return v == 0 && ready() })
	showWindow.Call(hwnd, swMaximize)
	zoomed := user32.NewProc("IsZoomed")
	wait("maximize", func() bool { v, _, _ := zoomed.Call(hwnd); return v != 0 })
	open()
	if v, _, _ := zoomed.Call(hwnd); v == 0 || !ready() || windows()[0] != hwnd {
		t.Fatal("maximized window changed")
	}
	// Keep a second window alive so Chromium must delegate the next launch.
	logPage := filepath.Join(dir, "logs.html")
	if err := os.WriteFile(logPage, []byte("<title>"+logTitle+"</title>"), 0600); err != nil {
		t.Fatal(err)
	}
	logURL := (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(logPage)}).String()
	logCmd := exec.Command(browser, buildAppWindowArgs(logURL, profile, 880, 640, false)...)
	if err := logCmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = logCmd.Wait() }()
	wait("detached logs", func() bool { return logWindow() != 0 })
	logs := logWindow()
	open()
	wait("focus existing console", func() bool { v, _, _ := getForegroundWindow.Call(); return v == hwnd && ready() })
	closeWindow(hwnd)
	wait("close", func() bool { return len(windows()) == 0 })
	open()
	wait("reopen", ready)
	if logWindow() != logs || windows()[0] == logs {
		t.Fatal("log window was reused or closed")
	}
	t.Logf("reopened HWND %d", windows()[0])
}
