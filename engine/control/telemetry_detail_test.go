package control

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"gbf-proxy/cache"
	"gbf-proxy/config"
	"gbf-proxy/telemetry"
)

func TestTelemetryDetailEndpoint_SchemaAndValues(t *testing.T) {
	tempDir := t.TempDir()
	cfgMgr := config.NewManager(filepath.Join(tempDir, "config.json"))
	cacheMgr := cache.NewManager(tempDir, 16)
	defer cacheMgr.Close()
	stats := telemetry.NewStats()
	defer stats.Close()

	stats.IncRAMBoostHit()
	stats.IncRAMHit()
	stats.IncDiskHit()
	stats.IncNotModifiedHit()
	stats.IncDiskWarmSuccess()
	stats.IncPrefetchQueueDrop()
	stats.RecordAPILatency(55 * time.Millisecond)
	stats.RecordAssetMissTTFB(22 * time.Millisecond)
	stats.RecordUpstreamDNS(3 * time.Millisecond)
	stats.RecordUpstreamConnect(9 * time.Millisecond)
	stats.RecordUpstreamTLS(15 * time.Millisecond)
	stats.RecordUpstreamTTFB(21 * time.Millisecond)
	stats.RecordRAMHitLatency(70 * time.Microsecond)
	stats.RecordDiskHitLatency(1800 * time.Microsecond)
	stats.RecordNotModifiedLatency(90 * time.Microsecond)

	ctrl := NewControlServer(cfgMgr, nil, cacheMgr, nil, stats)

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8125/api/telemetry/detail", nil)
	req.Host = "127.0.0.1:8125"
	req.RemoteAddr = "127.0.0.1:54321"
	w := httptest.NewRecorder()
	ctrl.handleRoute(w, req)

	// P0: Control Plane /api/telemetry/detail must reject non-loopback LAN clients.
	lanReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8125/api/telemetry/detail", nil)
	lanReq.Host = "127.0.0.1:8125"
	lanReq.RemoteAddr = "192.168.1.50:54321"
	wLAN := httptest.NewRecorder()
	ctrl.handleRoute(wLAN, lanReq)
	if wLAN.Code != http.StatusForbidden {
		t.Fatalf("LAN GET /api/telemetry/detail status = %d, want 403", wLAN.Code)
	}

	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/telemetry/detail status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}

	var resp struct {
		OK     bool `json:"ok"`
		Detail struct {
			Enabled bool `json:"enabled"`
			Paths   struct {
				API            map[string]interface{} `json:"api"`
				AssetMissTTFB  map[string]interface{} `json:"asset_miss_ttfb"`
				RAMHit         map[string]interface{} `json:"ram_hit"`
				DiskHit        map[string]interface{} `json:"disk_hit"`
				NotModified304 map[string]interface{} `json:"not_modified_304"`
			} `json:"paths"`
			UpstreamStages struct {
				DNS     map[string]interface{} `json:"dns"`
				Connect map[string]interface{} `json:"connect"`
				TLS     map[string]interface{} `json:"tls"`
				TTFB    map[string]interface{} `json:"ttfb"`
			} `json:"upstream_stages"`
			CacheBreakdown map[string]float64 `json:"cache_breakdown"`
			Queues         map[string]float64 `json:"queues"`
			Runtime        map[string]float64 `json:"runtime"`
		} `json:"detail"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal /api/telemetry/detail failed: %v", err)
	}
	if !resp.OK || !resp.Detail.Enabled {
		t.Fatalf("expected ok=true enabled=true, got ok=%v enabled=%v", resp.OK, resp.Detail.Enabled)
	}
	if got := resp.Detail.Paths.API["samples"]; got != float64(1) {
		t.Errorf("paths.api.samples = %v, want 1", got)
	}
	if got := resp.Detail.Paths.AssetMissTTFB["samples"]; got != float64(1) {
		t.Errorf("paths.asset_miss_ttfb.samples = %v, want 1", got)
	}
	if got := resp.Detail.Paths.RAMHit["samples"]; got != float64(1) {
		t.Errorf("paths.ram_hit.samples = %v, want 1", got)
	}
	if got := resp.Detail.Paths.DiskHit["samples"]; got != float64(1) {
		t.Errorf("paths.disk_hit.samples = %v, want 1", got)
	}
	if got := resp.Detail.Paths.NotModified304["samples"]; got != float64(1) {
		t.Errorf("paths.not_modified_304.samples = %v, want 1", got)
	}
	if got := resp.Detail.UpstreamStages.TTFB["samples"]; got != float64(1) {
		t.Errorf("upstream_stages.ttfb.samples = %v, want 1", got)
	}
	if resp.Detail.CacheBreakdown["ram_boost_hits"] != 1 || resp.Detail.CacheBreakdown["ram_slru_hits"] != 1 {
		t.Errorf("unexpected ram split: %+v", resp.Detail.CacheBreakdown)
	}
	if resp.Detail.CacheBreakdown["not_modified_hits"] != 1 || resp.Detail.CacheBreakdown["disk_warm_successes"] != 1 {
		t.Errorf("unexpected 304/warm breakdown: %+v", resp.Detail.CacheBreakdown)
	}
	if resp.Detail.Queues["prefetch_drops"] != 1 {
		t.Errorf("queues.prefetch_drops = %v, want 1", resp.Detail.Queues["prefetch_drops"])
	}
	if resp.Detail.Runtime["goroutines"] < 1 {
		t.Errorf("runtime.goroutines = %v, expected >= 1", resp.Detail.Runtime["goroutines"])
	}
}

// TestSidecarControlPlaneContract_BackwardCompatible locks the exact JSON schema
// consumed by managed sidecar hosts (such as accPart1's engineManager.ts and
// AcceleratorTab.vue) so telemetry enhancements remain strictly additive via
// /api/telemetry/detail without altering /api/status, /api/telemetry, or /api/config.
func TestSidecarControlPlaneContract_BackwardCompatible(t *testing.T) {
	tempDir := t.TempDir()
	cfgMgr := config.NewManager(filepath.Join(tempDir, "config.json"))
	cacheMgr := cache.NewManager(tempDir, 16)
	defer cacheMgr.Close()
	stats := telemetry.NewStats()
	defer stats.Close()

	stats.IncAPI()
	stats.IncRAMHit()
	stats.RecordConnReuse(true)
	stats.RecordProtocol("HTTP/1.1")
	stats.RecordLatency(120)

	ctrl := NewControlServer(cfgMgr, nil, cacheMgr, nil, stats)

	// 1. /api/config fast probe contract
	wCfg := httptest.NewRecorder()
	reqCfg := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8125/api/config", nil)
	reqCfg.Host = "127.0.0.1:8125"
	reqCfg.RemoteAddr = "127.0.0.1:54321"
	ctrl.handleRoute(wCfg, reqCfg)
	if wCfg.Code != http.StatusOK {
		t.Fatalf("/api/config status = %d, want 200", wCfg.Code)
	}
	var cfgPayload map[string]interface{}
	if err := json.Unmarshal(wCfg.Body.Bytes(), &cfgPayload); err != nil {
		t.Fatalf("unmarshal /api/config: %v", err)
	}
	if _, ok := cfgPayload["config"].(map[string]interface{}); !ok {
		t.Fatalf("/api/config missing object field 'config': %+v", cfgPayload)
	}

	// 2. /api/telemetry exact key set contract (no breaking renames/removals/unexpected top keys)
	wTel := httptest.NewRecorder()
	reqTel := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8125/api/telemetry", nil)
	reqTel.Host = "127.0.0.1:8125"
	reqTel.RemoteAddr = "127.0.0.1:54321"
	ctrl.handleRoute(wTel, reqTel)
	if wTel.Code != http.StatusOK {
		t.Fatalf("/api/telemetry status = %d, want 200", wTel.Code)
	}
	var telPayload struct {
		OK        bool                   `json:"ok"`
		Telemetry map[string]interface{} `json:"telemetry"`
	}
	if err := json.Unmarshal(wTel.Body.Bytes(), &telPayload); err != nil {
		t.Fatalf("unmarshal /api/telemetry: %v", err)
	}
	expectedTelKeys := []string{
		"total_requests",
		"reused_connections",
		"new_connections",
		"reuse_rate_percent",
		"retry_count",
		"percentiles",
		"protocols",
		"exceptions",
	}
	if len(telPayload.Telemetry) != len(expectedTelKeys) {
		t.Fatalf("/api/telemetry key count = %d, want %d (keys=%v)", len(telPayload.Telemetry), len(expectedTelKeys), telPayload.Telemetry)
	}
	for _, k := range expectedTelKeys {
		if _, exists := telPayload.Telemetry[k]; !exists {
			t.Errorf("/api/telemetry missing required key %q", k)
		}
	}

	// 3. /api/status sidecar fields contract
	wSt := httptest.NewRecorder()
	reqSt := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8125/api/status", nil)
	reqSt.Host = "127.0.0.1:8125"
	reqSt.RemoteAddr = "127.0.0.1:54321"
	ctrl.handleRoute(wSt, reqSt)
	if wSt.Code != http.StatusOK {
		t.Fatalf("/api/status status = %d, want 200", wSt.Code)
	}
	var statusPayload map[string]interface{}
	if err := json.Unmarshal(wSt.Body.Bytes(), &statusPayload); err != nil {
		t.Fatalf("unmarshal /api/status: %v", err)
	}
	if statusPayload["engine"] != "go" {
		t.Errorf("/api/status engine = %v, want 'go'", statusPayload["engine"])
	}
	if _, ok := statusPayload["listen_port"].(float64); !ok {
		t.Errorf("/api/status listen_port missing or non-numeric: %T", statusPayload["listen_port"])
	}
	if _, ok := statusPayload["control_port"].(float64); !ok {
		t.Errorf("/api/status control_port missing or non-numeric: %T", statusPayload["control_port"])
	}
	reqs, ok := statusPayload["requests"].(map[string]interface{})
	if !ok {
		t.Fatalf("/api/status missing requests object")
	}
	for _, rk := range []string{"total_apis", "total_assets", "total_hits", "ram_hits", "disk_hits", "cache_misses"} {
		if _, exists := reqs[rk]; !exists {
			t.Errorf("/api/status requests missing key %q", rk)
		}
	}
}
