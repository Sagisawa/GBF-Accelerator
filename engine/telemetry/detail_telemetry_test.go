package telemetry

import (
	"sync"
	"testing"
	"time"
)

func TestLatencyHistogram_BucketsAndConcurrentSafety(t *testing.T) {
	var h LatencyHistogram

	samples := []time.Duration{
		50 * time.Microsecond,    // <=0.1ms
		300 * time.Microsecond,   // <=0.5ms
		800 * time.Microsecond,   // <=1ms
		1500 * time.Microsecond,  // <=2ms
		4 * time.Millisecond,     // <=5ms
		8 * time.Millisecond,     // <=10ms
		25 * time.Millisecond,    // <=50ms
		120 * time.Millisecond,   // >50ms
	}
	for _, d := range samples {
		h.Observe(d)
	}

	snap := h.Snapshot()
	if snap.Samples != int64(len(samples)) {
		t.Fatalf("Samples = %d, want %d", snap.Samples, len(samples))
	}
	if snap.MaxMs < 119.9 || snap.MaxMs > 120.1 {
		t.Fatalf("MaxMs = %v, want ~120", snap.MaxMs)
	}
	for _, label := range histBucketLabels {
		if snap.Buckets[label] != 1 {
			t.Fatalf("bucket %q count = %d, want 1", label, snap.Buckets[label])
		}
	}

	allocs := testing.AllocsPerRun(100, func() {
		h.Observe(250 * time.Microsecond)
	})
	if allocs != 0 {
		t.Fatalf("LatencyHistogram.Observe allocated %.1f allocs/op, want 0", allocs)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				h.Observe(time.Duration((id+1)*100+i) * time.Microsecond)
			}
		}(g)
	}
	wg.Wait()
	if got := h.Snapshot().Samples; got < int64(len(samples)+8*200) {
		t.Fatalf("concurrent histogram samples = %d, expected >= %d", got, len(samples)+8*200)
	}
}

func TestDetailTelemetryRingsAndCounters(t *testing.T) {
	s := NewStats()
	defer s.Close()

	s.IncRAMBoostHit()
	s.IncRAMHit()
	s.IncNotModifiedHit()
	s.IncDiskWarmSuccess()
	s.IncPrefetchQueueDrop()
	s.IncDiscoveryQueueDrop()
	s.IncDiskWarmQueueDrop()

	if s.RAMHits.Load() != 2 || s.RAMBoostHits.Load() != 1 || s.TotalHits.Load() != 2 {
		t.Fatalf("unexpected hit counters: total=%d ram=%d boost=%d",
			s.TotalHits.Load(), s.RAMHits.Load(), s.RAMBoostHits.Load())
	}
	if s.NotModifiedHits.Load() != 1 || s.DiskWarmSuccesses.Load() != 1 {
		t.Fatalf("unexpected 304/diskwarm counters: 304=%d warm=%d",
			s.NotModifiedHits.Load(), s.DiskWarmSuccesses.Load())
	}
	if s.PrefetchQueueDrops.Load() != 1 || s.DiscoveryQueueDrops.Load() != 1 || s.DiskWarmQueueDrops.Load() != 1 {
		t.Fatalf("unexpected drop counters: pf=%d disc=%d warm=%d",
			s.PrefetchQueueDrops.Load(), s.DiscoveryQueueDrops.Load(), s.DiskWarmQueueDrops.Load())
	}

	s.RecordAPILatency(42500 * time.Microsecond)
	s.RecordAssetMissTTFB(18200 * time.Microsecond)
	s.RecordUpstreamDNS(3500 * time.Microsecond)
	s.RecordUpstreamConnect(12400 * time.Microsecond)
	s.RecordUpstreamTLS(21600 * time.Microsecond)
	s.RecordUpstreamTTFB(31000 * time.Microsecond)
	s.RecordRAMHitLatency(80 * time.Microsecond)
	s.RecordDiskHitLatency(1200 * time.Microsecond)
	s.RecordNotModifiedLatency(60 * time.Microsecond)

	if api := s.APILatencySnapshot(); api.Samples != 1 || api.P50 < 42.4 || api.P50 > 42.6 {
		t.Fatalf("unexpected APILatencySnapshot: %+v", api)
	}
	if miss := s.AssetMissTTFBSnapshot(); miss.Samples != 1 || miss.P50 < 18.1 || miss.P50 > 18.3 {
		t.Fatalf("unexpected AssetMissTTFBSnapshot: %+v", miss)
	}
	if dns := s.UpstreamDNSSnapshot(); dns.Samples != 1 || dns.P50 < 3.4 || dns.P50 > 3.6 {
		t.Fatalf("unexpected UpstreamDNSSnapshot: %+v", dns)
	}
	if conn := s.UpstreamConnectSnapshot(); conn.Samples != 1 || conn.P50 < 12.3 || conn.P50 > 12.5 {
		t.Fatalf("unexpected UpstreamConnectSnapshot: %+v", conn)
	}
	if tls := s.UpstreamTLSSnapshot(); tls.Samples != 1 || tls.P50 < 21.5 || tls.P50 > 21.7 {
		t.Fatalf("unexpected UpstreamTLSSnapshot: %+v", tls)
	}
	if ttfb := s.UpstreamTTFBSnapshot(); ttfb.Samples != 1 || ttfb.P50 < 30.9 || ttfb.P50 > 31.1 {
		t.Fatalf("unexpected UpstreamTTFBSnapshot: %+v", ttfb)
	}
	if ram := s.RAMHitHistogramSnapshot(); ram.Samples != 1 || ram.Buckets["<=0.1ms"] != 1 {
		t.Fatalf("unexpected RAMHitHistogramSnapshot: %+v", ram)
	}
	if disk := s.DiskHitHistogramSnapshot(); disk.Samples != 1 || disk.Buckets["<=2ms"] != 1 {
		t.Fatalf("unexpected DiskHitHistogramSnapshot: %+v", disk)
	}
	if nm := s.NotModifiedHistogramSnapshot(); nm.Samples != 1 || nm.Buckets["<=0.1ms"] != 1 {
		t.Fatalf("unexpected NotModifiedHistogramSnapshot: %+v", nm)
	}

	// Verify LogDrops increments on full channel without blocking.
	congested := &Stats{logChan: make(chan LogEntry, 1)}
	congested.logChan <- LogEntry{Level: "INFO", Msg: "occupied"}
	congested.Log("INFO", "dropped")
	if got := congested.LogDrops.Load(); got != 1 {
		t.Fatalf("LogDrops = %d, want 1", got)
	}
}
