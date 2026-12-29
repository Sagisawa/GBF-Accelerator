package proxy

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"gbf-proxy/config"
)

const dnsGameHost = "game.granbluefantasy.jp"

func TestDirectDNSScopeAndIsolation(t *testing.T) {
	for _, host := range []string{dnsGameHost, "prd-game-a-granbluefantasy.akamaized.net", "prd-game-a2-granbluefantasy-steam.akamaized.net", "prd-game-a5-gbf.akamaized.net"} {
		if !directDNSTarget(host, "443") || directDNSTarget(host, "80") || directDNSTarget(host, "8125") {
			t.Fatal(host)
		}
	}
	for _, host := range []string{"example.com", "x." + dnsGameHost, "evil.akamaized.net", "x.gbf.akamaized.net", "prd-game-a-x-gbf.akamaized.net", "localhost", "127.0.0.1"} {
		if directDNSTarget(host, "443") {
			t.Fatal(host)
		}
	}
	s := &ProxyServer{failover: newFailoverManager(), dnsCache: newDNSCache(time.Minute, 4)}
	c := config.DefaultConfig()
	c.DirectMode = true
	s.updateClients(&c)
	if s.primaryClient.Load().resolver != nil {
		t.Fatal("unexpected resolver")
	}
	c.DirectDNSServer = "1.1.1.1"
	s.updateClients(&c)
	a := s.primaryClient.Load()
	if a.resolver == nil || a.resolver.cache == s.dnsCache {
		t.Fatal("missing isolated cache")
	}
	s.updateClients(&c)
	if s.primaryClient.Load().resolver != a.resolver || s.primaryClient.Load().peers != a.peers {
		t.Fatal("unrelated update")
	}
	c.DirectDNSIPv4Only = true
	s.updateClients(&c)
	b := s.primaryClient.Load()
	if b.resolver.cache == a.resolver.cache || b.peers == a.peers || !b.resolver.ipv4Only {
		t.Fatal("stale family")
	}
	c.DirectDNSServer = "223.5.5.5"
	s.updateClients(&c)
	d := s.primaryClient.Load()
	if d.resolver.cache == b.resolver.cache || d.peers == b.peers || d.resolver.server != c.DirectDNSServer {
		t.Fatal("stale server")
	}
	c.DirectMode = false
	c.UpstreamProxy = "http://127.0.0.1:7897"
	s.updateClients(&c)
	if s.primaryClient.Load().resolver != nil {
		t.Fatal("proxy mode")
	}
}

func TestDirectDNSFamilies(t *testing.T) {
	r := directResolver{server: "1.1.1.1"}
	for _, mode := range []string{"dual", "v4", "slow-aaaa", "slow-a"} {
		r.ipv4Only = mode == "v4"
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		ips, err := r.lookupWith(ctx, dnsGameHost, func(ctx context.Context, server, host, family string) ([]net.IP, error) {
			if server != "1.1.1.1" || host != dnsGameHost {
				t.Error(server, host)
			}
			if (mode == "slow-aaaa" && family == "ip6") || (mode == "slow-a" && family == "ip4") {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if family == "ip4" {
				return []net.IP{net.ParseIP("192.0.2.1")}, nil
			}
			if mode == "v4" || family != "ip6" {
				t.Error("unexpected family", family)
			}
			return []net.IP{net.ParseIP("2001:db8::1")}, nil
		})
		cancel()
		if err != nil || (mode == "dual" && len(ips) != 2) || (mode != "dual" && (len(ips) != 1 || (ips[0].To4() == nil) != (mode == "slow-a"))) {
			t.Fatal(mode, ips, err)
		}
	}
}

func TestDirectDNSFallbackAndRetry(t *testing.T) {
	r := directResolver{server: "1.1.1.1", ipv4Only: true, cache: newDNSCache(time.Minute, 4)}
	systemCalls, attempts := 0, 0
	system := func(context.Context, string) ([]net.IP, error) {
		systemCalls++
		return []net.IP{net.ParseIP("2001:db8::1")}, nil
	}
	once := func(ctx context.Context, host string) ([]net.IP, error) {
		attempts++
		if d, ok := ctx.Deadline(); !ok || time.Until(d) > 1500*time.Millisecond {
			t.Fatal("budget")
		}
		switch attempts {
		case 1:
			return []net.IP{net.ParseIP("10.0.0.1"), net.ParseIP("::1"), net.ParseIP("2001:db8::8"), net.ParseIP("100.64.1.2")}, nil
		case 2:
			return nil, context.DeadlineExceeded
		default:
			return []net.IP{net.ParseIP("192.0.2.3")}, nil
		}
	}
	resolve := func(ctx context.Context) ([]net.IP, error) { return r.resolve(ctx, dnsGameHost, once, system) }
	ips, err := resolve(t.Context())
	if err != nil || len(ips) != 1 || ips[0].String() != "2001:db8::1" || systemCalls != 1 || len(r.cache.entries) != 0 {
		t.Fatal("fallback cached", ips, err)
	}
	for range 2 {
		ips, err = resolve(t.Context())
		if err != nil || len(ips) != 1 || ips[0].String() != "192.0.2.3" || systemCalls != 1 || attempts != 3 {
			t.Fatal("retry or cache", ips, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = resolve(ctx); !errors.Is(err, context.Canceled) || systemCalls != 1 || attempts != 3 {
		t.Fatal("late fallback", err)
	}
}

func TestDirectDNSSWRFailureDoesNotExtendExpiry(t *testing.T) {
	r := directResolver{server: "1.1.1.1", cache: newDNSCacheWithSWR(time.Second, time.Minute, 4)}
	r.cache.storeLocked(dnsGameHost, []net.IP{net.ParseIP("192.0.2.4")}, time.Now().Add(-10*time.Second))
	expiry := r.cache.entries[dnsGameHost].hardExpiresAt
	release := make(chan struct{})
	once := func(ctx context.Context, _ string) ([]net.IP, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, errors.New("offline")
	}
	system := func(context.Context, string) ([]net.IP, error) { t.Error("unexpected fallback"); return nil, nil }
	ips, err := r.resolve(t.Context(), dnsGameHost, once, system)
	r.cache.mu.Lock()
	refresh := r.cache.inFlight[dnsGameHost]
	r.cache.mu.Unlock()
	close(release)
	if err != nil || len(ips) != 1 || ips[0].String() != "192.0.2.4" || refresh == nil {
		t.Fatal(ips, err)
	}
	select {
	case <-refresh.done:
	case <-time.After(2 * time.Second):
		t.Fatal("stuck refresh")
	}
	after := r.cache.entries[dnsGameHost]
	if !after.hardExpiresAt.Equal(expiry) || after.refreshing || after.ips[0].String() != "192.0.2.4" {
		t.Fatal(after)
	}
}
