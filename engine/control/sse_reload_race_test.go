package control

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gbf-proxy/config"
	"gbf-proxy/telemetry"
)

func TestHandleSSE_RejectsRegistrationForRetiredGeneration(t *testing.T) {
	cfgMgr := config.NewManager("")
	stats := telemetry.NewStats()
	defer stats.Close()
	cs := NewControlServer(cfgMgr, nil, nil, nil, stats)

	retiredCh := make(chan struct{})
	close(retiredCh)

	ctx := context.WithValue(context.Background(), controlServerMetaKey{}, controlServerMeta{done: retiredCh})
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8125/api/events", nil).WithContext(ctx)
	rr := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		cs.handleSSE(rr, req)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("handleSSE registered onto live server despite retired generation channel")
	}

	cs.sseMu.RLock()
	nClients := len(cs.sseClients)
	cs.sseMu.RUnlock()
	if nClients != 0 {
		t.Fatalf("expected 0 registered SSE clients for retired generation, got %d", nClients)
	}
}

func TestHandleSSE_ExitsPromptlyWhenGenerationCloses(t *testing.T) {
	cfgMgr := config.NewManager("")
	stats := telemetry.NewStats()
	defer stats.Close()
	cs := NewControlServer(cfgMgr, nil, nil, nil, stats)

	genCh := make(chan struct{})
	ctx := context.WithValue(context.Background(), controlServerMetaKey{}, controlServerMeta{done: genCh})
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8125/api/events", nil).WithContext(ctx)
	rr := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		cs.handleSSE(rr, req)
		close(done)
	}()

	// Wait until handleSSE registers its channel.
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		cs.sseMu.RLock()
		n := len(cs.sseClients)
		cs.sseMu.RUnlock()
		if n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	close(genCh)
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("handleSSE did not exit promptly after generation channel closed")
	}
}
