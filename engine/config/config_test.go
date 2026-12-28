package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConfigManager(t *testing.T) {
	tempFile, err := os.CreateTemp("", "gbf_config_test_*.json")
	if err != nil {
		t.Fatalf("failed to create temp config: %v", err)
	}
	_ = tempFile.Close()
	defer os.Remove(tempFile.Name())

	cfgJSON := `{
		"listen_port": 9000,
		"allow_lan": true,
		"upstream_proxy": "http://127.0.0.1:7890",
		"direct_mode": false,
		"ram_cache_max_mb": 512
	}`
	_ = os.WriteFile(tempFile.Name(), []byte(cfgJSON), 0644)

	mgr := NewManager(tempFile.Name())
	cfg := mgr.Get()

	if cfg.ListenPort != 9000 {
		t.Errorf("expected ListenPort 9000, got %d", cfg.ListenPort)
	}
	if !cfg.AllowLAN {
		t.Error("expected AllowLAN to be true")
	}
	if mgr.GetEffectiveListenHost() != "0.0.0.0" {
		t.Errorf("expected 0.0.0.0 for allow_lan=true, got %s", mgr.GetEffectiveListenHost())
	}
	if mgr.GetEffectiveUpstreamProxy() != "http://127.0.0.1:7890" {
		t.Errorf("expected upstream proxy http://127.0.0.1:7890, got %s", mgr.GetEffectiveUpstreamProxy())
	}

	// Test update and callback
	var callbackCalled bool
	mgr.OnUpdate(func(c *Config) {
		callbackCalled = true
	})

	mgr.Update(func(c *Config) {
		c.DirectMode = true
	})

	if !callbackCalled {
		t.Error("expected update callback to be invoked")
	}
	if mgr.GetEffectiveUpstreamProxy() != "" {
		t.Error("expected empty upstream proxy under direct_mode=true")
	}

	// Test NormalizeCacheDir
	norm := NormalizeCacheDir("")
	if norm != filepath.Join("cache", "gbf", "https") {
		t.Errorf("expected default cache dir, got %s", norm)
	}

	tempRoot := t.TempDir()
	acgpPath := filepath.Join(tempRoot, "cache", "gbf", "https", "assets")
	if err := os.MkdirAll(acgpPath, 0755); err != nil {
		t.Fatalf("failed to create dummy acgp structure: %v", err)
	}

	// Given ACGPower root folder
	resRoot := NormalizeCacheDir(tempRoot)
	expectedRoot := filepath.Join(tempRoot, "cache", "gbf", "https")
	if resRoot != expectedRoot {
		t.Errorf("NormalizeCacheDir(%q) = %q; expected %q", tempRoot, resRoot, expectedRoot)
	}

	// Given cache folder directly
	resCache := NormalizeCacheDir(filepath.Join(tempRoot, "cache"))
	if resCache != expectedRoot {
		t.Errorf("NormalizeCacheDir(cache) = %q; expected %q", resCache, expectedRoot)
	}

	// Given assets folder directly
	resAssets := NormalizeCacheDir(acgpPath)
	if resAssets != expectedRoot {
		t.Errorf("NormalizeCacheDir(assets) = %q; expected %q", resAssets, expectedRoot)
	}
}

func TestConfigManager_CommitConcurrency(t *testing.T) {
	tempFile, err := os.CreateTemp("", "gbf_commit_test_*.json")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	_ = tempFile.Close()
	defer os.Remove(tempFile.Name())

	mgr := NewManager(tempFile.Name())

	const numGoroutines = 20
	var wg sync.WaitGroup
	errCh := make(chan error, numGoroutines)

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			candidate := mgr.Candidate()
			candidate.RAMCacheMaxMB = 100 + idx
			if err := mgr.Commit(candidate); err != nil {
				errCh <- err
			}
		}(i)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Errorf("concurrent Commit error: %v", err)
	}

	// Verify consistent state
	finalCfg := mgr.Get()
	if finalCfg.RAMCacheMaxMB < 100 || finalCfg.RAMCacheMaxMB >= 100+numGoroutines {
		t.Errorf("unexpected final RAMCacheMaxMB: %d", finalCfg.RAMCacheMaxMB)
	}

	// Verify disk file is valid JSON and matches in-memory
	loadedMgr := NewManager(tempFile.Name())
	if loadedMgr.Get().RAMCacheMaxMB != finalCfg.RAMCacheMaxMB {
		t.Errorf("disk config (%d) does not match in-memory (%d)",
			loadedMgr.Get().RAMCacheMaxMB, finalCfg.RAMCacheMaxMB)
	}
}

