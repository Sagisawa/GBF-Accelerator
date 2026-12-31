package control

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"gbf-proxy/cache"
	"gbf-proxy/config"
	"gbf-proxy/telemetry"
)

func TestHandleCacheBoostDisable_SerializesWithBoostStartAndNonBoostTask(t *testing.T) {
	cfgMgr := config.NewManager("")
	cacheMgr := cache.NewManager(t.TempDir(), 16)
	defer cacheMgr.Close()
	stats := telemetry.NewStats()
	defer stats.Close()
	cs := NewControlServer(cfgMgr, nil, cacheMgr, nil, stats)

	// 1. Disable while a non-boost cache task (e.g. audit) is active MUST still update Disabled
	//    and must not cancel the unrelated audit task.
	auditCancel := make(chan struct{})
	cs.cacheTaskMu.Lock()
	cs.isBoosting = false
	cs.isAuditing = true
	cs.activeTaskID = "audit-1"
	cs.cacheCancelCh = auditCancel
	cs.boostProgress = cache.BoostProgress{State: cache.BoostStateCompleted}
	cs.cacheTaskMu.Unlock()

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8125/api/cache/boost/disable", nil)
	rr := httptest.NewRecorder()
	cs.handleCacheBoostDisable(rr, req)

	cs.cacheTaskMu.Lock()
	gotState := cs.boostProgress.State
	cs.isAuditing = false
	cs.activeTaskID = ""
	cs.cacheCancelCh = nil
	cs.cacheTaskMu.Unlock()
	if gotState != cache.BoostStateDisabled {
		t.Fatalf("expected boost state %q when non-boost task is active, got %q", cache.BoostStateDisabled, gotState)
	}
	select {
	case <-auditCancel:
		t.Fatal("disable boost must not cancel an active non-boost audit task")
	default:
	}

	// 2. Concurrent boost start and disable must stay serialized under cacheTaskMu:
	//    whenever disable wins after start, the started generation is already invalidated
	//    and boostProgress is Disabled (never silently killed while reporting Loading).
	for i := 0; i < 20; i++ {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8125/api/cache/boost", nil)
			w := httptest.NewRecorder()
			cs.handleCacheBoost(w, r)
		}()
		go func() {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8125/api/cache/boost/disable", nil)
			w := httptest.NewRecorder()
			cs.handleCacheBoostDisable(w, r)
		}()
		wg.Wait()

		// Drain any active boost task before checking invariant for next iteration.
		cs.cacheTaskMu.Lock()
		active := cs.isBoosting
		progressState := cs.boostProgress.State
		cancelCh := cs.cacheCancelCh
		cs.cacheTaskMu.Unlock()

		poolEnabled := cacheMgr.ResidentPool().Enabled()
		if !poolEnabled && progressState == cache.BoostStateLoading {
			t.Fatalf("iter %d: pool disabled while boostProgress remained %q", i, progressState)
		}
		if active && cancelCh != nil {
			select {
			case <-cancelCh:
			default:
				close(cancelCh)
			}
		}
		// Wait briefly by disabling cleanly so the next iteration starts fresh.
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8125/api/cache/boost/disable", nil)
		w := httptest.NewRecorder()
		cs.handleCacheBoostDisable(w, r)
		for cs.hasActiveTaskForTest() {
			runtime.Gosched()
		}
	}
}

