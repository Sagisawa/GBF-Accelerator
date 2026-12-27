//go:build windows

package desktop

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"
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
	go func() { done <- w.open("http://127.0.0.1:8125/", 880, 640, false, consoleOps{}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("duplicate launch blocked the tray")
	}
}

func TestConsoleReuseAcrossPortChanges(t *testing.T) {
	const original = "http://127.0.0.1:8125/"
	const moved = "http://127.0.0.1:9125/"
	w := consoleWindowState{url: original, hwnd: 42, pid: 7}
	activated := 0
	ops := consoleOps{
		activate: func(hwnd uintptr, pid uint32) bool {
			if hwnd != 42 || pid != 7 {
				t.Fatalf("wrong window %d/%d", hwnd, pid)
			}
			activated++
			return true
		},
		browser: func() string { t.Fatal("unexpected browser probe"); return "" },
	}
	// An unchanged port (including after rollback) still reuses the window.
	for i := 0; i < 2; i++ {
		if err := w.open(original, 880, 640, false, ops); err != nil {
			t.Fatal(err)
		}
	}
	if activated != 2 || w.launching {
		t.Fatalf("activated %d, pending %v", activated, w.launching)
	}

	// Observe the requested address without starting a browser or listener.
	var opened string
	ops.browser = func() string { return "" }
	ops.fallback = func(url string) error { opened = url; return nil }
	if err := w.open(moved, 880, 640, false, ops); err != nil {
		t.Fatal(err)
	}
	if opened != moved || activated != 2 || w.hwnd != 0 || w.pid != 0 || w.launching {
		t.Fatalf("opened %q, activations %d, window %d/%d, pending %v", opened, activated, w.hwnd, w.pid, w.launching)
	}
}

func TestConsoleStaleHandleAndLaunchFailure(t *testing.T) {
	const target = "http://127.0.0.1:8125/"
	w := consoleWindowState{url: target, hwnd: 42, pid: 7}
	dir := t.TempDir()
	checks, probes, fallbacks := 0, 0, 0
	ops := consoleOps{
		activate: func(hwnd uintptr, pid uint32) bool { checks++; return false },
		browser: func() string {
			probes++
			if !w.mu.TryLock() {
				t.Fatal("browser discovery holds the state lock")
			}
			pending := w.launching
			w.mu.Unlock()
			if !pending {
				t.Fatal("launch not reserved")
			}
			if err := w.open(target, 880, 640, false, consoleOps{}); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(dir, "missing.exe")
		},
		profile: func() (string, error) { return dir, nil },
		fallback: func(url string) error {
			fallbacks++
			if url != target || w.launching || w.hwnd != 0 || w.pid != 0 {
				t.Fatal("stale launch state at fallback")
			}
			return os.ErrNotExist
		},
	}
	for i := 0; i < 2; i++ {
		if err := w.open(target, 880, 640, false, ops); err != os.ErrNotExist {
			t.Fatalf("fallback error = %v", err)
		}
	}
	if checks != 1 || probes != 2 || fallbacks != 2 {
		t.Fatalf("checks %d, launches %d, fallbacks %d", checks, probes, fallbacks)
	}
}

func launcherOnly(pid uint32) map[uint32]struct{} {
	return map[uint32]struct{}{pid: {}}
}

func TestConsoleLauncherExit(t *testing.T) {
	done := make(chan error, 1)
	done <- os.ErrInvalid
	start := time.Now()
	waitForConsole(17, done, func() uint32 { return 0 }, launcherOnly, func(map[uint32]struct{}, uint32) bool {
		t.Fatal("scanned after launcher exited without a profile owner")
		return true
	})
	if time.Since(start) > time.Second {
		t.Fatal("waited for discovery timeout")
	}

	done = make(chan error, 1)
	var owner uint32
	scans := 0
	waitForConsole(17, done, func() uint32 { return owner }, launcherOnly, func(tree map[uint32]struct{}, profilePID uint32) bool {
		var root uint32
		for id := range tree {
			root = id
		}
		scans++
		if scans == 1 {
			if root != 17 || profilePID != 0 {
				t.Fatal("unexpected initial process")
			}
			owner = 23
			done <- nil
			return false
		}
		if root != 0 || profilePID != 23 {
			t.Fatalf("stale launcher %d or missing delegate %d", root, profilePID)
		}
		return true
	})
	if scans != 2 {
		t.Fatalf("got %d discovery passes", scans)
	}
}

func TestConsoleRelaunchTree(t *testing.T) {
	tree := launcherOnly(17)
	expandProcessTree(tree, []processLink{{31, 23}, {41, 40}, {23, 17}, {40, 41}})
	if len(tree) != 3 {
		t.Fatalf("unexpected tree %v", tree)
	}
	for _, pid := range []uint32{17, 23, 31} {
		if _, ok := tree[pid]; !ok {
			t.Fatalf("missing process %d in %v", pid, tree)
		}
	}
}

