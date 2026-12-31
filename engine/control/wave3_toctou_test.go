package control

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"gbf-proxy/cache"
	"gbf-proxy/config"
	"gbf-proxy/telemetry"
)

func TestHandleCacheBoostDisable_DoesNotClobberNewerBoostTask(t *testing.T) {
	cfgMgr := config.NewManager("")
	cacheMgr := cache.NewManager(t.TempDir(), 16)
	defer cacheMgr.Close()
	stats := telemetry.NewStats()
	defer stats.Close()
	cs := NewControlServer(cfgMgr, nil, cacheMgr, nil, stats)

	// 1. Stale disable from boost-1 must NOT clobber active boost-2.
	cs.cacheTaskMu.Lock()
	cs.isBoosting = true
	cs.activeTaskID = "boost-2"
	cs.boostProgress = cache.BoostProgress{State: cache.BoostStateLoading}
	if cs.shouldApplyBoostDisableLocked("boost-1") {
		cs.cacheTaskMu.Unlock()
		t.Fatal("stale disable for boost-1 must not overwrite active boost-2")
	}
	if !cs.shouldApplyBoostDisableLocked("boost-2") {
		cs.cacheTaskMu.Unlock()
		t.Fatal("disable for active boost-2 must be allowed to write Disabled")
	}
	cs.cacheTaskMu.Unlock()

	// 2. Disable while a non-boost cache task (e.g. audit) is active MUST still update Disabled.
	cs.cacheTaskMu.Lock()
	cs.isBoosting = false
	cs.activeTaskID = "audit-1"
	cs.boostProgress = cache.BoostProgress{State: cache.BoostStateCompleted}
	cs.cacheTaskMu.Unlock()

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8125/api/cache/boost/disable", nil)
	rr := httptest.NewRecorder()
	cs.handleCacheBoostDisable(rr, req)

	cs.cacheTaskMu.Lock()
	gotState := cs.boostProgress.State
	cs.cacheTaskMu.Unlock()
	if gotState != cache.BoostStateDisabled {
		t.Fatalf("expected boost state %q when non-boost task is active, got %q", cache.BoostStateDisabled, gotState)
	}
}

func TestAndroidEnvUninstallAll_ConflictsDuringPatchOrDownload(t *testing.T) {
	cfgMgr := config.NewManager("")
	stats := telemetry.NewStats()
	defer stats.Close()
	cs := NewControlServer(cfgMgr, nil, nil, nil, stats)

	cs.androidPatchMu.Lock()
	cs.androidPatchStatus.Running = true
	cs.androidPatchMu.Unlock()

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8125/api/android/env/uninstall-all", nil)
	rr := httptest.NewRecorder()
	cs.handleAndroidEnvUninstallAll(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when patch is running, got %d (%s)", rr.Code, rr.Body.String())
	}

	cs.androidPatchMu.Lock()
	cs.androidPatchStatus.Running = false
	cs.androidPatchMu.Unlock()

	// Conversely, while uninstall is flagged in progress, adb download-tools must return 409.
	cs.componentDlMu.Lock()
	cs.componentUninstalling = true
	cs.componentDlMu.Unlock()

	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8125/api/android/adb/download-tools", nil)
	rr2 := httptest.NewRecorder()
	cs.handleAndroidAdbDownloadTools(rr2, req2)
	if rr2.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict during uninstall, got %d (%s)", rr2.Code, rr2.Body.String())
	}

	// Verify registerAndroidTempDir retains dir1 while patch is running.
	dir1 := filepath.Join(t.TempDir(), "d1")
	dir2 := filepath.Join(t.TempDir(), "d2")
	_ = os.MkdirAll(dir1, 0755)
	_ = os.MkdirAll(dir2, 0755)
	cs.registerAndroidTempDir(dir1)
	cs.androidPatchMu.Lock()
	cs.androidPatchStatus.Running = true
	cs.androidPatchMu.Unlock()
	cs.registerAndroidTempDir(dir2)
	if _, err := os.Stat(dir1); err != nil {
		t.Fatalf("expected dir1 to remain intact while patch is running: %v", err)
	}
}
