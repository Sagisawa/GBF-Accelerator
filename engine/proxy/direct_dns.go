package proxy

import (
	"context"
	"errors"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"

	"gbf-proxy/config"
)

const (
	directDNSTimeout = 1500 * time.Millisecond
	firstDNSAttempt  = 700 * time.Millisecond
	dnsFailureLimit  = 3
	dnsCooldown      = 30 * time.Second
)

type dnsLookup func(context.Context, string) ([]net.IP, error)

type directResolver struct {
	server   string
	ipv4Only bool
	cache    *dnsCache
	health   resolverHealth
}

// Count completed lookups, not individual families, retries or cache waiters.
// After a cooldown only one host probes the resolver; the rest use the OS.
type resolverHealth struct {
	mu         sync.Mutex
	failures   int
	until      time.Time
	probing    bool
	generation uint64
}

func (h *resolverHealth) begin(now time.Time) (uint64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.probing || now.Before(h.until) {
		return 0, false
	}
	h.probing = !h.until.IsZero()
	return h.generation, true
}

func (h *resolverHealth) finish(generation uint64, now time.Time, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if generation != h.generation {
		return // Late completion from before the cooldown.
	}
	h.probing = false
	if errors.Is(err, context.Canceled) {
		return
	}
	if err == nil {
		h.failures = 0
		h.until = time.Time{}
		return
	}
	h.failures++
	if h.failures >= dnsFailureLimit {
		h.generation++
		h.until = now.Add(dnsCooldown)
	}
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
	return &directResolver{
		server: server, ipv4Only: ipv4,
		cache: newDNSCacheWithSWR(defaultDNSCacheTTL, defaultDNSCacheHardTTL, defaultDNSCacheMaxEntries),
	}
}

// Match only known GBF shards, not arbitrary subdomains of the CDN.
var directDNSAssets = regexp.MustCompile(`^(?:prd-game-a[1-5]?-(?:granbluefantasy(?:-steam)?|gbf)|granbluefantasy|gbf)\.akamaized\.net$`)

func directDNSTarget(host, port string) bool {
	return port == "443" && (host == "game.granbluefantasy.jp" || directDNSAssets.MatchString(host))
}

// net.Resolver may try the next OS server after REFUSED. Remember only the
// response code so our single-server guard doesn't turn a refusal into a
// timeout. The standard resolver still validates and parses every answer.
type dnsUDPReply struct {
	*net.UDPConn
	code *byte
}

func (c *dnsUDPReply) Read(b []byte) (int, error) {
	n, err := c.UDPConn.Read(b)
	*c.code = 0
	if n >= 12 && b[2]&0x80 != 0 {
		*c.code = b[3] & 0x0f
	}
	return n, err
}

type dnsTCPReply struct {
	net.Conn
	code   *byte
	prefix [6]byte // Two-byte length, transaction ID and flags.
	used   int
}

func (c *dnsTCPReply) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.used += copy(c.prefix[c.used:], b[:n])
	if c.used == len(c.prefix) && c.prefix[4]&0x80 != 0 {
		*c.code = c.prefix[5] & 0x0f
	}
	return n, err
}

// Keep each family and attempt independent. Never iterate through the OS
// server list. Permit a TCP exchange for truncated UDP responses.
func lookupFamily(ctx context.Context, server, host, family string) ([]net.IP, error) {
	return lookupFamilyAt(ctx, net.JoinHostPort(server, "53"), host, family)
}

func lookupFamilyAt(ctx context.Context, address, host, family string) ([]net.IP, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var udp, tcp bool
	var code byte
	r := net.Resolver{PreferGo: true, Dial: func(_ context.Context, network, _ string) (net.Conn, error) {
		if network == "udp" && !udp {
			udp = true
		} else if network == "tcp" && !tcp {
			tcp = true
		} else {
			switch code {
			case 5: // REFUSED
				return nil, errors.New("specified DNS refused query")
			case 0, 2: // No reply / transport failure, or SERVFAIL.
				return nil, &net.DNSError{Err: "temporary DNS failure", IsTemporary: true}
			default:
				return nil, errors.New("specified DNS rejected query")
			}
		}
		code = 0
		c, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		context.AfterFunc(ctx, func() { _ = c.Close() })
		if packet, ok := c.(*net.UDPConn); ok {
			return &dnsUDPReply{packet, &code}, nil
		}
		return &dnsTCPReply{Conn: c, code: &code}, nil
	}}
	return r.LookupIP(ctx, family, host+".")
}

// A missing AAAA answer should not consume the whole budget when A works
// (and vice versa). Keep both families for the existing Happy Eyeballs dialer.
func (r *directResolver) lookup(ctx context.Context, host string) ([]net.IP, error) {
	return r.lookupWith(ctx, host, lookupFamily)
}

func (r *directResolver) lookupWith(parent context.Context, host string, query func(context.Context, string, string, string) ([]net.IP, error)) ([]net.IP, error) {
	// Do not pass the HTTP request's DNS and Connect hooks into the resolver
	// or its port-53 sockets. Only deadlines and cancellation cross this boundary.
	ctx, cancel := isolatedDNSContext(parent)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.ipv4Only {
		return query(ctx, r.server, host, "ip4")
	}
	type result struct {
		family string
		ips    []net.IP
		err    error
	}
	ch := make(chan result, 2)
	for _, family := range []string{"ip4", "ip6"} {
		go func() {
			ips, err := query(ctx, r.server, host, family)
			ch <- result{family, publicAnswers(ips, false), err}
		}()
	}
	var answers []net.IP
	var failure error
	var graceTimer *time.Timer
	var grace <-chan time.Time
	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()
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
				// Only start the 50ms cutoff once IPv4 has answered; if AAAA arrives
				// first, preserve the pending A lookup so IPv4-only networks keep a
				// reachable fallback instead of caching an IPv6-only slice.
				if a.family == "ip4" && len(answers) == 0 {
					graceTimer = time.NewTimer(50 * time.Millisecond)
					grace = graceTimer.C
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

func isolatedDNSContext(parent context.Context) (context.Context, context.CancelFunc) {
	var ctx context.Context
	var cancel context.CancelFunc
	if deadline, ok := parent.Deadline(); ok {
		ctx, cancel = context.WithDeadline(context.Background(), deadline)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	stop := context.AfterFunc(parent, cancel)
	if parent.Err() != nil {
		cancel()
	}
	return ctx, func() { stop(); cancel() }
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
			generation, ok := r.health.begin(time.Now())
			if !ok {
				return nil, errors.New("specified DNS cooling down")
			}
			ips, _, err := queryWithRetry(lookupCtx, key, once)
			if err == nil {
				ips = publicAnswers(ips, r.ipv4Only)
				if len(ips) == 0 {
					err = &net.DNSError{Name: key, Err: "no usable public addresses"}
				}
			}
			r.health.finish(generation, time.Now(), err)
			return ips, err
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
