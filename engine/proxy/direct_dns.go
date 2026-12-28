package proxy

import (
	"context"
	"errors"
	"net"
	"regexp"
	"strings"
	"time"

	"gbf-proxy/config"
)

const (
	directDNSTimeout = 1500 * time.Millisecond
	firstDNSAttempt  = 700 * time.Millisecond
)

type dnsLookup func(context.Context, string) ([]net.IP, error)

type directResolver struct {
	server   string
	ipv4Only bool
	cache    *dnsCache
}

// A transport owns the complete policy. Never reuse a retired cache or
// in-flight lookup after a server, family or routing change.
func directResolverFor(c *config.Config, previous *upstreamClients) *directResolver {
	if !c.DirectMode {
		return nil
	}
	server, valid := config.ParseDNSServer(c.DirectDNSServer)
	ipv4 := c.DirectDNSIPv4Only
	if !valid || server == "" {
		return nil
	}
	if previous != nil && previous.resolver != nil {
		r := previous.resolver
		if r.server == server && r.ipv4Only == ipv4 {
			return r
		}
	}
	return &directResolver{server, ipv4, newDNSCacheWithSWR(defaultDNSCacheTTL, defaultDNSCacheHardTTL, defaultDNSCacheMaxEntries)}
}

// Match only known GBF shards, not arbitrary subdomains of the CDN.
var directDNSAssets = regexp.MustCompile(`^(?:prd-game-a[1-5]?-(?:granbluefantasy(?:-steam)?|gbf)|granbluefantasy|gbf)\.akamaized\.net$`)

func directDNSTarget(host, port string) bool {
	return port == "443" && (host == "game.granbluefantasy.jp" || directDNSAssets.MatchString(host))
}

// Keep each family and attempt independent. Never iterate through the OS
// server list. Permit a TCP exchange for truncated UDP responses.
func lookupFamily(ctx context.Context, server, host, family string) ([]net.IP, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var udp, tcp bool
	r := net.Resolver{PreferGo: true, Dial: func(_ context.Context, network, _ string) (net.Conn, error) {
		if network == "udp" && !udp {
			udp = true
		} else if network == "tcp" && !tcp {
			tcp = true
		} else {
			return nil, context.DeadlineExceeded
		}
		c, err := (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(server, "53"))
		if err == nil {
			context.AfterFunc(ctx, func() { _ = c.Close() })
		}
		return c, err
	}}
	return r.LookupIP(ctx, family, host+".")
}

// A missing AAAA answer should not consume the whole budget when A works
// (and vice versa). Keep both families for the existing Happy Eyeballs dialer.
func (r *directResolver) lookup(ctx context.Context, host string) ([]net.IP, error) {
	return r.lookupWith(ctx, host, lookupFamily)
}

func (r *directResolver) lookupWith(ctx context.Context, host string, query func(context.Context, string, string, string) ([]net.IP, error)) ([]net.IP, error) {
	if r.ipv4Only {
		return query(ctx, r.server, host, "ip4")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		ips []net.IP
		err error
	}
	ch := make(chan result, 2)
	for _, family := range []string{"ip4", "ip6"} {
		go func() {
			ips, err := query(ctx, r.server, host, family)
			ch <- result{publicAnswers(ips, false), err}
		}()
	}
	var answers []net.IP
	var failure error
	var grace <-chan time.Time
	for range 2 {
		select {
		case <-ctx.Done():
			// A valid response near the first deadline still wins.
			if len(answers) > 0 {
				return answers, nil
			}
			return nil, ctx.Err()
		case <-grace:
			return answers, nil
		case a := <-ch:
			if len(a.ips) > 0 && a.err == nil {
				if len(answers) == 0 {
					grace = time.After(50 * time.Millisecond)
				}
				answers = append(answers, a.ips...)
			} else if failure == nil || temporaryDNS(a.err) {
				failure = a.err
			}
		}
	}
	if len(answers) > 0 {
		return answers, nil
	}
	return nil, failure
}

func temporaryDNS(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && (ne.Timeout() || ne.Temporary()))
}

func queryWithRetry(ctx context.Context, host string, once dnsLookup) ([]net.IP, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, directDNSTimeout)
	defer cancel()
	first, stop := context.WithTimeout(ctx, firstDNSAttempt)
	ips, err := once(first, host)
	timedOut := errors.Is(first.Err(), context.DeadlineExceeded)
	stop()
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if err == nil || !(timedOut || temporaryDNS(err)) {
		return ips, false, err
	}
	ips, err = once(ctx, host)
	if ctx.Err() != nil {
		return nil, true, ctx.Err()
	}
	return ips, true, err
}

func publicAnswers(ips []net.IP, ipv4Only bool) []net.IP {
	var valid []net.IP
	for i, ip := range ips {
		if (!ipv4Only || ip.To4() != nil) && ip.IsGlobalUnicast() && !ip.IsPrivate() && !sharedIPv4.Contains(ip) {
			if valid != nil {
				valid = append(valid, ip)
			}
		} else if valid == nil {
			// Cached answers already passed this filter. Never modify shared slices.
			valid = make([]net.IP, i, len(ips))
			copy(valid, ips[:i])
		}
	}
	if valid == nil {
		return ips
	}
	return valid
}

var _, sharedIPv4, _ = net.ParseCIDR("100.64.0.0/10")

func specifiedOrSystem(ctx context.Context, host string, specified, system dnsLookup) ([]net.IP, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	deadline, cancel := context.WithTimeout(ctx, directDNSTimeout)
	ips, err := specified(deadline, host)
	cancel()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == nil {
		if valid := publicAnswers(ips, false); len(valid) > 0 {
			return valid, nil
		}
	}
	return system(ctx, host)
}

// Only DNS is retried. Store validated answers before the fallback boundary,
// so a failed background refresh never overwrites the last usable answer.
func (r *directResolver) resolve(ctx context.Context, host string, once, system dnsLookup) ([]net.IP, error) {
	return specifiedOrSystem(ctx, host, func(ctx context.Context, name string) ([]net.IP, error) {
		return r.cache.lookup(ctx, name, func(lookupCtx context.Context, key string) ([]net.IP, error) {
			ips, _, err := queryWithRetry(lookupCtx, key, once)
			if err != nil {
				return nil, err
			}
			valid := publicAnswers(ips, r.ipv4Only)
			if len(valid) == 0 {
				return nil, &net.DNSError{Name: key, Err: "no usable public addresses"}
			}
			return valid, nil
		})
	}, system)
}

func (s *ProxyServer) specifiedDialer(r *directResolver) func(context.Context, string, string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 15 * time.Second}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		host = strings.TrimSuffix(strings.ToLower(host), ".")
		if err != nil || !directDNSTarget(host, port) {
			return s.directDialContext(ctx, network, addr)
		}
		record := r.cache.recordDialResult
		ips, err := r.resolve(ctx, host, r.lookup, func(ctx context.Context, name string) ([]net.IP, error) {
			record = s.dnsCache.recordDialResult
			return s.dnsCache.lookup(ctx, name, s.resolveHostIPs)
		})
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, &net.DNSError{Err: "no addresses", Name: host}
		}
		return dialHappyEyeballs(ctx, dialer, network, port, ips, record)
	}
}
