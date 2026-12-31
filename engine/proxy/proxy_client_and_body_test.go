package proxy

import (
	"bytes"
	"crypto/tls"
	"errors"
	"net/http/httptrace"
	"testing"
	"testing/iotest"

	"gbf-proxy/config"
	"gbf-proxy/telemetry"
)

func TestReadBoundedBody(t *testing.T) {
	const limit int64 = 16 * 1024

	// Empty payload.
	got, overflow, err := readBoundedBody(nil, bytes.NewReader(nil), 0, limit)
	if err != nil || overflow || len(got) != 0 {
		t.Fatalf("empty: got len=%d overflow=%v err=%v", len(got), overflow, err)
	}

	// Exact Content-Length at boundary (16 KiB).
	exact := bytes.Repeat([]byte("a"), int(limit))
	got, overflow, err = readBoundedBody(nil, bytes.NewReader(exact), limit, limit)
	if err != nil || overflow || !bytes.Equal(got, exact) {
		t.Fatalf("exact limit: got len=%d overflow=%v err=%v", len(got), overflow, err)
	}

	// Server claims small Content-Length but sends more than limit: flagged as overflow.
	over := bytes.Repeat([]byte("b"), int(limit)+512)
	got, overflow, err = readBoundedBody(nil, bytes.NewReader(over), 64, limit)
	if err != nil || !overflow || len(got) != int(limit)+1 {
		t.Fatalf("overflow: got len=%d overflow=%v err=%v", len(got), overflow, err)
	}

	// Server claims Content-Length=0 but sends a short body.
	short := []byte("hello")
	got, overflow, err = readBoundedBody(nil, bytes.NewReader(short), 0, limit)
	if err != nil || overflow || !bytes.Equal(got, short) {
		t.Fatalf("zero-claim short body: got %q overflow=%v err=%v", got, overflow, err)
	}

	// Initial prefix + chunked remainder (unknown Content-Length).
	initial := bytes.Repeat([]byte("p"), 4096)
	rest := bytes.Repeat([]byte("r"), 12*1024)
	got, overflow, err = readBoundedBody(initial, bytes.NewReader(rest), -1, limit)
	want := append(append([]byte(nil), initial...), rest...)
	if err != nil || overflow || !bytes.Equal(got, want) {
		t.Fatalf("prefix+chunked: got len=%d overflow=%v err=%v, want %d", len(got), overflow, err, len(want))
	}

	// Initial prefix + overflow remainder.
	got, overflow, err = readBoundedBody(initial, bytes.NewReader(bytes.Repeat([]byte("x"), int(limit))), -1, limit)
	if err != nil || !overflow {
		t.Fatalf("prefix+overflow: got len=%d overflow=%v err=%v, want overflow=true", len(got), overflow, err)
	}

	// Declared Content-Length > limit still detects overflow without panicking.
	got, overflow, err = readBoundedBody(initial, bytes.NewReader(bytes.Repeat([]byte("z"), int(limit))), limit+4096, limit)
	if err != nil || !overflow {
		t.Fatalf("oversized CL: got len=%d overflow=%v err=%v, want overflow=true", len(got), overflow, err)
	}

	// Small chunked payload (5 KiB into 16 KiB+1 initial buffer) trims excess slack capacity.
	smallRest := bytes.Repeat([]byte("s"), 1024)
	got, overflow, err = readBoundedBody(initial, bytes.NewReader(smallRest), -1, limit)
	if err != nil || overflow || len(got) != 5120 || cap(got) > len(got)*2 {
		t.Fatalf("slack trim: got len=%d cap=%d overflow=%v err=%v", len(got), cap(got), overflow, err)
	}

	// Underlying read error is preserved.
	boom := errors.New("stream reset")
	_, _, err = readBoundedBody(nil, iotest.ErrReader(boom), 128, limit)
	if !errors.Is(err, boom) {
		t.Fatalf("read error: got %v, want %v", err, boom)
	}
}

func TestBuildUpstreamClientsWithCacheReusePolicy(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.VerifyUpstreamTLS = true
	cfg.ShimakazeMode = false

	base := buildUpstreamClientsWithCache(&cfg, "http://127.0.0.1:7890", nil, nil)
	if base.apiSessionCache == nil || base.assetSessionCache == nil {
		t.Fatal("expected TLS session caches to be initialized")
	}

	// Same proxy and TLS verification policy: reuse both session caches.
	reused := buildUpstreamClientsWithCache(&cfg, "http://127.0.0.1:7890", nil, base)
	if reused.apiSessionCache != base.apiSessionCache || reused.assetSessionCache != base.assetSessionCache {
		t.Fatal("expected identical proxy and TLS policy to reuse session caches")
	}

	// Different upstream proxy: rotate caches.
	diffProxy := buildUpstreamClientsWithCache(&cfg, "http://127.0.0.1:7891", nil, base)
	if diffProxy.apiSessionCache == base.apiSessionCache || diffProxy.assetSessionCache == base.assetSessionCache {
		t.Fatal("expected different upstream proxy to rotate session caches")
	}

	// Different TLS verification policy: rotate caches.
	insecureCfg := cfg
	insecureCfg.VerifyUpstreamTLS = false
	diffTLS := buildUpstreamClientsWithCache(&insecureCfg, "http://127.0.0.1:7890", nil, base)
	if diffTLS.apiSessionCache == base.apiSessionCache || diffTLS.assetSessionCache == base.assetSessionCache {
		t.Fatal("expected TLS policy change to rotate session caches")
	}
}

func TestUpstreamStageTraceCallbacks(t *testing.T) {
	stats := telemetry.NewStats()
	defer stats.Close()
	srv := &ProxyServer{stats: stats}
	var tr httptrace.ClientTrace
	srv.attachUpstreamStageTrace(&tr)

	tr.DNSStart(httptrace.DNSStartInfo{})
	tr.DNSDone(httptrace.DNSDoneInfo{})
	tr.ConnectStart("tcp", "127.0.0.1:443")
	tr.ConnectDone("tcp", "127.0.0.1:443", nil)
	tr.TLSHandshakeStart()
	tr.TLSHandshakeDone(tls.ConnectionState{}, nil)
	tr.WroteRequest(httptrace.WroteRequestInfo{})
	tr.GotFirstResponseByte()
	tr.GotFirstResponseByte() // Duplicate call must be ignored.

	if got := stats.UpstreamDNSSnapshot().Samples; got != 1 {
		t.Fatalf("DNS samples = %d, want 1", got)
	}
	if got := stats.UpstreamConnectSnapshot().Samples; got != 1 {
		t.Fatalf("Connect samples = %d, want 1", got)
	}
	if got := stats.UpstreamTLSSnapshot().Samples; got != 1 {
		t.Fatalf("TLS samples = %d, want 1", got)
	}
	if got := stats.UpstreamTTFBSnapshot().Samples; got != 1 {
		t.Fatalf("TTFB samples = %d, want 1", got)
	}
}
