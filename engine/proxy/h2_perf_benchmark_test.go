package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gbf-proxy/cache"
	"gbf-proxy/config"
	"gbf-proxy/telemetry"
)

func TestSendNotModifiedResponse_ZeroAllocH1_AndContract(t *testing.T) {
	cfgMgr := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
	srv := &ProxyServer{cfgMgr: cfgMgr}

	item := &cache.CacheItem{
		Key:          "assets/1795000000/img/icon.png",
		ETag:         `"etag-304-fast"`,
		LastModified: "Wed, 21 Oct 2026 07:28:00 GMT",
		Size:         4096,
	}
	const assetPath = "/assets/1795000000/img/icon.png"

	var buf bytes.Buffer
	srv.sendNotModifiedResponse(&buf, item, assetPath, false)

	resp, err := http.ReadResponse(bufio.NewReader(&buf), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("ReadResponse 304: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("status = %d, want 304", resp.StatusCode)
	}
	if got := resp.Header.Get("ETag"); got != item.ETag {
		t.Fatalf("ETag = %q, want %q", got, item.ETag)
	}
	if got := resp.Header.Get("Last-Modified"); got != item.LastModified {
		t.Fatalf("Last-Modified = %q, want %q", got, item.LastModified)
	}
	if got := resp.Header.Get("Date"); got == "" {
		t.Fatal("expected non-empty RFC Date header on 304 response")
	}
	if got := resp.Header.Get("Content-Length"); got != "" {
		t.Fatalf("RFC 7230 violation: 304 must not include Content-Length, got %q", got)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want *", got)
	}
	if got := resp.Header.Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Fatalf("Cache-Control = %q, expected immutable", got)
	}

	if !raceDetectorEnabled {
		// testing.AllocsPerRun counts process-global runtime.MemStats.Mallocs.
		// Measure in an isolated subprocess of the test binary so background
		// goroutines from earlier network tests cannot cause false positives.
		if os.Getenv("GBF_ALLOC_ISOLATED") != "1" {
			exe, err := os.Executable()
			if err != nil {
				exe = os.Args[0]
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestSendNotModifiedResponse_ZeroAllocH1_AndContract$", "-test.count=1")
			cmd.Env = append(os.Environ(), "GBF_ALLOC_ISOLATED=1")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("isolated zero-alloc check failed: %v\n%s", err, out)
			}
			return
		}
		// Warm 1-second HTTP date cache before counting allocations.
		_ = fastHTTPDateString()
		allocs := testing.AllocsPerRun(100, func() {
			srv.sendNotModifiedResponse(io.Discard, item, assetPath, false)
		})
		if allocs != 0 {
			t.Fatalf("sendNotModifiedResponse H1 allocated %.1f allocs/op, want 0", allocs)
		}
	}
}

func TestFailoverManager_AtomicFastPathToggleRace(t *testing.T) {
	m := newFailoverManager()
	var wg sync.WaitGroup
	stop := make(chan struct{})

	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					r, tr := m.routeForRequest(true, time.Now())
					_ = m.isEnabled()
					_ = m.observe(r, tr, 10*time.Millisecond, nil, time.Now())
				}
			}
		}()
	}

	for i := 0; i < 40; i++ {
		m.configure(i%2 == 0, true, 2*time.Second, 2, 10*time.Second, true)
		time.Sleep(time.Millisecond)
	}
	close(stop)
	wg.Wait()
}