func TestConfigManager_CommitCallbackNoDeadlock(t *testing.T) {
	tempFile, err := os.CreateTemp("", "gbf_callback_test_*.json")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	_ = tempFile.Close()
	defer os.Remove(tempFile.Name())

	mgr := NewManager(tempFile.Name())

	var reentrantRan atomic.Bool
	done := make(chan struct{})

	mgr.OnUpdate(func(c *Config) {
		if !reentrantRan.Swap(true) {
			// Callback invokes Commit re-entrantly. If commitMu was still held during callback invocation,
			// this would cause an immediate re-entrant deadlock.
			cand := mgr.Candidate()
			cand.ListenPort = 9999
			_ = mgr.Commit(cand)
			close(done)
		}
	})

	cand := mgr.Candidate()
	cand.ListenPort = 8888
	if err := mgr.Commit(cand); err != nil {
		t.Fatalf("initial Commit failed: %v", err)
	}

	select {
	case <-done:
		// Completed without deadlock
	case <-time.After(2 * time.Second):
		t.Fatal("deadlock detected: callback could not acquire commit lock")
	}

	if mgr.Get().ListenPort != 9999 {
		t.Errorf("expected ListenPort 9999 after re-entrant commit, got %d", mgr.Get().ListenPort)
	}
}

func TestConfigManager_PartialConfigPreservesDefaults(t *testing.T) {
	tempFile, err := os.CreateTemp("", "gbf_partial_config_*.json")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tempFile.Name())

	if err := os.WriteFile(tempFile.Name(), []byte(`{"listen_port":9001}`), 0644); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(tempFile.Name())
	cfg := mgr.Get()
	defaults := DefaultConfig()

	if cfg.ListenPort != 9001 {
		t.Fatalf("expected persisted ListenPort=9001, got %d", cfg.ListenPort)
	}
	if cfg.CleanZombies != defaults.CleanZombies ||
		cfg.EnableRAMCache != defaults.EnableRAMCache ||
		cfg.EnablePrefetch != defaults.EnablePrefetch ||
		cfg.VerifyUpstreamTLS != defaults.VerifyUpstreamTLS ||
		cfg.EnableAPITelemetry != defaults.EnableAPITelemetry {
		t.Fatalf("partial config reset defaults: %+v", cfg)
	}
}

func TestUpstreamFailoverDefaults(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.EnableUpstreamFailover {
		t.Fatal("upstream failover must be disabled by default")
	}
	if cfg.BackupUpstreamProxy != "" {
		t.Fatalf("backup upstream default %q", cfg.BackupUpstreamProxy)
	}
	if cfg.UpstreamFailoverThresholdMS != 2000 {
		t.Fatalf("threshold default %d", cfg.UpstreamFailoverThresholdMS)
	}
	if cfg.UpstreamFailoverConsecutiveFailures != 3 {
		t.Fatalf("consecutive default %d", cfg.UpstreamFailoverConsecutiveFailures)
	}
	if cfg.UpstreamFailoverCooldownSeconds != 60 {
		t.Fatalf("cooldown default %d", cfg.UpstreamFailoverCooldownSeconds)
	}
	if !cfg.UpstreamFailoverAutoRecover {
		t.Fatal("auto recovery should default to true")
	}
}

func TestUpstreamFailoverConfigPersistsAndNormalizes(t *testing.T) {
	d := t.TempDir()
	path := filepath.Join(d, "config.json")
	mgr := NewManager(path)
	mgr.Update(func(c *Config) {
		c.BackupUpstreamProxy = "socks5://127.0.0.1:10808"
		c.EnableUpstreamFailover = true
		c.UpstreamFailoverThresholdMS = 999999
		c.UpstreamFailoverConsecutiveFailures = 99
		c.UpstreamFailoverCooldownSeconds = 0
		c.UpstreamFailoverAutoRecover = false
	})
	got := mgr.Get()
	if got.UpstreamFailoverThresholdMS != 60000 || got.UpstreamFailoverConsecutiveFailures != 10 || got.UpstreamFailoverCooldownSeconds != 60 {
		t.Fatalf("normalized config: %+v", got)
	}
	loaded := NewManager(path).Get()
	if loaded.BackupUpstreamProxy != got.BackupUpstreamProxy ||
		loaded.EnableUpstreamFailover != got.EnableUpstreamFailover ||
		loaded.UpstreamFailoverThresholdMS != got.UpstreamFailoverThresholdMS ||
		loaded.UpstreamFailoverConsecutiveFailures != got.UpstreamFailoverConsecutiveFailures ||
		loaded.UpstreamFailoverCooldownSeconds != got.UpstreamFailoverCooldownSeconds ||
		loaded.UpstreamFailoverAutoRecover != got.UpstreamFailoverAutoRecover {
		t.Fatalf("persisted mismatch: got=%+v loaded=%+v", got, loaded)
	}
}

