package proxy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"testing"

	"gbf-proxy/config"
	"gbf-proxy/telemetry"
)

type observedTestConn struct {
	net.Conn
	ip string
}

func (c *observedTestConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP(c.ip), Port: 443}
}

func TestDirectPeersTrackConnectionsAndIsolateModes(t *testing.T) {
	cfg := config.NewManager("")
	stats := telemetry.NewStats()
	defer stats.Close()
	s := NewProxyServer(cfg, nil, nil, stats)
	defer s.Stop()
	setDirect := func(enabled bool) {
		t.Helper()
		if _, err := cfg.UpdateWithError(func(c *config.Config) {
			c.DirectMode = enabled
			c.UpstreamProxy = "http://127.0.0.1:7897"
			c.AssetUpstreamProxy = "socks5://127.0.0.1:7898"
		}); err != nil {
			t.Fatal(err)
		}
	}
	setDirect(true)
	var conn *observedTestConn
	var dialErr error
	var calls int
	s.dialContextFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
		calls++
		if dialErr != nil {
			return nil, dialErr
		}
		return conn, nil
	}
	api := s.getAPIClient().Transport.(*http.Transport)
	asset := s.getAssetClient().Transport.(*http.Transport)
	dial := func(tr *http.Transport, addr, ip string) {
		t.Helper()
		conn = &observedTestConn{ip: ip}
		before := calls
		got, err := tr.DialContext(context.Background(), "tcp", addr)
		if err != nil || got != conn || calls != before+1 {
			t.Fatalf("dial %s: %v, %v, calls=%d", addr, got, err, calls-before)
		}
	}
	dial(api, "GAME.granbluefantasy.jp.:443", "192.0.2.32")
	dial(asset, defaultGBFHost+":443", "2001:db8::a")
	for _, addr := range []string{"unrelated.test:443", "ws.game.granbluefantasy.jp:443", "game.granbluefantasy.jp.example:443", "connect.mobage.jp:443", defaultGBFHost + ":80", "invalid"} {
		dial(asset, addr, "192.0.2.1")
	}
	for _, ip := range []string{"127.0.0.1", "::1", "0.0.0.0", "192.168.1.1"} {
		dial(asset, defaultGBFHost+":443", ip)
	}
	dialErr = errors.New("dial failed")
	before := calls
	if got, err := api.DialContext(context.Background(), "tcp", "game.granbluefantasy.jp:443"); err != dialErr || got != nil || calls != before+1 {
		t.Fatal("dial error was not returned unchanged")
	}
	dialErr = nil
	game, assets := s.DirectPeers()
	if len(game) != 1 || game[0].Host != "game.granbluefantasy.jp" || game[0].IP.String() != "192.0.2.32" || game[0].LastSeen.IsZero() {
		t.Fatalf("unexpected main site peer: %+v", game)
	}
	if len(assets) != 1 || assets[0].Host != defaultGBFHost || assets[0].IP.String() != "2001:db8::a" {
		t.Fatalf("unexpected CDN peer: %+v", assets)
	}
	if stats.ReusedConns.Load() != 0 || stats.NewConns.Load() != 0 {
		t.Fatal("dial observation changed foreground counters")
	}
	setDirect(false)
	dial(s.getAPIClient().Transport.(*http.Transport), "game.granbluefantasy.jp:443", "192.0.2.3")
	if game, assets := s.DirectPeers(); game != nil || assets != nil {
		t.Fatal("proxied clients must not be recorded")
	}
	setDirect(true)
	dial(asset, defaultGBFHost+":443", "198.51.100.142")
	game, assets = s.DirectPeers()
	if game == nil || assets == nil || len(game)+len(assets) != 0 {
		t.Fatal("a retired direct session leaked into a new session")
	}
}

func TestDirectPeersWithoutTelemetry(t *testing.T) {
	cfg := config.NewManager("")
	cfg.Update(func(c *config.Config) {
		c.DirectMode = true
		c.EnableAPITelemetry = false
	})
	stats := telemetry.NewStats()
	defer stats.Close()
	s := NewProxyServer(cfg, nil, nil, stats)
	defer s.Stop()
	req, err := http.NewRequest(http.MethodGet, "https://game.granbluefantasy.jp/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.tracedRequest(req) != req {
		t.Fatal("direct asset tracking must not add a per-request context")
	}
	conn := &observedTestConn{ip: "192.0.2.3"}
	s.dialContextFn = func(context.Context, string, string) (net.Conn, error) { return conn, nil }
	tr := s.getAPIClient().Transport.(*http.Transport)
	if _, err := tr.DialContext(req.Context(), "tcp", "game.granbluefantasy.jp:443"); err != nil {
		t.Fatal(err)
	}
	first, _ := s.DirectPeers()
	if len(first) != 1 {
		t.Fatal("missing dial")
	}
	// API replay guards still use their original trace. Reuse must not refresh the dial time.
	traced, cancel := s.prepareAPIRequestTrace(req, nil)
	defer cancel(nil)
	trace := httptrace.ContextClientTrace(traced.Context())
	trace.GetConn("game.granbluefantasy.jp:443")
	trace.GotConn(httptrace.GotConnInfo{Conn: conn, Reused: true})
	cfg.Update(func(c *config.Config) { c.EnableAPITelemetry = true })
	game, assets := s.DirectPeers()
	if len(game) != 1 || game[0].IP.String() != "192.0.2.3" || len(assets) != 0 || game[0] != first[0] {
		t.Fatalf("unexpected peer snapshot: %v %v", game, assets)
	}
	if trace.DNSStart != nil || stats.NewConns.Load() != 0 || stats.ReusedConns.Load() != 0 {
		t.Fatal("peer tracking enabled telemetry")
	}
}

func TestDirectPeersConcurrentHistory(t *testing.T) {
	s := &ProxyServer{}
	p := &directPeers{}
	s.primaryClient.Store(&upstreamClients{peers: p})
	var wg sync.WaitGroup
	for _, ip := range []string{"192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.4", "192.0.2.5"} {
		wg.Go(func() {
			for range 50 {
				p.record(defaultGBFHost+":443", &net.TCPAddr{IP: net.ParseIP(ip), Port: 443})
				_, snapshot := s.DirectPeers()
				snapshot[0].Host = "mutated"
			}
		})
	}
	wg.Wait()
	for _, ip := range []string{"192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.4", "::ffff:192.0.2.2"} {
		p.record(defaultGBFHost+":443", &net.TCPAddr{IP: net.ParseIP(ip), Port: 443})
	}
	game, assets := s.DirectPeers()
	if len(game) != 0 || len(assets) != 4 {
		t.Fatalf("unexpected history: %+v, %+v", game, assets)
	}
	for i, ip := range []string{"192.0.2.2", "192.0.2.4", "192.0.2.3", "192.0.2.1"} {
		if assets[i].IP.String() != ip || assets[i].Host != defaultGBFHost {
			t.Fatalf("wrong order or aliased snapshot: %+v", assets)
		}
	}
}
