package telemetry

import (
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// latencySampleCap bounds the in-memory ring buffer of upstream request latencies.
// Only the most recent samples are kept for percentile computation; this keeps the
// proxy datapath memory footprint constant regardless of total request volume.
const (
	latencySampleCap       = 512
	detailLatencySampleCap = 256
)

type cachedLogTime struct {
	sec int64
	str string
}

var logTimeCache atomic.Pointer[cachedLogTime]

func fastLogTimeString() string {
	now := time.Now()
	sec := now.Unix()
	if cur := logTimeCache.Load(); cur != nil && cur.sec == sec {
		return cur.str
	}
	s := now.Format("15:04:05")
	logTimeCache.Store(&cachedLogTime{sec: sec, str: s})
	return s
}

type latencyRing struct {
	mu    sync.Mutex
	cap   int
	buf   []float64
	idx   int
	count int
}

func (r *latencyRing) Record(ms float64) {
	if ms < 0 {
		ms = 0
	}
	r.mu.Lock()
	if r.buf == nil {
		c := r.cap
		if c <= 0 {
			c = detailLatencySampleCap
		}
		r.buf = make([]float64, c)
	}
	r.buf[r.idx] = ms
	r.idx = (r.idx + 1) % len(r.buf)
	if r.count < len(r.buf) {
		r.count++
	}
	r.mu.Unlock()
}

func (r *latencyRing) Snapshot() LatencyPercentiles {
	r.mu.Lock()
	n := r.count
	if n == 0 {
		r.mu.Unlock()
		return LatencyPercentiles{}
	}
	data := make([]float64, n)
	copy(data, r.buf[:n])
	r.mu.Unlock()
	return computePercentiles(data)
}

func computePercentiles(data []float64) LatencyPercentiles {
	n := len(data)
	if n == 0 {
		return LatencyPercentiles{}
	}
	sort.Float64s(data)
	var sum float64
	for _, v := range data {
		sum += v
	}
	pick := func(q float64) float64 {
		if n == 1 {
			return data[0]
		}
		idx := int(q*float64(n-1) + 0.5)
		if idx < 0 {
			idx = 0
		}
		if idx >= n {
			idx = n - 1
		}
		return data[idx]
	}
	return LatencyPercentiles{
		P50:     pick(0.50),
		P95:     pick(0.95),
		P99:     pick(0.99),
		Avg:     sum / float64(n),
		Min:     data[0],
		Max:     data[n-1],
		Samples: n,
	}
}

// histUpperBoundsUS defines the 7 finite upper bounds (in microseconds) for the
// lock-free local latency histogram; bucket 7 captures samples > 50 ms.
var histUpperBoundsUS = [7]int64{100, 500, 1000, 2000, 5000, 10000, 50000}
var histUpperBoundsMS = [7]float64{0.1, 0.5, 1.0, 2.0, 5.0, 10.0, 50.0}
var histBucketLabels = [8]string{"<=0.1ms", "<=0.5ms", "<=1ms", "<=2ms", "<=5ms", "<=10ms", "<=50ms", ">50ms"}

// LatencyHistogram is a lock-free, zero-allocation fixed-bucket latency recorder
// designed for ultra-hot local cache paths (RAM, Disk, 304) where taking a global
// mutex would introduce contention.
type LatencyHistogram struct {
	buckets     [8]atomic.Int64
	totalMicros atomic.Int64
	maxMicros   atomic.Int64
}

// HistogramSnapshot summarizes a LatencyHistogram at a point in time.
type HistogramSnapshot struct {
	Samples  int64            `json:"samples"`
	AvgMs    float64          `json:"avg_ms"`
	MaxMs    float64          `json:"max_ms"`
	EstP50Ms float64          `json:"est_p50_ms"`
	EstP95Ms float64          `json:"est_p95_ms"`
	EstP99Ms float64          `json:"est_p99_ms"`
	Buckets  map[string]int64 `json:"buckets"`
}

func (h *LatencyHistogram) Observe(d time.Duration) {
	us := d.Microseconds()
	if us < 0 {
		us = 0
	}
	idx := 7
	for i, bound := range histUpperBoundsUS {
		if us <= bound {
			idx = i
			break
		}
	}
	h.totalMicros.Add(us)
	for {
		cur := h.maxMicros.Load()
		if us <= cur {
			break
		}
		if h.maxMicros.CompareAndSwap(cur, us) {
			break
		}
	}
	h.buckets[idx].Add(1)
}

func (h *LatencyHistogram) Snapshot() HistogramSnapshot {
	var counts [8]int64
	var total int64
	for i := range counts {
		counts[i] = h.buckets[i].Load()
		total += counts[i]
	}
	bucketsMap := make(map[string]int64, len(histBucketLabels))
	for i, label := range histBucketLabels {
		bucketsMap[label] = counts[i]
	}
	if total == 0 {
		return HistogramSnapshot{Buckets: bucketsMap}
	}
	maxMs := float64(h.maxMicros.Load()) / 1000.0
	avgMs := float64(h.totalMicros.Load()) / float64(total) / 1000.0
	if maxMs > 0 && avgMs > maxMs {
		avgMs = maxMs
	}
	pickBucket := func(q float64) float64 {
		target := int64(float64(total-1)*q) + 1
		var acc int64
		for i, c := range counts {
			acc += c
			if acc >= target {
				if i < len(histUpperBoundsMS) {
					return histUpperBoundsMS[i]
				}
				return maxMs
			}
		}
		return maxMs
	}
	return HistogramSnapshot{
		Samples:  total,
		AvgMs:    avgMs,
		MaxMs:    maxMs,
		EstP50Ms: pickBucket(0.50),
		EstP95Ms: pickBucket(0.95),
		EstP99Ms: pickBucket(0.99),
		Buckets:  bucketsMap,
	}
}

// LatencyPercentiles summarizes the recently observed upstream request latencies.
// All values are in milliseconds. Samples is the number of data points used.
type LatencyPercentiles struct {
	P50     float64
	P95     float64
	P99     float64
	Avg     float64
	Min     float64
	Max     float64
	Samples int
}

type LogEntry struct {
	Time  string `json:"time"`
	Level string `json:"level"`
	Msg   string `json:"msg"`
}

const (
	maxLogEntries           = 1000
	prefetchSavedShardCount = 16
)

type prefetchSavedShard struct {
	mu    sync.RWMutex
	count atomic.Int32
	items map[string]struct{}
}

func prefetchHash(key string) uint32 {
	var hash uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		hash ^= uint32(key[i])
		hash *= 16777619
	}
	return hash
}