func TestGranularTelemetry_EndToEndH2_AndP0WriteNoReplay(t *testing.T) {
	pngData := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89tel")
	var postHits atomic.Int32

	srv, certMgr, _ := setupH2TestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/assets/1795000000/img/tel.png":
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("ETag", `"tel-etag"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(pngData)
		case "/rest/multiraid/normal_attack_result.json":
			postHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"damage":12345}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	client := newDownstreamProxyClient(t, srv.ListenerAddr(), certMgr, true)
	assetURL := "https://prd-game-a-granbluefantasy.akamaized.net/assets/1795000000/img/tel.png"
	apiURL := "https://game.granbluefantasy.jp/rest/multiraid/normal_attack_result.json"

	// 1. Static asset miss -> records AssetMissTTFB + Upstream stages.
	r1, err := client.Get(assetURL)
	if err != nil {
		t.Fatalf("GET miss failed: %v", err)
	}
	_, _ = io.ReadAll(r1.Body)
	_ = r1.Body.Close()
	if r1.Proto != "HTTP/2.0" || r1.StatusCode != http.StatusOK {
		t.Fatalf("unexpected miss resp: proto=%s status=%d", r1.Proto, r1.StatusCode)
	}

	// 2. Static asset RAM hit over H2 -> records RAMHitHistogram.
	r2, err := client.Get(assetURL)
	if err != nil {
		t.Fatalf("GET ram hit failed: %v", err)
	}
	_, _ = io.ReadAll(r2.Body)
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("unexpected ram hit status=%d", r2.StatusCode)
	}

	// 3. Conditional 304 hit over H2 -> records NotModifiedHits + NotModifiedHistogram.
	req304, _ := http.NewRequest(http.MethodGet, assetURL, nil)
	req304.Header.Set("If-None-Match", `"tel-etag"`)
	r3, err := client.Do(req304)
	if err != nil {
		t.Fatalf("GET 304 failed: %v", err)
	}
	b3, _ := io.ReadAll(r3.Body)
	_ = r3.Body.Close()
	if r3.StatusCode != http.StatusNotModified || len(b3) != 0 {
		t.Fatalf("unexpected 304 resp: status=%d bodyLen=%d", r3.StatusCode, len(b3))
	}

	// 4. Dynamic API POST write -> records APILatency, executes strictly once (P0 zero replay).
	r4, err := client.Post(apiURL, "application/json", strings.NewReader(`{"action":"attack"}`))
	if err != nil {
		t.Fatalf("POST api failed: %v", err)
	}
	_, _ = io.ReadAll(r4.Body)
	_ = r4.Body.Close()
	if r4.StatusCode != http.StatusOK || postHits.Load() != 1 {
		t.Fatalf("unexpected api resp: status=%d postHits=%d", r4.StatusCode, postHits.Load())
	}

	if got := srv.stats.AssetMissTTFBSnapshot().Samples; got < 1 {
		t.Errorf("expected AssetMissTTFB samples >= 1, got %d", got)
	}
	if got := srv.stats.APILatencySnapshot().Samples; got < 1 {
		t.Errorf("expected APILatency samples >= 1, got %d", got)
	}
	if got := srv.stats.UpstreamTTFBSnapshot().Samples; got < 1 {
		t.Errorf("expected UpstreamTTFB samples >= 1, got %d", got)
	}
	if got := srv.stats.RAMHitHistogramSnapshot().Samples; got < 1 {
		t.Errorf("expected RAMHitHistogram samples >= 1, got %d", got)
	}
	if got := srv.stats.NotModifiedHits.Load(); got != 1 {
		t.Errorf("expected NotModifiedHits == 1, got %d", got)
	}
	if got := srv.stats.NotModifiedHistogramSnapshot().Samples; got != 1 {
		t.Errorf("expected NotModifiedHistogram samples == 1, got %d", got)
	}
}

func TestDiskWarm_DeduplicationAndForeground304SizeCap(t *testing.T) {
	// 1. Direct deduplication check on diskWarmCh without worker race.
	stats := telemetry.NewStats()
	defer stats.Close()
	pe := &PrefetchEngine{
		srv:            &ProxyServer{stats: stats},
		diskWarmCh:     make(chan prefetchItem, 8),
		diskWarmQueued: make(map[string]struct{}, 8),
		stopChan:       make(chan struct{}),
	}
	for i := 0; i < 5; i++ {
		pe.EnqueueForegroundDiskWarm("prd-game-a-granbluefantasy.akamaized.net", "/assets/img/icon.png?v=1")
	}
	if got := len(pe.diskWarmCh); got != 1 {
		t.Fatalf("expected duplicate foreground 304 warms to coalesce to 1 queued item, got %d", got)
	}
	if got := stats.DiskWarmQueueDrops.Load(); got != 0 {
		t.Fatalf("expected 0 drops for deduplicated warm, got %d", got)
	}
	popped := <-pe.diskWarmCh
	pe.clearDiskWarmQueued(popped.host, popped.path)
	pe.EnqueueForegroundDiskWarm("prd-game-a-granbluefantasy.akamaized.net", "/assets/img/icon.png")
	if got := len(pe.diskWarmCh); got != 1 {
		t.Fatalf("expected re-enqueue to succeed after dequeue cleared dedup map, got len=%d", got)
	}

	// 2. End-to-end 304 size cap: > 64 KiB asset stays out of RAM SLRU on 304 to avoid scan pollution.
	tempDir := t.TempDir()
	cfgMgr := config.NewManager(filepath.Join(tempDir, "config.json"))
	_ = cfgMgr.Update(func(c *config.Config) {
		c.EnableRAMCache = true
		c.EnablePrefetch = false
	})
	cacheMgr := cache.NewManager(tempDir, 16)
	defer cacheMgr.Close()
	stats2 := telemetry.NewStats()
	defer stats2.Close()

	srv := &ProxyServer{cfgMgr: cfgMgr, cacheMgr: cacheMgr, stats: stats2}
	livePE := newPrefetchEngine(srv)
	srv.prefetch = livePE
	defer func() {
		livePE.Stop()
		livePE.WaitTimeout(2 * time.Second)
	}()

	const targetHost = "prd-game-a-granbluefantasy.akamaized.net"
	const bigPath = "/assets/1795000000/img/big_sprite_304.png"
	bigPNG := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), bytes.Repeat([]byte{0x33}, 96*1024)...)
	if !cacheMgr.Save(bigPath, map[string]string{"content-type": "image/png", "etag": `"big-304"`}, bigPNG) {
		t.Fatal("save bigPNG failed")
	}
	cacheMgr.ClearRAM()

	req, _ := http.NewRequest(http.MethodGet, "https://"+targetHost+bigPath, nil)
	req.RequestURI = bigPath
	req.Header.Set("If-None-Match", `"big-304"`)
	var out bytes.Buffer
	srv.handleDecryptedRequest(&out, req, targetHost)
	if !strings.HasPrefix(out.String(), "HTTP/1.1 304 Not Modified\r\n") {
		t.Fatalf("expected 304 response, got:\n%s", out.String())
	}
	time.Sleep(80 * time.Millisecond)
	if cacheMgr.IsInRAMWithNamespace("gbf", bigPath) {
		t.Fatal("expected >64KiB asset hit by 304 NOT to pollute RAM SLRU Probation")
	}
}

func BenchmarkSendNotModifiedResponseFast(b *testing.B) {
	srv := newBenchmarkSerializationServer(b)
	item := &cache.CacheItem{
		Key:          "assets/1795000000/img/icon.png",
		ETag:         `"bench-304-etag"`,
		LastModified: "Wed, 21 Oct 2026 07:28:00 GMT",
		Size:         4096,
	}
	const assetPath = "/assets/1795000000/img/icon.png"

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		srv.sendNotModifiedResponse(io.Discard, item, assetPath, false)
	}
}

func BenchmarkFailoverDisabledFastPath(b *testing.B) {
	m := newFailoverManager()
	now := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			r, tr := m.routeForRequest(true, now)
			_ = m.isEnabled()
			_ = m.observe(r, tr, 5*time.Millisecond, nil, now)
		}
	})
}

func BenchmarkDownstreamH2_RAMHit_Parallel(b *testing.B) {
	payload := benchCachedAssetPayload(16 * 1024)
	srv, certMgr, _ := setupH2TestProxy(b, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))

	const numAssets = 16
	urls := make([]string, numAssets)
	for i := 0; i < numAssets; i++ {
		p := fmt.Sprintf("/assets/1795000000/js/h2_hot_%d.js", i)
		urls[i] = "https://prd-game-a-granbluefantasy.akamaized.net" + p
		if _, ok := srv.cacheMgr.SaveRAM(p, map[string]string{
			"content-type": "application/javascript",
			"etag":         fmt.Sprintf(`"h2-etag-%d"`, i),
		}, payload); !ok {
			b.Fatalf("seed RAM failed for %s", p)
		}
	}

	client := newDownstreamProxyClient(b, srv.ListenerAddr(), certMgr, true)
	// Warm the single multiplexed H2 TLS connection before timing.
	warmResp, err := client.Get(urls[0])
	if err != nil {
		b.Fatalf("H2 warmup GET failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, warmResp.Body)
	_ = warmResp.Body.Close()
	if warmResp.Proto != "HTTP/2.0" {
		b.Fatalf("expected HTTP/2.0 downstream connection, got %s", warmResp.Proto)
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()

	var counter atomic.Uint64
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			idx := counter.Add(1) % numAssets
			resp, err := client.Get(urls[idx])
			if err != nil {
				b.Errorf("H2 RAM GET failed: %v", err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				b.Errorf("expected 200, got %d", resp.StatusCode)
				return
			}
		}
	})
}

func BenchmarkDownstreamH2_NotModified304_Parallel(b *testing.B) {
	payload := benchCachedAssetPayload(8 * 1024)
	copy(payload, []byte("\x89PNG\r\n\x1a\n"))
	srv, certMgr, _ := setupH2TestProxy(b, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))

	const p = "/assets/1795000000/img/h2_304.png"
	const etag = `"h2-304-etag"`
	assetURL := "https://prd-game-a-granbluefantasy.akamaized.net" + p
	if _, ok := srv.cacheMgr.SaveRAM(p, map[string]string{
		"content-type": "image/png",
		"etag":         etag,
	}, payload); !ok {
		b.Fatal("seed RAM failed")
	}

	client := newDownstreamProxyClient(b, srv.ListenerAddr(), certMgr, true)
	warmReq, _ := http.NewRequest(http.MethodGet, assetURL, nil)
	warmReq.Header.Set("If-None-Match", etag)
	warmResp, err := client.Do(warmReq)
	if err != nil {
		b.Fatalf("H2 304 warmup failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, warmResp.Body)
	_ = warmResp.Body.Close()
	if warmResp.Proto != "HTTP/2.0" || warmResp.StatusCode != http.StatusNotModified {
		b.Fatalf("expected HTTP/2.0 304, got proto=%s status=%d", warmResp.Proto, warmResp.StatusCode)
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req, _ := http.NewRequest(http.MethodGet, assetURL, nil)
			req.Header.Set("If-None-Match", etag)
			resp, err := client.Do(req)
			if err != nil {
				b.Errorf("H2 304 GET failed: %v", err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNotModified {
				b.Errorf("expected 304, got %d", resp.StatusCode)
				return
			}
		}
	})
}
