package config

import (
	"testing"
	"time"
)

func TestManagerGetEffectiveUpstreamProxy_DoesNotBlockOnWriteLock(t *testing.T) {
	mgr := NewManager("")
	// Ensure snapshot is populated (as happens after Load or Commit).
	cfg := mgr.Get()
	cfg.DirectMode = false
	cfg.UpstreamProxy = "http://127.0.0.1:7890"
	mgr.snapshot.Store(&cfg)

	mgr.mu.Lock()
	done := make(chan string, 1)
	go func() {
		done <- mgr.GetEffectiveUpstreamProxy()
	}()

	select {
	case got := <-done:
		mgr.mu.Unlock()
		if got != "http://127.0.0.1:7890" {
			t.Fatalf("unexpected proxy: %q", got)
		}
	case <-time.After(500 * time.Millisecond):
		mgr.mu.Unlock()
		t.Fatalf("GetEffectiveUpstreamProxy blocked on m.mu.RLock() instead of using atomic snapshot")
	}
}