type Stats struct {
	StartTime              time.Time
	TotalAPIs              atomic.Int64
	TotalAssets            atomic.Int64
	TotalHits              atomic.Int64
	RAMHits                atomic.Int64
	RAMBoostHits           atomic.Int64
	DiskHits               atomic.Int64
	NotModifiedHits        atomic.Int64
	CacheMisses            atomic.Int64
	PrefetchRequests       atomic.Int64
	PrefetchSuccesses      atomic.Int64
	PrefetchReused         atomic.Int64
	DiskWarmSuccesses      atomic.Int64
	PrefetchQueueDrops     atomic.Int64
	DiscoveryQueueDrops    atomic.Int64
	DiskWarmQueueDrops     atomic.Int64
	LogDrops               atomic.Int64
	APIRetries             atomic.Int64
	ActiveAPICount         atomic.Int32
	ActiveForegroundAssets atomic.Int32
	LastError              string

	// Real connection-pool behaviour, fed from httptrace.GotConn hooks.
	ReusedConns atomic.Int64
	NewConns    atomic.Int64
	ProtoH1     atomic.Int64
	ProtoH2     atomic.Int64

	mu                   sync.RWMutex
	logBuf               []LogEntry
	logIdx               int
	logCount             int
	subMu                sync.RWMutex
	subscribers          []chan LogEntry
	prefetchTrackedCount atomic.Int64
	prefetchShards       [prefetchSavedShardCount]prefetchSavedShard
	logChan              chan LogEntry

	idleMu      sync.Mutex
	idleWaiters atomic.Int32
	idleChan    chan struct{}
	closedChan  chan struct{}
	closed      bool

	// Fixed-capacity ring buffer of upstream request latencies (milliseconds).
	latMu    sync.Mutex
	latBuf   []float64
	latIdx   int
	latCount int

	// Granular per-path & per-stage telemetry (additive; exposed via /api/telemetry/detail).
	apiLatRing          latencyRing
	assetMissTTFBRing   latencyRing
	upstreamDNSRing     latencyRing
	upstreamConnectRing latencyRing
	upstreamTLSRing     latencyRing
	upstreamTTFBRing    latencyRing
	ramHitHist          LatencyHistogram
	diskHitHist         LatencyHistogram
	notModifiedHist     LatencyHistogram

	closeOnce sync.Once
}