func TestConsoleRelaunchChild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		done := make(chan error, 1)
		done <- nil
		start := time.Now()
		snapshot := func(root uint32) map[uint32]struct{} {
			if root != 17 {
				t.Fatalf("lost original root %d", root)
			}
			tree := launcherOnly(root)
			if time.Since(start) >= 150*time.Millisecond {
				tree[23] = struct{}{}
			}
			return tree
		}
		found := false
		waitForConsole(17, done, func() uint32 { return 0 }, snapshot, func(tree map[uint32]struct{}, _ uint32) bool {
			if _, ok := tree[23]; !ok || len(tree) != 1 {
				t.Fatalf("expected only the live child, got %v", tree)
			}
			// A live child may need longer than the initial grace period.
			found = time.Since(start) > consoleRelaunchGrace
			return found
		})
		if !found {
			t.Fatal("abandoned the replacement process")
		}
	})
}

func TestConsoleFailedLauncherWithLiveChild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		done := make(chan error, 1)
		done <- os.ErrInvalid
		snapshot := func(root uint32) map[uint32]struct{} {
			return map[uint32]struct{}{root: {}, 23: {}}
		}
		start := time.Now()
		scanned := false
		waitForConsole(17, done, func() uint32 { return 0 }, snapshot, func(tree map[uint32]struct{}, _ uint32) bool {
			if _, ok := tree[23]; !ok || len(tree) != 1 {
				t.Fatalf("lost live child after launcher failure: %v", tree)
			}
			scanned = true
			return false // A live process may never publish a console.
		})
		if !scanned || time.Since(start) != 6*time.Second {
			t.Fatalf("scanned %v, elapsed %v", scanned, time.Since(start))
		}
	})
}

func TestConsoleDelayedProfileOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		done := make(chan error, 1)
		done <- nil
		start := time.Now()
		owner := func() uint32 {
			if time.Since(start) < 300*time.Millisecond {
				return 0
			}
			return 23
		}
		scans := 0
		snapshot := func(root uint32) map[uint32]struct{} {
			if scans > 0 {
				t.Fatal("scanned launcher tree after delegation")
			}
			return launcherOnly(root)
		}
		waitForConsole(17, done, owner, snapshot, func(tree map[uint32]struct{}, profilePID uint32) bool {
			if len(tree) != 0 || profilePID != 23 {
				t.Fatalf("unexpected owners %v / %d", tree, profilePID)
			}
			scans++
			return scans == 2
		})
		if scans != 2 {
			t.Fatalf("missed delayed profile owner, scans %d", scans)
		}
	})
}

func TestConsoleRelaunchTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		done := make(chan error, 1)
		done <- nil
		start := time.Now()
		waitForConsole(17, done, func() uint32 { return 0 }, launcherOnly, func(map[uint32]struct{}, uint32) bool {
			t.Fatal("enumerated windows without a candidate process")
			return false
		})
		if elapsed := time.Since(start); elapsed < time.Second || elapsed > 1500*time.Millisecond {
			t.Fatalf("unexpected relaunch grace %v", elapsed)
		}
	})
}

func TestConsoleSearchFiltersBeforeSelection(t *testing.T) {
	search := consoleSearch{tree: map[uint32]struct{}{7: {}, 8: {}}, before: []uintptr{1}}
	match := func(hwnd uintptr, _ uint32) bool {
		if hwnd == 2 {
			return isConsoleTitle("Live Traffic & Core Logs - GBF-Accelerator")
		}
		return isConsoleTitle("GBF-Accelerator Console")
	}
	search.consider(1, 7, match) // already open
	search.consider(2, 7, match) // larger log window, first in Z order
	search.consider(3, 9, match) // unrelated browser
	search.consider(4, 8, match) // new console in delegated browser
	if len(search.windows) != 1 || search.windows[0] != 4 {
		t.Fatalf("selected %v", search.windows)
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
	// Match Chromium's profile identity for all lookups, including the log
	// window and cleanup, even when TEMP contains an 8.3 short name.
	profile, err := filepath.EvalSymlinks(profile)
	if err != nil {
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
	ops := nativeConsoleOps()
	ops.browser = func() string { return browser }
	ops.profile = func() (string, error) { return profile, nil }
	ops.fallback = func(string) error { return os.ErrInvalid }
	open := func() {
		t.Helper()
		if err := consoleWindow.open(target, 880, 640, false, ops); err != nil {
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
	logCmd := exec.Command(browser, buildAppWindowArgs(logURL, profile, 1220, 740, false)...)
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
	original := windows()[0]
	t.Logf("reopened HWND %d", original)

	// Keep the old window alive when the requested URL changes.
	target += "?other=1"
	open()
	wait("new address", func() bool {
		consoleWindow.mu.Lock()
		defer consoleWindow.mu.Unlock()
		return !consoleWindow.launching && consoleWindow.url == target &&
			consoleWindow.hwnd != original && isConsoleWindow(consoleWindow.hwnd, consoleWindow.pid) &&
			len(windows()) == 2 && isConsoleWindow(original, profileBrowserPID(profile))
	})
}
