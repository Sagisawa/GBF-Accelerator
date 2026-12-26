package cert

import (
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCertFingerprint(t *testing.T) {
	tempDir := t.TempDir()
	mgr, err := NewManager(tempDir)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	fp256 := mgr.GetFingerprintSHA256()
	if fp256 == "" {
		t.Fatalf("expected non-empty SHA-256 fingerprint")
	}
	parts := strings.Split(fp256, ":")
	if len(parts) != 32 {
		t.Errorf("expected 32 colon-separated hex bytes in SHA-256 fingerprint, got %d: %s", len(parts), fp256)
	}

	fp1 := mgr.GetFingerprintSHA1()
	if len(fp1) != 40 {
		t.Errorf("expected 40 hex characters in SHA-1 thumbprint, got %d: %s", len(fp1), fp1)
	}

	// Legacy leaked CA constant check
	if LegacyLeakedCASHA1 != "51E9AA40A64FB8DC63F18F4B1A11B98D1CF8D3FF" {
		t.Errorf("unexpected LegacyLeakedCASHA1 value: %s", LegacyLeakedCASHA1)
	}

	// Empty input handling
	if GetCAFingerprintSHA256(nil) != "" {
		t.Errorf("expected empty string for nil PEM")
	}
	if GetCAFingerprintSHA1([]byte("bad pem")) != "" {
		t.Errorf("expected empty string for bad PEM")
	}

	// Test IsInstalled doesn't panic
	_ = mgr.IsInstalled()

	// Test Install on non-existent file errors
	err = mgr.Install(filepath.Join(tempDir, "non_existent"))
	if err == nil {
		t.Errorf("expected error installing non-existent cert")
	}
}

func TestGetInstallStore(t *testing.T) {
	tempDir := t.TempDir()
	mgr, err := NewManager(tempDir)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	// A freshly generated CA in a temp dir must not be present in any system
	// Root store, so the store diagnostic must be empty.
	if store := mgr.GetInstallStore(); store != "" {
		t.Errorf("expected empty store for non-installed CA, got %q", store)
	}
}

func TestDetectCAStoreInvalidInput(t *testing.T) {
	if got := detectCAStore(""); got != "" {
		t.Errorf("expected empty store for empty sha1, got %q", got)
	}
	if got := detectCAStore("   "); got != "" {
		t.Errorf("expected empty store for blank sha1, got %q", got)
	}
	// A well-formed thumbprint that cannot exist in any real Root store
	// (avoid all-zeros: certutil treats it as a wildcard and enumerates).
	if got := detectCAStore("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"); got != "" {
		t.Errorf("expected empty store for absent thumbprint, got %q", got)
	}
}

func TestGetInstallStatusConcurrentAndInvalidation(t *testing.T) {
	tempDir := t.TempDir()
	mgr, err := NewManager(tempDir)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			installed, store := mgr.GetInstallStatus()
			if installed || store != "" {
				t.Errorf("expected fresh CA not installed, got installed=%v store=%q", installed, store)
			}
		}()
	}
	wg.Wait()

	mgr.InvalidateInstallCache()
	if installed, store := mgr.GetInstallStatus(); installed || store != "" {
		t.Fatalf("expected fresh CA not installed after invalidation, got installed=%v store=%q", installed, store)
	}

	if err := mgr.RegenerateCA(); err != nil {
		t.Fatalf("RegenerateCA failed: %v", err)
	}
	if installed, store := mgr.GetInstallStatus(); installed || store != "" {
		t.Fatalf("expected regenerated CA not installed, got installed=%v store=%q", installed, store)
	}
}

func TestTTLProbeCacheCoalescingAndInFlightInvalidation(t *testing.T) {
	var cache ttlProbeCache[string, int]
	var probeCalls atomic.Int32

	// 1. Concurrent callers for the same key coalesce into a single probe and cache hits.
	started := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]int, 6)
	for i := 0; i < len(results); i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[idx] = cache.Get("k1", time.Minute, func() int {
				if probeCalls.Add(1) == 1 {
					close(started)
					<-release
				}
				return 42
			})
		}()
	}
	<-started
	close(release)
	wg.Wait()

	if got := probeCalls.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced probe call, got %d", got)
	}
	for i, v := range results {
		if v != 42 {
			t.Fatalf("caller %d got %d, want 42", i, v)
		}
	}

	// 2. Key change bypasses stale entry.
	if got := cache.Get("k2", time.Minute, func() int {
		probeCalls.Add(1)
		return 99
	}); got != 99 {
		t.Fatalf("key change got %d, want 99", got)
	}

	// 3. Invalidate while a probe is in flight must prevent writing back the stale snapshot.
	cache.Invalidate()
	inFlightStarted := make(chan struct{})
	inFlightRelease := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- cache.Get("k3", time.Minute, func() int {
			close(inFlightStarted)
			<-inFlightRelease
			return 100
		})
	}()
	<-inFlightStarted
	cache.Invalidate()
	close(inFlightRelease)
	if got := <-done; got != 100 {
		t.Fatalf("in-flight caller got %d, want 100", got)
	}
	// Next call must re-probe rather than reading 100 from cache.
	if got := cache.Get("k3", time.Minute, func() int { return 200 }); got != 200 {
		t.Fatalf("post-invalidation caller got %d, want 200", got)
	}
}
