package proxy

import (
	"crypto/tls"
	"net"
	"net/http"
	"testing"
	"time"

	"gbf-proxy/config"
	"gbf-proxy/telemetry"
)

func TestActivateRoute_RevalidatesFailoverActiveRoute(t *testing.T) {
	cfgMgr := config.NewManager("")
	stats := telemetry.NewStats()
	defer stats.Close()
	srv := NewProxyServer(cfgMgr, nil, nil, stats)
	defer srv.Stop()

	primary := &upstreamClients{
		api:   &http.Client{},
		asset: &http.Client{},
		proxy: "http://127.0.0.1:18080",
	}
	backup := &upstreamClients{
		api:   &http.Client{},
		asset: &http.Client{},
		proxy: "http://127.0.0.1:18081",
	}
	srv.primaryClient.Store(primary)
	srv.backupClient.Store(backup)
	srv.failover = newFailoverManager()
	srv.failover.configure(true, true, 0, 1, time.Second, true)

	// Move authoritative route to backup.
	srv.failover.active = failoverRouteBackup
	srv.activateRoute(failoverRouteBackup)
	if got := srv.GetEffectiveUpstreamProxy(); got != backup.proxy {
		t.Fatalf("expected backup proxy %q, got %q", backup.proxy, got)
	}

	// Simulate a stale transition trying to switch back to primary while failoverManager.active is still backup.
	srv.activateRoute(failoverRoutePrimary)
	if got := srv.GetEffectiveUpstreamProxy(); got != backup.proxy {
		t.Fatalf("stale activateRoute(primary) split brain: expected %q, got %q", backup.proxy, got)
	}
	if srv.assetClient.Load() != backup.asset {
		t.Fatalf("stale activateRoute(primary) overwrote assetClient")
	}

	// Also verify the reverse: failover disabled -> active is primary, stale activateRoute(backup) stays on primary.
	srv.failover.configure(false, true, 0, 1, time.Second, true)
	srv.activateRoute(failoverRouteBackup)
	if got := srv.GetEffectiveUpstreamProxy(); got != primary.proxy {
		t.Fatalf("stale activateRoute(backup) after disable split brain: expected %q, got %q", primary.proxy, got)
	}
}

func TestStop_CleansUpDetachedH2AndWorksAfterDoubleFailureState(t *testing.T) {
	cfgMgr := config.NewManager("")
	stats := telemetry.NewStats()
	defer stats.Close()
	srv := NewProxyServer(cfgMgr, nil, nil, stats)

	// Simulate double-failure ReloadListener state: running == false, but active conn and H2 server still exist.
	c1, c2 := net.Pipe()
	defer c2.Close()
	h2Ln, h2Srv := srv.ensureH2Server()
	if h2Ln == nil || h2Srv == nil {
		t.Fatal("expected ensureH2Server to initialize H2 server")
	}
	tlsConn := tls.Client(c1, &tls.Config{InsecureSkipVerify: true})
	srv.h2Meta.Store(tlsConn, h2ConnMeta{rawConn: c1})

	srv.mu.Lock()
	srv.running = false
	srv.closedChan = make(chan struct{})
	srv.connMu.Lock()
	srv.activeConns = map[net.Conn]struct{}{c1: {}}
	srv.connMu.Unlock()
	srv.mu.Unlock()

	srv.Stop()

	// Verify closedChan is closed, activeConns drained, H2 cleared, and pipe closed.
	select {
	case <-srv.closedChan:
	default:
		t.Fatal("expected closedChan to be closed even when running was already false")
	}
	srv.h2Mu.Lock()
	remLn, remSrv := srv.h2Listener, srv.h2Server
	srv.h2Mu.Unlock()
	if remLn != nil || remSrv != nil {
		t.Fatal("expected Stop to clear h2Listener and h2Server")
	}
	srv.connMu.Lock()
	remActive := len(srv.activeConns)
	srv.connMu.Unlock()
	if remActive != 0 {
		t.Fatalf("expected 0 activeConns after Stop, got %d", remActive)
	}
	if !srv.h2Stopped.Load() {
		t.Fatal("expected h2Stopped to be true after Stop")
	}
	// Peer write/read on c2 should fail immediately because c1 was closed.
	_ = c2.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	var b [1]byte
	if _, err := c2.Read(b[:]); err == nil {
		t.Fatal("expected c1 pipe to be closed by Stop")
	}

	// Verify detachH2Server clears live H2 state atomically so a later Restart H2 is untouched.
	srv.h2Stopped.Store(false)
	ln1, srv1, conns1 := srv.detachH2Server()
	if ln1 != nil || srv1 != nil || len(conns1) != 0 {
		t.Fatal("expected nothing left to detach")
	}
	newLn, newSrv := srv.ensureH2Server()
	if newLn == nil || newSrv == nil {
		t.Fatal("expected fresh H2 server after restart")
	}
	// Closing previously detached (empty) handles must not disturb newSrv.
	srv.closeDetachedH2Server(ln1, srv1, conns1)
	srv.h2Mu.Lock()
	if srv.h2Server != newSrv || srv.h2Listener != newLn {
		srv.h2Mu.Unlock()
		t.Fatal("closing stale detached H2 handles disturbed restarted H2 server")
	}
	srv.h2Mu.Unlock()
	srv.stopH2Server()
}

func TestDetachH2Server_ClosesListenerAndDrainsQueuedConn(t *testing.T) {
	cfgMgr := config.NewManager("")
	stats := telemetry.NewStats()
	defer stats.Close()
	srv := NewProxyServer(cfgMgr, nil, nil, stats)

	ln := newConnFeedListener()
	c1, c2 := net.Pipe()
	defer c2.Close()

	// Seed a queued connection that has not been accepted by http.Server.Serve yet.
	srv.h2Meta.Store(c1, h2ConnMeta{rawConn: c1})
	if !ln.Enqueue(c1) {
		t.Fatal("expected initial Enqueue to succeed")
	}

	srv.h2Mu.Lock()
	srv.h2Listener = ln
	srv.h2Mu.Unlock()

	detachedLn, detachedSrv, conns := srv.detachH2Server()

	// A late handoffH2Conn holding the detached listener must fail Enqueue immediately
	// because detachH2Server closed ln before sweeping h2Meta and draining ln.ch.
	late1, late2 := net.Pipe()
	defer late1.Close()
	defer late2.Close()
	if detachedLn.Enqueue(late1) {
		t.Fatal("expected Enqueue on detached listener to fail immediately after detachH2Server")
	}

	srv.closeDetachedH2Server(detachedLn, detachedSrv, conns)

	// Queued c1 must be drained, removed from h2Meta, and closed.
	if _, ok := srv.h2Meta.Load(c1); ok {
		t.Fatal("expected drained connection removed from h2Meta")
	}
	_ = c2.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	var b [1]byte
	if _, err := c2.Read(b[:]); err == nil {
		t.Fatal("expected queued connection c1 to be closed by detach+close")
	}
}
