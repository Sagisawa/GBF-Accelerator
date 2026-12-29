package proxy

import (
	"context"
	"errors"
	"net"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"time"
)

func TestDirectDNSIsolatedDeadlineAndCancel(t *testing.T) {
	parent, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	parent = httptrace.WithClientTrace(parent, &httptrace.ClientTrace{ConnectStart: func(_, _ string) {}})
	deadline, _ := parent.Deadline()
	r := directResolver{}
	var started atomic.Int32
	_, err := r.lookupWith(parent, dnsGameHost, func(ctx context.Context, _, _, _ string) ([]net.IP, error) {
		if d, ok := ctx.Deadline(); !ok || !d.Equal(deadline) || httptrace.ContextClientTrace(ctx) != nil {
			t.Error("DNS inherited HTTP hooks or lost the request deadline")
		}
		if started.Add(1) == 2 {
			cancel()
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if !errors.Is(err, context.Canceled) || started.Load() != 2 || httptrace.ContextClientTrace(parent) == nil {
		t.Fatalf("unexpected cancellation: %v, families: %d", err, started.Load())
	}
}

// A real net.Resolver on loopback exercises its internal server iteration.
// Echo the question, changing only the response bit and RCODE.
func TestDirectDNSResponseCodes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  byte
		retry bool
	}{{"REFUSED", 5, false}, {"FORMERR", 1, false}, {"SERVFAIL", 2, true}} {
		t.Run(tc.name, func(t *testing.T) {
			socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer socket.Close()
			var queries, traces atomic.Int32
			go func() {
				buf := make([]byte, 2048)
				for {
					n, from, err := socket.ReadFromUDP(buf)
					if err != nil || n < 12 {
						return
					}
					queries.Add(1)
					buf[2] |= 0x80
					buf[3] = 0x80 | tc.code
					if _, err := socket.WriteToUDP(buf[:n], from); err != nil {
						return
					}
				}
			}()
			parent := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
				DNSStart:     func(httptrace.DNSStartInfo) { traces.Add(1) },
				ConnectStart: func(_, _ string) { traces.Add(1) },
			})
			r := directResolver{ipv4Only: true}
			_, retried, err := queryWithRetry(parent, "resolver-test.invalid", func(ctx context.Context, name string) ([]net.IP, error) {
				return r.lookupWith(ctx, name, func(ctx context.Context, _, host, family string) ([]net.IP, error) {
					return lookupFamilyAt(ctx, socket.LocalAddr().String(), host, family)
				})
			})
			want := int32(1)
			if tc.retry {
				want++
			}
			if err == nil || retried != tc.retry || temporaryDNS(err) != tc.retry || queries.Load() != want || traces.Load() != 0 {
				t.Fatalf("err=%v retry=%v queries=%d HTTP callbacks=%d", err, retried, queries.Load(), traces.Load())
			}
		})
	}
}

func TestDirectDNSStreamReplySplitHeader(t *testing.T) {
	reader, writer := net.Pipe()
	defer reader.Close()
	defer writer.Close()
	var code byte
	c := dnsTCPReply{Conn: reader, code: &code}
	go func() {
		defer writer.Close()
		_, _ = writer.Write([]byte{0, 12, 1, 2, 0x81, 0x85, 0, 0, 0, 0, 0, 0, 0, 0})
	}()
	var b [1]byte
	for range 14 {
		if _, err := c.Read(b[:]); err != nil {
			t.Fatal(err)
		}
	}
	if code != 5 {
		t.Fatalf("lost REFUSED on TCP: %d", code)
	}
}

func TestDirectDNSCooldownCacheAndFallback(t *testing.T) {
	r := directResolver{cache: newDNSCache(time.Minute, 4)}
	cached := "gbf.akamaized.net"
	r.cache.storeLocked(cached, []net.IP{net.ParseIP("192.0.2.20")}, time.Now())
	calls, fallbacks := 0, 0
	once := func(context.Context, string) ([]net.IP, error) {
		calls++
		return nil, context.DeadlineExceeded
	}
	system := func(context.Context, string) ([]net.IP, error) {
		fallbacks++
		return []net.IP{net.ParseIP("192.0.2.10")}, nil
	}
	for i := 1; i <= 4; i++ {
		ips, err := r.resolve(t.Context(), dnsGameHost, once, system)
		if err != nil || len(ips) != 1 || ips[0].String() != "192.0.2.10" || calls != 2*min(i, 3) || fallbacks != i {
			t.Fatalf("round %d: %v %v, %d attempts, %d fallbacks", i, ips, err, calls, fallbacks)
		}
	}
	ips, err := r.resolve(t.Context(), cached, once, system)
	if err != nil || len(ips) != 1 || ips[0].String() != "192.0.2.20" || calls != 6 || fallbacks != 4 {
		t.Fatal("cooldown must preserve usable cache entries")
	}
}

func TestDirectDNSCooldownRecovery(t *testing.T) {
	var h resolverHealth
	now := time.Now()
	late, _ := h.begin(now)
	for range 3 {
		g, ok := h.begin(now)
		if !ok {
			t.Fatal("cooldown too early")
		}
		h.finish(g, now, context.Canceled)
		g, ok = h.begin(now)
		if !ok {
			t.Fatal("cancellation counted as failure")
		}
		h.finish(g, now, context.DeadlineExceeded)
	}
	h.finish(late, now, nil)
	if _, ok := h.begin(now.Add(29 * time.Second)); ok {
		t.Fatal("late completion reopened resolver")
	}
	now = now.Add(30 * time.Second)
	g, ok := h.begin(now)
	if !ok {
		t.Fatal("missing recovery attempt")
	}
	if _, ok := h.begin(now); ok {
		t.Fatal("parallel recovery attempt")
	}
	h.finish(g, now, context.Canceled)
	g, ok = h.begin(now)
	if !ok {
		t.Fatal("canceled recovery left resolver blocked")
	}
	h.finish(g, now, context.DeadlineExceeded)
	if _, ok := h.begin(now); ok {
		t.Fatal("failed recovery must restart cooldown")
	}
	now = now.Add(30 * time.Second)
	g, ok = h.begin(now)
	if !ok {
		t.Fatal("missing second recovery attempt")
	}
	h.finish(g, now, nil)
	for range 2 {
		if _, ok := h.begin(now); !ok {
			t.Fatal("successful probe did not restore ordinary lookups")
		}
	}
}

func TestDirectDNSAAAAFirstPreservesIPv4Fallback(t *testing.T) {
	r := directResolver{server: "1.1.1.1"}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	ips, err := r.lookupWith(ctx, dnsGameHost, func(ctx context.Context, _, _, family string) ([]net.IP, error) {
		if family == "ip6" {
			return []net.IP{net.ParseIP("2001:db8::1")}, nil
		}
		timer := time.NewTimer(150 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
			return []net.IP{net.ParseIP("192.0.2.1")}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	if err != nil {
		t.Fatalf("lookup failed: %v", err)
	}
	var hasV4, hasV6 bool
	for _, ip := range ips {
		if ip.String() == "192.0.2.1" {
			hasV4 = true
		}
		if ip.String() == "2001:db8::1" {
			hasV6 = true
		}
	}
	if !hasV4 || !hasV6 || len(ips) != 2 {
		t.Fatalf("expected both IPv6 and IPv4 fallback, got %v", ips)
	}
}