func (c *ControlServer) hasActiveTaskForTest() bool {
	c.cacheTaskMu.Lock()
	defer c.cacheTaskMu.Unlock()
	return c.hasActiveCacheTaskLocked()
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

	// While patch is running, component download and adb download-tools must also return 409.
	reqDlPatch := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8125/api/android/components/download", bytes.NewBufferString("{}"))
	rrDlPatch := httptest.NewRecorder()
	cs.handleAndroidComponentsDownload(rrDlPatch, reqDlPatch)
	if rrDlPatch.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for components download while patch running, got %d (%s)", rrDlPatch.Code, rrDlPatch.Body.String())
	}

	cs.androidPatchMu.Lock()
	cs.androidPatchStatus.Running = false
	cs.androidPatchMu.Unlock()

	// While component download is active, handleAndroidPatch must return 409.
	dummyFile := filepath.Join(t.TempDir(), "app.apk")
	_ = os.WriteFile(dummyFile, []byte("apk"), 0644)
	cs.componentDlMu.Lock()
	cs.componentDlActive = true
	cs.componentDlMu.Unlock()
	reqPatch := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8125/api/android/patch", bytes.NewBufferString(`{"file_path":"`+filepath.ToSlash(dummyFile)+`"}`))
	rrPatch := httptest.NewRecorder()
	cs.handleAndroidPatch(rrPatch, reqPatch)
	if rrPatch.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for patch while component download active, got %d (%s)", rrPatch.Code, rrPatch.Body.String())
	}
	reqHostDl := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8125/api/android/adb/install-host-app", bytes.NewBufferString(`{"serial":"emulator-5554"}`))
	rrHostDl := httptest.NewRecorder()
	cs.handleAndroidAdbInstallHostApp(rrHostDl, reqHostDl)
	if rrHostDl.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for install-host-app while component download active, got %d (%s)", rrHostDl.Code, rrHostDl.Body.String())
	}
	cs.componentDlMu.Lock()
	cs.componentDlActive = false
	cs.componentDlMu.Unlock()

	// While uninstall is flagged in progress, adb download-tools, components download,
	// and install-host-app must return 409 with an uninstall-specific message.
	cs.componentDlMu.Lock()
	cs.componentUninstalling = true
	cs.componentDlMu.Unlock()

	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8125/api/android/adb/download-tools", nil)
	rr2 := httptest.NewRecorder()
	cs.handleAndroidAdbDownloadTools(rr2, req2)
	if rr2.Code != http.StatusConflict || !strings.Contains(rr2.Body.String(), "卸载") {
		t.Fatalf("expected 409 Conflict mentioning uninstall, got %d (%s)", rr2.Code, rr2.Body.String())
	}

	reqCompUn := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8125/api/android/components/download", bytes.NewBufferString("{}"))
	rrCompUn := httptest.NewRecorder()
	cs.handleAndroidComponentsDownload(rrCompUn, reqCompUn)
	if rrCompUn.Code != http.StatusConflict || !strings.Contains(rrCompUn.Body.String(), "卸载") {
		t.Fatalf("expected 409 Conflict mentioning uninstall for components download, got %d (%s)", rrCompUn.Code, rrCompUn.Body.String())
	}

	reqHostUn := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8125/api/android/adb/install-host-app", bytes.NewBufferString(`{"serial":"emulator-5554"}`))
	rrHostUn := httptest.NewRecorder()
	cs.handleAndroidAdbInstallHostApp(rrHostUn, reqHostUn)
	if rrHostUn.Code != http.StatusConflict || !strings.Contains(rrHostUn.Body.String(), "卸载") {
		t.Fatalf("expected 409 Conflict mentioning uninstall for install-host-app, got %d (%s)", rrHostUn.Code, rrHostUn.Body.String())
	}

	cs.componentDlMu.Lock()
	cs.componentUninstalling = false
	cs.componentOpsInFlight = 1
	cs.componentDlMu.Unlock()
	reqUnBusy := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8125/api/android/env/uninstall-all", nil)
	rrUnBusy := httptest.NewRecorder()
	cs.handleAndroidEnvUninstallAll(rrUnBusy, reqUnBusy)
	if rrUnBusy.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when componentOpsInFlight > 0, got %d (%s)", rrUnBusy.Code, rrUnBusy.Body.String())
	}
	cs.componentDlMu.Lock()
	cs.componentOpsInFlight = 0
	cs.componentDlMu.Unlock()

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