func TestAutoDetectACGPowerCache_Smoke(t *testing.T) {
	detected := AutoDetectACGPowerCache()
	if detected != "" {
		if fi, err := os.Stat(detected); err != nil || !fi.IsDir() {
			t.Errorf("detected path %q is not a valid directory", detected)
		}
	}
}

func TestConfig_UpstreamFailoverNotification_DefaultTrue(t *testing.T) {
	cfg := DefaultConfig()
	if !cfg.UpstreamFailoverNotification {
		t.Fatalf("expected DefaultConfig().UpstreamFailoverNotification to be true, got %v", cfg.UpstreamFailoverNotification)
	}

	mgr := NewManager("")
	if !mgr.Get().UpstreamFailoverNotification {
		t.Fatalf("expected NewManager(\"\").Get().UpstreamFailoverNotification to be true, got %v", mgr.Get().UpstreamFailoverNotification)
	}
}

func TestConfig_UpstreamFailoverNotification_OldConfigMissingField(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "gbf_old_config_*.json")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	_ = tmpFile.Close()
	defer os.Remove(tmpFile.Name())

	// Old config with no upstream_failover_notification key
	oldJSON := `{
		"listen_port": 8124,
		"upstream_proxy": "auto",
		"enable_upstream_failover": true
	}`
	if err := os.WriteFile(tmpFile.Name(), []byte(oldJSON), 0644); err != nil {
		t.Fatalf("failed to write temp file: %v", err)
	}

	mgr := NewManager(tmpFile.Name())
	cfg := mgr.Get()
	if !cfg.UpstreamFailoverNotification {
		t.Fatalf("expected UpstreamFailoverNotification to remain default true when missing in file, got %v", cfg.UpstreamFailoverNotification)
	}
}

func TestConfig_UpstreamFailoverNotification_JSONRoundtrip(t *testing.T) {
	for _, val := range []bool{true, false} {
		cfg := DefaultConfig()
		cfg.UpstreamFailoverNotification = val
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatalf("json.Marshal failed: %v", err)
		}

		var decoded Config
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("json.Unmarshal failed: %v", err)
		}
		if decoded.UpstreamFailoverNotification != val {
			t.Fatalf("expected %v after roundtrip, got %v", val, decoded.UpstreamFailoverNotification)
		}
	}
}

func TestConfig_UpstreamFailoverNotification_CommitSave(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "gbf_notify_commit_*.json")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	_ = tmpFile.Close()
	defer os.Remove(tmpFile.Name())

	mgr := NewManager(tmpFile.Name())
	cand := mgr.Candidate()
	cand.UpstreamFailoverNotification = false

	if err := mgr.Commit(cand); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	if mgr.Get().UpstreamFailoverNotification != false {
		t.Fatalf("expected in-memory config to be false, got %v", mgr.Get().UpstreamFailoverNotification)
	}

	// Read from disk again to verify persistence
	mgr2 := NewManager(tmpFile.Name())
	if mgr2.Get().UpstreamFailoverNotification != false {
		t.Fatalf("expected reloaded config to be false, got %v", mgr2.Get().UpstreamFailoverNotification)
	}
}

func TestConfig_UpstreamFailoverNotification_SaveFailureRollback(t *testing.T) {
	// Create read-only path to force save failure
	mgr := NewManager("")
	mgr.path = filepath.Join(t.TempDir(), "nonexistent_dir", "forbidden", "config.json")
	oldCfg := mgr.Get()
	if !oldCfg.UpstreamFailoverNotification {
		t.Fatalf("expected initial config notification to be true")
	}

	cand := mgr.Candidate()
	cand.UpstreamFailoverNotification = false

	err := mgr.Commit(cand)
	if err == nil {
		t.Fatalf("expected Commit to fail on unwritable path")
	}

	if !mgr.Get().UpstreamFailoverNotification {
		t.Fatalf("expected config to be rolled back to true after save failure, got false")
	}
}