var GlobalStats = NewStats()

func NewStats() *Stats {
	s := &Stats{
		StartTime:   time.Now(),
		logBuf:      make([]LogEntry, maxLogEntries),
		subscribers: make([]chan LogEntry, 0),
		logChan:     make(chan LogEntry, 1024),
		closedChan:  make(chan struct{}),
	}
	for i := range s.prefetchShards {
		s.prefetchShards[i].items = make(map[string]struct{}, 64)
	}
	go s.logWorker()
	return s
}

func (s *Stats) IncAPI() {
	s.TotalAPIs.Add(1)
}

func (s *Stats) IncAsset() {
	s.TotalAssets.Add(1)
}

func (s *Stats) IncRAMHit() {
	s.TotalHits.Add(1)
	s.RAMHits.Add(1)
}

func (s *Stats) IncRAMBoostHit() {
	s.TotalHits.Add(1)
	s.RAMHits.Add(1)
	s.RAMBoostHits.Add(1)
}

func (s *Stats) IncDiskHit() {
	s.TotalHits.Add(1)
	s.DiskHits.Add(1)
}

func (s *Stats) IncNotModifiedHit() {
	s.NotModifiedHits.Add(1)
}

func (s *Stats) IncDiskWarmSuccess() {
	s.DiskWarmSuccesses.Add(1)
}

func (s *Stats) IncPrefetchQueueDrop() {
	s.PrefetchQueueDrops.Add(1)
}

func (s *Stats) IncDiscoveryQueueDrop() {
	s.DiscoveryQueueDrops.Add(1)
}

func (s *Stats) IncDiskWarmQueueDrop() {
	s.DiskWarmQueueDrops.Add(1)
}

func (s *Stats) RecordRAMHitLatency(d time.Duration) {
	s.ramHitHist.Observe(d)
}

func (s *Stats) RecordDiskHitLatency(d time.Duration) {
	s.diskHitHist.Observe(d)
}

func (s *Stats) RecordNotModifiedLatency(d time.Duration) {
	s.notModifiedHist.Observe(d)
}

func (s *Stats) RecordAPILatency(d time.Duration) {
	s.apiLatRing.Record(float64(d) / float64(time.Millisecond))
}

func (s *Stats) RecordAssetMissTTFB(d time.Duration) {
	s.assetMissTTFBRing.Record(float64(d) / float64(time.Millisecond))
}

func (s *Stats) RecordUpstreamDNS(d time.Duration) {
	s.upstreamDNSRing.Record(float64(d) / float64(time.Millisecond))
}

func (s *Stats) RecordUpstreamConnect(d time.Duration) {
	s.upstreamConnectRing.Record(float64(d) / float64(time.Millisecond))
}

func (s *Stats) RecordUpstreamTLS(d time.Duration) {
	s.upstreamTLSRing.Record(float64(d) / float64(time.Millisecond))
}

func (s *Stats) RecordUpstreamTTFB(d time.Duration) {
	s.upstreamTTFBRing.Record(float64(d) / float64(time.Millisecond))
}

func (s *Stats) APILatencySnapshot() LatencyPercentiles       { return s.apiLatRing.Snapshot() }
func (s *Stats) AssetMissTTFBSnapshot() LatencyPercentiles    { return s.assetMissTTFBRing.Snapshot() }
func (s *Stats) UpstreamDNSSnapshot() LatencyPercentiles      { return s.upstreamDNSRing.Snapshot() }
func (s *Stats) UpstreamConnectSnapshot() LatencyPercentiles  { return s.upstreamConnectRing.Snapshot() }
func (s *Stats) UpstreamTLSSnapshot() LatencyPercentiles      { return s.upstreamTLSRing.Snapshot() }
func (s *Stats) UpstreamTTFBSnapshot() LatencyPercentiles     { return s.upstreamTTFBRing.Snapshot() }
func (s *Stats) RAMHitHistogramSnapshot() HistogramSnapshot   { return s.ramHitHist.Snapshot() }
func (s *Stats) DiskHitHistogramSnapshot() HistogramSnapshot  { return s.diskHitHist.Snapshot() }
func (s *Stats) NotModifiedHistogramSnapshot() HistogramSnapshot { return s.notModifiedHist.Snapshot() }

