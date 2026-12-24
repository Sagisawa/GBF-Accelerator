package control

import (
	"encoding/json"
	"testing"

	"gbf-proxy/config"
	"gbf-proxy/proxy"
	"gbf-proxy/telemetry"
)

func TestDirectPeerDetailRequiresActiveDirectMode(t *testing.T) {
	cfg := config.NewManager("")
	cfg.Update(func(c *config.Config) {
		c.DirectMode = true
		c.ListenPort = 0
		c.EnablePrefetch = false
	})
	stats := telemetry.NewStats()
	defer stats.Close()
	srv := proxy.NewProxyServer(cfg, nil, nil, stats)
	defer srv.Stop()
	ctrl := NewControlServer(cfg, nil, nil, srv, stats)
	check := func(want string) {
		t.Helper()
		if _, present := ctrl.getRuntimeStatus()["direct_peers"]; present {
			t.Fatal("frequent runtime status must not expose direct peers")
		}
		got, err := json.Marshal(ctrl.getTelemetryDetail()["direct_peers"])
		if err != nil || string(got) != want {
			t.Fatalf("direct_peers = %s, want %s (error %v)", got, want, err)
		}
	}
	check("null")
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	check(`{"assets":[],"game":[]}`)
	cfg.Update(func(c *config.Config) {
		c.DirectMode = false
		c.UpstreamProxy = "http://127.0.0.1:7897"
	})
	check("null")
}
