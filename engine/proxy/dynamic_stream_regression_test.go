package proxy

import (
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
