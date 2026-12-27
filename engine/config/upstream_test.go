package config

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestProbePortsContainsACGPower(t *testing.T) {
	found := false
	for _, p := range probePorts {
		if p.port == 8123 {
			found = true
			if p.name != "ACGPower (HTTP)" {
				t.Errorf("expected port 8123 name to be 'ACGPower (HTTP)', got '%s'", p.name)
			}
		}
	}
	if !found {
		t.Error("expected probePorts to include port 8123 (ACGPower)")
	}
}

func TestIsPortOpen(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen on dynamic port: %v", err)
	}
	defer ln.Close()

	port := ln.Addr().(*net.TCPAddr).Port
	if !IsPortOpen("127.0.0.1", port, 500*time.Millisecond) {
		t.Errorf("expected port %d to be open", port)
	}

	// Close listener and verify port is closed
	_ = ln.Close()
	time.Sleep(50 * time.Millisecond)
	if IsPortOpen("127.0.0.1", port, 100*time.Millisecond) {
		t.Errorf("expected port %d to be closed after listener stopped", port)
	}
}

func TestDetectUpstreamProxiesWithMockACGPower(t *testing.T) {
	// If 8123 is already open (e.g. real ACGPower running in test environment), verify it is detected.
	if IsPortOpen("127.0.0.1", 8123, 100*time.Millisecond) {
		candidates := DetectUpstreamProxies()
		var found bool
		for _, cand := range candidates {
			if cand.URL == "http://127.0.0.1:8123" {
				found = true
				if cand.Name != "ACGPower (HTTP)" {
					t.Errorf("expected candidate name 'ACGPower (HTTP)', got '%s'", cand.Name)
				}
				break
			}
		}
		if !found {
			t.Errorf("expected 127.0.0.1:8123 to be detected among candidates: %+v", candidates)
		}
		return
	}

	// Otherwise, attempt to bind 127.0.0.1:8123 for testing
	ln, err := net.Listen("tcp", "127.0.0.1:8123")
	if err != nil {
		t.Logf("port 8123 bind error (%v), skipping mock listener detection", err)
		return
	}
	defer ln.Close()

	candidates := DetectUpstreamProxies()
	var acgpCandidate *ProxyCandidate
	for i := range candidates {
		if candidates[i].URL == "http://127.0.0.1:8123" {
			acgpCandidate = &candidates[i]
			break
		}
	}

	if acgpCandidate == nil {
		t.Errorf("expected DetectUpstreamProxies to find http://127.0.0.1:8123, got: %+v", candidates)
	} else {
		if acgpCandidate.Name != "ACGPower (HTTP)" {
			t.Errorf("expected candidate name 'ACGPower (HTTP)', got '%s'", acgpCandidate.Name)
		}
	}
}

func TestAutoDetectUpstreamProxyFallback(t *testing.T) {
	// Verify that AutoDetectUpstreamProxy returns a non-empty URL
	u := AutoDetectUpstreamProxy()
	if u == "" {
		t.Error("expected AutoDetectUpstreamProxy to return non-empty URL")
	}
	// URL must start with http:// or socks5://
	if len(u) < 7 || (u[:7] != "http://" && u[:8] != "socks5://") {
		t.Errorf("expected valid proxy URL scheme, got %s", u)
	}
	_ = fmt.Sprintf("%s", u)
}

func TestProbeUpstreamCandidate_SingleConnSOCKS5AndHTTP(t *testing.T) {
	// 1. Mock SOCKS5 server verifies scheme detection reuses a single TCP connection.
	socksLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks5 mock: %v", err)
	}
	defer socksLn.Close()

	var socksAccepts atomic.Int32
	go func() {
		for {
			conn, err := socksLn.Accept()
			if err != nil {
				return
			}
			socksAccepts.Add(1)
			go func(c net.Conn) {
				defer c.Close()
				var buf [3]byte
				if n, err := c.Read(buf[:]); err == nil && n >= 3 && buf[0] == 0x05 {
					_, _ = c.Write([]byte{0x05, 0x00})
				}
			}(conn)
		}
	}()

	socksPort := socksLn.Addr().(*net.TCPAddr).Port
	cand, ok := probeUpstreamCandidate("127.0.0.1", socksPort, "Mock SOCKS5", 500*time.Millisecond)
	if !ok {
		t.Fatalf("expected mock SOCKS5 port %d to be detected", socksPort)
	}
	expectedSocks := fmt.Sprintf("socks5://127.0.0.1:%d", socksPort)
	if cand.URL != expectedSocks {
		t.Fatalf("expected %s, got %s", expectedSocks, cand.URL)
	}
	if socksAccepts.Load() != 1 {
		t.Fatalf("expected single TCP dial for SOCKS5 probe, got %d accepts", socksAccepts.Load())
	}

	// 2. Mock HTTP server replies non-SOCKS5 bytes -> falls back to http://.
	httpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen http mock: %v", err)
	}
	defer httpLn.Close()

	go func() {
		for {
			conn, err := httpLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var buf [3]byte
				_, _ = c.Read(buf[:])
				_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
			}(conn)
		}
	}()

	httpPort := httpLn.Addr().(*net.TCPAddr).Port
	httpCand, ok := probeUpstreamCandidate("127.0.0.1", httpPort, "Mock HTTP", 500*time.Millisecond)
	if !ok {
		t.Fatalf("expected mock HTTP port %d to be detected", httpPort)
	}
	expectedHTTP := fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	if httpCand.URL != expectedHTTP {
		t.Fatalf("expected %s, got %s", expectedHTTP, httpCand.URL)
	}
}

func TestGetLANIPCacheAndIsLocalInterfaceIP(t *testing.T) {
	ResetLANIPCache()
	first := GetLANIP()

	const workers = 24
	var wg sync.WaitGroup
	results := make([]string, workers)
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			results[idx] = GetLANIP()
		}(i)
	}
	wg.Wait()

	for i, got := range results {
		if got != first {
			t.Fatalf("goroutine %d saw LAN IP %q, want %q", i, got, first)
		}
	}

	if IsLocalInterfaceIP(nil) {
		t.Fatal("expected IsLocalInterfaceIP(nil) to be false")
	}
	if IsLocalInterfaceIP(net.ParseIP("203.0.113.99")) {
		t.Fatal("expected TEST-NET-3 IP not to be classified as local interface IP")
	}
	if first != "" && !IsLocalInterfaceIP(net.ParseIP(first)) {
		// Note: UDP fallback LAN IP should normally belong to a local interface too.
		t.Logf("LAN IP %s came from UDP routing fallback without matching interface list", first)
	}
}