func (s *Stats) IncMiss() {
	s.CacheMisses.Add(1)
}

func (s *Stats) IncAPIRetry() {
	s.APIRetries.Add(1)
}

func (s *Stats) AddActiveAPI(delta int32) {
	s.ActiveAPICount.Add(delta)
	if delta < 0 && s.IsForegroundIdle() {
		s.NotifyForegroundIdle()
	}
}

func (s *Stats) AddActiveFG(delta int32) {
	s.ActiveForegroundAssets.Add(delta)
	if delta < 0 && s.IsForegroundIdle() {
		s.NotifyForegroundIdle()
	}
}

func (s *Stats) IsForegroundIdle() bool {
	return s.ActiveAPICount.Load() <= 0 && s.ActiveForegroundAssets.Load() <= 0
}

func (s *Stats) NotifyForegroundIdle() {
	if s.idleWaiters.Load() <= 0 || !s.IsForegroundIdle() {
		return
	}
	s.idleMu.Lock()
	if !s.closed && s.IsForegroundIdle() && s.idleChan != nil {
		close(s.idleChan)
		s.idleChan = nil
	}
	s.idleMu.Unlock()
}

func (s *Stats) WaitForegroundIdle(stopChan <-chan struct{}) bool {
	if s.IsForegroundIdle() {
		return true
	}
	s.idleWaiters.Add(1)
	defer s.idleWaiters.Add(-1)

	for !s.IsForegroundIdle() {
		s.idleMu.Lock()
		if s.closed {
			s.idleMu.Unlock()
			return false
		}
		if s.IsForegroundIdle() {
			s.idleMu.Unlock()
			return true
		}
		if s.closedChan == nil {
			s.closedChan = make(chan struct{})
		}
		closedCh := s.closedChan
		if s.idleChan == nil {
			s.idleChan = make(chan struct{})
		}
		idleCh := s.idleChan
		s.idleMu.Unlock()

		select {
		case <-stopChan:
			return false
		case <-closedCh:
			return false
		case <-idleCh:
		}
	}
	return true
}

func (s *Stats) IncPrefetchRequest() {
	s.PrefetchRequests.Add(1)
}

func (s *Stats) IncPrefetchSuccess() {
	s.PrefetchSuccesses.Add(1)
}

func (s *Stats) IncPrefetchReused() {
	s.PrefetchReused.Add(1)
}

func (s *Stats) MarkPrefetchSaved(path string) {
	idx := int(prefetchHash(path) & (prefetchSavedShardCount - 1))
	shard := &s.prefetchShards[idx]
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if _, exists := shard.items[path]; !exists {
		shard.items[path] = struct{}{}
		shard.count.Add(1)
		s.prefetchTrackedCount.Add(1)
	}
	if len(shard.items) > 128 {
		for k := range shard.items {
			delete(shard.items, k)
			shard.count.Add(-1)
			s.prefetchTrackedCount.Add(-1)
			if len(shard.items) <= 96 {
				break
			}
		}
	}
}

func (s *Stats) CheckAndRecordPrefetchReused(path string) {
	if s.prefetchTrackedCount.Load() == 0 {
		return
	}
	idx := int(prefetchHash(path) & (prefetchSavedShardCount - 1))
	shard := &s.prefetchShards[idx]
	if shard.count.Load() == 0 {
		return
	}
	shard.mu.RLock()
	_, ok := shard.items[path]
	shard.mu.RUnlock()
	if !ok {
		return
	}
	shard.mu.Lock()
	_, ok = shard.items[path]
	if ok {
		delete(shard.items, path)
		shard.count.Add(-1)
		s.prefetchTrackedCount.Add(-1)
	}
	shard.mu.Unlock()
	if ok {
		s.PrefetchReused.Add(1)
	}
}

func (s *Stats) Log(level, msg string) {
	entry := LogEntry{
		Time:  fastLogTimeString(),
		Level: level,
		Msg:   msg,
	}
	// Guard against send-on-closed-channel during shutdown: recover and drop.
	defer func() { _ = recover() }()
	select {
	case s.logChan <- entry:
	default:
		// Drop log entry when queue is congested to protect proxy datapath latency
		s.LogDrops.Add(1)
	}
}

