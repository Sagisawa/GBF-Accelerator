package proxy

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// DirectPeer describes a successful TCP dial, not a TLS or HTTP result.
type DirectPeer struct {
	Host     string     `json:"host"`
	IP       netip.Addr `json:"ip"`
	LastSeen time.Time  `json:"last_seen"`
}

const peerLimit = 4

type directPeers struct {
	mu           sync.Mutex
	game, assets []DirectPeer
}

type dialContextFunc func(context.Context, string, string) (net.Conn, error)

// Only the direct primary transports use this wrapper. Reused connections
// (including HTTP/2 streams) never enter it. Late dials keep their old session.
func (p *directPeers) wrapDial(dial dialContextFunc) dialContextFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err == nil && conn != nil {
			p.record(addr, conn.RemoteAddr())
		}
		return conn, err
	}
}

func (p *directPeers) record(addr string, remote net.Addr) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port != "443" {
		return
	}
	tcp, ok := remote.(*net.TCPAddr)
	if !ok || tcp == nil {
		return
	}
	ip := tcp.AddrPort().Addr().Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	var list *[]DirectPeer
	switch {
	case host == "game.granbluefantasy.jp":
		list = &p.game
	case isGBFAkamaiNormalized(host):
		list = &p.assets
	default:
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	peers := *list
	i := 0
	for i < len(peers) && peers[i].IP != ip {
		i++
	}
	if i == peerLimit {
		i--
	} else if i == len(peers) {
		peers = append(peers, DirectPeer{})
	}
	copy(peers[1:i+1], peers[:i])
	peers[0] = DirectPeer{Host: host, IP: ip, LastSeen: time.Now().UTC()}
	*list = peers
}

// DirectPeers copies the two bounded histories only on demand.
// Nil slices mean direct mode is off. Empty lists mean no connections yet.
func (s *ProxyServer) DirectPeers() (game, assets []DirectPeer) {
	pair := s.primaryClient.Load()
	if pair == nil || pair.peers == nil {
		return nil, nil
	}
	p := pair.peers
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]DirectPeer{}, p.game...), append([]DirectPeer{}, p.assets...)
}
