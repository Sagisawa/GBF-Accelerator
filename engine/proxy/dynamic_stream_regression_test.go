package proxy

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDownstreamHTTP2_AbortedDynamicStreamIsNotSuccessful(t *testing.T) {
	var writes atomic.Int32
	const prefix = `{"result":`
	abort := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(abort) }) }
	defer release()
	srv, certMgr, _ := setupH2TestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/battle/attack" {
			writes.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, prefix)
			w.(http.Flusher).Flush()
			// Simulate the upstream connection dropping before the chunked body ends.
			<-abort
			panic(http.ErrAbortHandler)
		}
		_, _ = io.WriteString(w, "healthy")
	}))
	client := newDownstreamProxyClient(t, srv.ListenerAddr(), certMgr, true)
	resp, err := client.Post("https://game.granbluefantasy.jp/rest/battle/attack", "application/json", strings.NewReader(`{"turn":1}`))
	if err != nil {
		t.Fatalf("expected streamed response headers before the interruption: %v", err)
	}
	defer resp.Body.Close()
	first := make([]byte, len(prefix))
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("failed reading the first streamed chunk: %v", err)
	}
	release()
	remaining, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.ProtoMajor != 2 || resp.StatusCode != http.StatusOK || string(first) != prefix || len(remaining) != 0 {
		t.Fatalf("expected the original partial HTTP/2 response, got %s %d %q%q", resp.Proto, resp.StatusCode, first, remaining)
	}
	if readErr == nil {
		t.Fatal("truncated upstream body incorrectly completed as a successful HTTP/2 response")
	}
	var netErr net.Error
	if errors.As(readErr, &netErr) && netErr.Timeout() {
		t.Fatalf("client timed out instead of receiving a stream interruption: %v", readErr)
	}
	if writes.Load() != 1 {
		t.Fatalf("expected exactly one upstream write, got %d", writes.Load())
	}
	// An interrupted stream must not break subsequent independent requests.
	next, err := client.Get("https://game.granbluefantasy.jp/rest/user/status")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(next.Body)
	_ = next.Body.Close()
	if err != nil || next.StatusCode != http.StatusOK || string(data) != "healthy" {
		t.Fatalf("subsequent request failed: status=%d body=%q err=%v", next.StatusCode, data, err)
	}
}

func TestDownstreamHTTP2_AbortedStaticAssetStreamIsNotSuccessful(t *testing.T) {
	const assetPath = "/assets/1795000000/js/truncated_bundle.js"
	prefix := append([]byte("var gbfBundle = '"), bytes.Repeat([]byte("a"), 8192)...)
	abort := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(abort) }) }
	defer release()

	srv, certMgr, _ := setupH2TestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == assetPath {
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = w.Write(prefix)
			w.(http.Flusher).Flush()
			<-abort
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = io.WriteString(w, "var ok = true;")
	}))

	client := newDownstreamProxyClient(t, srv.ListenerAddr(), certMgr, true)
	resp, err := client.Get("https://prd-game-a-granbluefantasy.akamaized.net" + assetPath)
	if err != nil {
		t.Fatalf("expected streamed static response headers before interruption: %v", err)
	}
	defer resp.Body.Close()

	first := make([]byte, len(prefix))
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("failed reading initial streamed static chunk: %v", err)
	}
	release()

	remaining, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.ProtoMajor != 2 || resp.StatusCode != http.StatusOK || !bytes.Equal(first, prefix) || len(remaining) != 0 {
		t.Fatalf("unexpected partial HTTP/2 static response: proto=%s status=%d firstLen=%d remainingLen=%d", resp.Proto, resp.StatusCode, len(first), len(remaining))
	}
	if readErr == nil {
		t.Fatal("truncated upstream static asset incorrectly completed as a successful HTTP/2 response")
	}
	var netErr net.Error
	if errors.As(readErr, &netErr) && netErr.Timeout() {
		t.Fatalf("client timed out instead of receiving a stream interruption: %v", readErr)
	}
	if item, _ := srv.cacheMgr.Get(assetPath); item != nil {
		t.Fatal("truncated static asset must not be committed to cache")
	}

	next, err := client.Get("https://prd-game-a-granbluefantasy.akamaized.net/assets/1795000000/js/healthy.js")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(next.Body)
	_ = next.Body.Close()
	if err != nil || next.StatusCode != http.StatusOK || string(data) != "var ok = true;" {
		t.Fatalf("subsequent static request failed: status=%d body=%q err=%v", next.StatusCode, data, err)
	}
}

func TestDownstreamHTTP2_AbortedRangeFallback200StreamIsNotSuccessful(t *testing.T) {
	const assetPath = "/assets/1795000000/js/range_fallback_200.js"
	prefix := append([]byte("var rangeBundle = '"), bytes.Repeat([]byte("b"), 8192)...)
	abort := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(abort) }) }
	defer release()

	srv, certMgr, _ := setupH2TestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == assetPath {
			w.Header().Set("Content-Type", "application/javascript")
			// Upstream ignores Range and replies 200 OK chunked, hitting streamAndCacheUpstream200.
			_, _ = w.Write(prefix)
			w.(http.Flusher).Flush()
			<-abort
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = io.WriteString(w, "var rangeOk = true;")
	}))

	client := newDownstreamProxyClient(t, srv.ListenerAddr(), certMgr, true)
	req, err := http.NewRequest(http.MethodGet, "https://prd-game-a-granbluefantasy.akamaized.net"+assetPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-16383")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("expected streamed 200 fallback response headers before interruption: %v", err)
	}
	defer resp.Body.Close()

	first := make([]byte, len(prefix))
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("failed reading initial streamed chunk: %v", err)
	}
	release()

	remaining, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.ProtoMajor != 2 || resp.StatusCode != http.StatusOK || !bytes.Equal(first, prefix) || len(remaining) != 0 {
		t.Fatalf("unexpected partial HTTP/2 200 fallback response: proto=%s status=%d firstLen=%d remainingLen=%d", resp.Proto, resp.StatusCode, len(first), len(remaining))
	}
	if readErr == nil {
		t.Fatal("truncated upstream 200 range-fallback stream incorrectly completed as a successful HTTP/2 response")
	}
	var netErr net.Error
	if errors.As(readErr, &netErr) && netErr.Timeout() {
		t.Fatalf("client timed out instead of receiving a stream interruption: %v", readErr)
	}
	if item, _ := srv.cacheMgr.Get(assetPath); item != nil {
		t.Fatal("truncated range-fallback asset must not be committed to cache")
	}

	next, err := client.Get("https://prd-game-a-granbluefantasy.akamaized.net/assets/1795000000/js/range_ok.js")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(next.Body)
	_ = next.Body.Close()
	if err != nil || next.StatusCode != http.StatusOK || string(data) != "var rangeOk = true;" {
		t.Fatalf("subsequent request failed: status=%d body=%q err=%v", next.StatusCode, data, err)
	}
}