func (s *Stats) logWorker() {
	for entry := range s.logChan {
		s.mu.Lock()
		if s.logBuf == nil {
			s.logBuf = make([]LogEntry, maxLogEntries)
		}
		s.logBuf[s.logIdx] = entry
		s.logIdx = (s.logIdx + 1) % maxLogEntries
		if s.logCount < maxLogEntries {
			s.logCount++
		}
		s.mu.Unlock()

		// Fan-out to SSE subscribers
		s.subMu.RLock()
		for _, ch := range s.subscribers {
			select {
			case ch <- entry:
			default:
			}
		}
		s.subMu.RUnlock()
	}
}

// Close shuts down the background log worker, allowing its goroutine to exit.
// It is idempotent and safe to call during process shutdown. The global
// telemetry.GlobalStats instance is process-lifetime and is not closed.
func (s *Stats) Close() {
	s.closeOnce.Do(func() {
		close(s.logChan)
		s.idleMu.Lock()
		s.closed = true
		if s.closedChan != nil {
			select {
			case <-s.closedChan:
			default:
				close(s.closedChan)
			}
		}
		if s.idleChan != nil {
			select {
			case <-s.idleChan:
			default:
				close(s.idleChan)
			}
			s.idleChan = nil
		}
		s.idleMu.Unlock()
	})
}

func (s *Stats) SubscribeLogs() (chan LogEntry, func()) {
	ch := make(chan LogEntry, 100)
	s.subMu.Lock()
	s.subscribers = append(s.subscribers, ch)
	s.subMu.Unlock()

	unsubscribe := func() {
		s.subMu.Lock()
		defer s.subMu.Unlock()
		for i, sub := range s.subscribers {
			if sub == ch {
				s.subscribers = append(s.subscribers[:i], s.subscribers[i+1:]...)
				close(ch)
				break
			}
		}
	}
	return ch, unsubscribe
}

func (s *Stats) GetLogs() []LogEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := s.logCount
	if n == 0 {
		return []LogEntry{}
	}
	res := make([]LogEntry, n)
	if n < maxLogEntries {
		copy(res, s.logBuf[:n])
	} else {
		tail := copy(res, s.logBuf[s.logIdx:])
		copy(res[tail:], s.logBuf[:s.logIdx])
	}
	return res
}

func (s *Stats) RequestsMap() map[string]interface{} {
	return map[string]interface{}{
		"total_apis":        s.TotalAPIs.Load(),
		"total_assets":      s.TotalAssets.Load(),
		"total_hits":        s.TotalHits.Load(),
		"ram_hits":          s.RAMHits.Load(),
		"disk_hits":         s.DiskHits.Load(),
		"cache_misses":      s.CacheMisses.Load(),
		"prefetch_requests": s.PrefetchRequests.Load(),
		"prefetch_reused":   s.PrefetchReused.Load(),
		"api_retries":       s.APIRetries.Load(),
	}
}

// RecordConnReuse records whether an upstream connection acquisition (observed via
// an httptrace.GotConn hook) came from the keep-alive pool or was newly dialed.
func (s *Stats) RecordConnReuse(reused bool) {
	if reused {
		s.ReusedConns.Add(1)
	} else {
		s.NewConns.Add(1)
	}
}

// RecordProtocol records the negotiated application protocol of an upstream response
// (resp.Proto), e.g. "HTTP/1.1" or "HTTP/2.0".
func (s *Stats) RecordProtocol(proto string) {
	if strings.HasPrefix(proto, "HTTP/2") {
		s.ProtoH2.Add(1)
	} else {
		s.ProtoH1.Add(1)
	}
}

// RecordLatency appends one upstream request latency (milliseconds) to the ring buffer.
func (s *Stats) RecordLatency(ms float64) {
	if ms < 0 {
		ms = 0
	}
	s.latMu.Lock()
	if s.latBuf == nil {
		s.latBuf = make([]float64, latencySampleCap)
	}
	s.latBuf[s.latIdx] = ms
	s.latIdx = (s.latIdx + 1) % latencySampleCap
	if s.latCount < latencySampleCap {
		s.latCount++
	}
	s.latMu.Unlock()
}

// LatencySnapshot returns percentile statistics over the most recent samples.
func (s *Stats) LatencySnapshot() LatencyPercentiles {
	s.latMu.Lock()
	n := s.latCount
	if n == 0 {
		s.latMu.Unlock()
		return LatencyPercentiles{}
	}
	data := make([]float64, n)
	copy(data, s.latBuf[:n])
	s.latMu.Unlock()

	return computePercentiles(data)
}