func TestConfig_Language(t *testing.T) {
	if got := DefaultConfig().Language; got != "zh" {
		t.Fatalf("expected default Language to be 'zh', got %q", got)
	}

	testCases := []struct {
		input string
		want  string
	}{
		{"zh", "zh"},
		{"ZH", "zh"},
		{"en", "en"},
		{"EN", "en"},
		{"ja", "ja"},
		{"JA", "ja"},
		{"fr", "zh"},
		{"", "zh"},
		{"   en  ", "en"},
	}

	for _, tc := range testCases {
		if got := NormalizeLanguage(tc.input); got != tc.want {
			t.Errorf("NormalizeLanguage(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}

	// Test persistence and reload
	tmpFile, err := os.CreateTemp("", "gbf_lang_test_*.json")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	_ = tmpFile.Close()
	defer os.Remove(tmpFile.Name())

	mgr := NewManager(tmpFile.Name())
	cand := mgr.Candidate()
	cand.Language = "en"
	if err := mgr.Commit(cand); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	if mgr.Get().Language != "en" {
		t.Fatalf("expected Language to be 'en', got %q", mgr.Get().Language)
	}

	// Reload from disk
	mgr2 := NewManager(tmpFile.Name())
	if mgr2.Get().Language != "en" {
		t.Fatalf("expected reloaded Language to be 'en', got %q", mgr2.Get().Language)
	}

	// Commit invalid language -> normalizes to "zh"
	cand2 := mgr2.Candidate()
	cand2.Language = "invalid-lang"
	if err := mgr2.Commit(cand2); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}
	if mgr2.Get().Language != "zh" {
		t.Fatalf("expected invalid Language to normalize to 'zh', got %q", mgr2.Get().Language)
	}
}

func TestConfig_Theme(t *testing.T) {
	if got := DefaultConfig().Theme; got != "light" {
		t.Fatalf("expected default Theme to be 'light', got %q", got)
	}

	testCases := []struct {
		input string
		want  string
	}{
		{"light", "light"},
		{"LIGHT", "light"},
		{"dark", "dark"},
		{"DARK", "dark"},
		{"   dark  ", "dark"},
		{"", "light"},
		{"auto", "light"},
		{"invalid", "light"},
	}

	for _, tc := range testCases {
		if got := NormalizeTheme(tc.input); got != tc.want {
			t.Errorf("NormalizeTheme(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}

	// 1. Backward compatibility test: load old JSON without "theme" field
	oldJSON := []byte(`{"listen_host":"127.0.0.1","listen_port":8124,"control_port":8125,"language":"zh"}`)
	tmpOld, err := os.CreateTemp("", "gbf_old_config_*.json")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	if _, err := tmpOld.Write(oldJSON); err != nil {
		t.Fatalf("failed to write temp file: %v", err)
	}
	_ = tmpOld.Close()
	defer os.Remove(tmpOld.Name())

	oldMgr := NewManager(tmpOld.Name())
	if got := oldMgr.Get().Theme; got != "light" {
		t.Fatalf("expected backward-compatible theme to default to 'light', got %q", got)
	}

	// 2. Persistence and reload test
	tmpFile, err := os.CreateTemp("", "gbf_theme_test_*.json")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	_ = tmpFile.Close()
	defer os.Remove(tmpFile.Name())

	mgr := NewManager(tmpFile.Name())
	cand := mgr.Candidate()
	cand.Theme = "dark"
	if err := mgr.Commit(cand); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	if mgr.Get().Theme != "dark" {
		t.Fatalf("expected Theme to be 'dark', got %q", mgr.Get().Theme)
	}

	// Verify reload from disk
	mgr2 := NewManager(tmpFile.Name())
	if mgr2.Get().Theme != "dark" {
		t.Fatalf("expected reloaded Theme to be 'dark', got %q", mgr2.Get().Theme)
	}

	// 3. Commit invalid theme -> normalizes to "light"
	cand2 := mgr2.Candidate()
	cand2.Theme = "unknown-value"
	if err := mgr2.Commit(cand2); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}
	if mgr2.Get().Theme != "light" {
		t.Fatalf("expected invalid Theme to normalize to 'light', got %q", mgr2.Get().Theme)
	}
}

func TestNormalizeCacheDir_FoolproofACGPower(t *testing.T) {
	base := t.TempDir()

	// 1. Empty Acgpower directory tree (before cache/gbf/https exists on disk)
	acgpRoot := filepath.Join(base, "Program Files", "Acgpower")
	acgpCache := filepath.Join(acgpRoot, "cache")
	acgpGBF := filepath.Join(acgpCache, "gbf")
	wantHTTPS := filepath.Join(acgpGBF, "https")
	if err := os.MkdirAll(acgpRoot, 0755); err != nil {
		t.Fatalf("mkdir acgpRoot: %v", err)
	}
	for _, raw := range []string{
		acgpRoot,
		acgpRoot + string(filepath.Separator),
		acgpCache,
		acgpCache + string(filepath.Separator),
		acgpGBF,
		acgpGBF + string(filepath.Separator),
	} {
		got := NormalizeCacheDir(raw)
		if got != wantHTTPS {
			t.Errorf("NormalizeCacheDir(%q) = %q, want %q", raw, got, wantHTTPS)
		}
		if idem := NormalizeCacheDir(got); idem != wantHTTPS {
			t.Errorf("NormalizeCacheDir(NormalizeCacheDir(%q)) = %q, want %q", raw, idem, wantHTTPS)
		}
	}
	if err := ValidateCacheDirForPlatform(NormalizeCacheDir(acgpRoot), "windows", `C:\Users\TestUser`, nil); err != nil {
		t.Errorf("expected normalized Program Files Acgpower path to pass validation, got: %v", err)
	}

	// 2. Renamed ACGPower directory containing acgpower.exe
	renamedRoot := filepath.Join(base, "Games", "ACGP")
	if err := os.MkdirAll(renamedRoot, 0755); err != nil {
		t.Fatalf("mkdir renamedRoot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(renamedRoot, "acgpower.exe"), []byte("stub"), 0644); err != nil {
		t.Fatalf("write acgpower.exe: %v", err)
	}
	wantRenamedHTTPS := filepath.Join(renamedRoot, "cache", "gbf", "https")
	for _, raw := range []string{renamedRoot, filepath.Join(renamedRoot, "cache")} {
		if got := NormalizeCacheDir(raw); got != wantRenamedHTTPS {
			t.Errorf("NormalizeCacheDir(%q) = %q, want %q", raw, got, wantRenamedHTTPS)
		}
	}

	// 3. Existing Mac ACGPower layout (.../cache/gbf/assets) must stay at .../cache/gbf
	macACGP := filepath.Join(base, "ACGPower-Mac")
	macGBF := filepath.Join(macACGP, "cache", "gbf")
	if err := os.MkdirAll(filepath.Join(macGBF, "assets"), 0755); err != nil {
		t.Fatalf("mkdir macGBF assets: %v", err)
	}
	for _, raw := range []string{macACGP, filepath.Join(macACGP, "cache"), macGBF} {
		if got := NormalizeCacheDir(raw); got != macGBF {
			t.Errorf("Mac ACGPower NormalizeCacheDir(%q) = %q, want %q", raw, got, macGBF)
		}
	}

	// 4. Standard GBF-Accelerator/cache (both empty and with .gbf_cache or hosts/) stays unchanged
	stdCache := filepath.Join(base, "Library", "Application Support", "GBF-Accelerator", "cache")
	if err := os.MkdirAll(stdCache, 0755); err != nil {
		t.Fatalf("mkdir stdCache: %v", err)
	}
	if got := NormalizeCacheDir(stdCache); got != stdCache {
		t.Errorf("empty standard cache NormalizeCacheDir(%q) = %q, want %q", stdCache, got, stdCache)
	}
	if err := os.WriteFile(filepath.Join(stdCache, ".gbf_cache"), []byte("GBF-Accelerator Cache Root\n"), 0644); err != nil {
		t.Fatalf("write .gbf_cache: %v", err)
	}
	if got := NormalizeCacheDir(stdCache); got != stdCache {
		t.Errorf("marker standard cache NormalizeCacheDir(%q) = %q, want %q", stdCache, got, stdCache)
	}

	// 5. Non-ACGPower Program Files/cache remains untouched and rejected by Windows validation
	pfCache := filepath.Join(base, "Program Files", "cache")
	if err := os.MkdirAll(pfCache, 0755); err != nil {
		t.Fatalf("mkdir pfCache: %v", err)
	}
	if got := NormalizeCacheDir(pfCache); got != pfCache {
		t.Errorf("NormalizeCacheDir(%q) = %q, want %q", pfCache, got, pfCache)
	}
	if err := ValidateCacheDirForPlatform(`D:\Program Files\cache`, "windows", `C:\Users\TestUser`, nil); err == nil {
		t.Errorf("expected D:\\Program Files\\cache to still fail validation")
	}
}

func TestSetBaseDirOverride(t *testing.T) {
	defaultDir := GetBaseDir()
	t.Cleanup(func() {
		SetBaseDir("")
	})

	customDir := t.TempDir()
	SetBaseDir("  " + customDir + "  ")
	wantAbs, err := filepath.Abs(customDir)
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
	if got := GetBaseDir(); got != wantAbs {
		t.Fatalf("GetBaseDir() after SetBaseDir = %q, want %q", got, wantAbs)
	}

	// Clearing restores default executable-relative resolution.
	SetBaseDir("   ")
	if got := GetBaseDir(); got != defaultDir {
		t.Fatalf("GetBaseDir() after clear = %q, want %q", got, defaultDir)
	}
}
