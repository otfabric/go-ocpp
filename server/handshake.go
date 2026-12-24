// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/internal/obsq"
)

// acceptCounts are the counts of Stats that the acceptors of a Server keep
// (Stats documents each).
type acceptCounts struct {
	pending                          atomic.Int64
	refused, timedOut, closedPending atomic.Uint64
	tlsRunning                       atomic.Int64
	tlsAbandoned                     atomic.Uint64
}

// acceptor is the listener that Serve, ListenAndServe and ServeWith give
// their http.Server. It accepts the connections of the listener itself and
// counts each from accept until its request reaches the handler
// (http.StateActive, which ConnState reports): at most max such
// connections at a time. It also counts each connection, whatever it is
// doing, until it is closed, for its source: one source (sourceOf) has at
// most share connections open. A connection past either is closed at once
// and counted (Stats.ConnectionsRefused).
//
// One deadline, WithHandshakeTimeout from accept, bounds the TLS handshake
// (with WithTLS) and the request headers together: a connection whose
// request has not reached the handler then is closed (Stats.
// ConnectionsTimedOut), however its bytes arrive. A connection that goes
// back to waiting for a request (http.StateIdle) is counted, with a
// deadline from then, again.
//
// With WithTLS the handshake of each connection runs on a goroutine of its
// own; its context ends at the deadline, or when the listener is closed,
// and the connection is closed then, also while a callback of the
// tls.Config (GetCertificate, VerifyPeerCertificate, ...) ignores the
// context; such a callback keeps its place until it returns.
type acceptor struct {
	raw        net.Listener
	cfg        *tls.Config // nil: no TLS
	timeout    time.Duration
	max, share int
	log        *slog.Logger
	metrics    ocpp.Metrics
	counts     *acceptCounts
	// keepAliveCfg is set on every TCP connection (keepAlive); the first
	// that the platform cannot take in full is logged once.
	keepAliveCfg  net.KeepAliveConfig
	keepAliveWarn sync.Once

	// ctx ends when the listener is closed, and with it every handshake.
	ctx    context.Context
	cancel context.CancelFunc
	// out carries what the http.Server accepts: a connection, or an error
	// of the listener.
	out       chan accepted
	closeOnce sync.Once
	closeErr  error
	// accepting is closed when accept has returned.
	accepting chan struct{}

	mu     sync.Mutex
	closed bool
	// pending holds the connections whose request has not reached the
	// handler; held counts them, and the TLS handshakes whose connection
	// was closed while they still run (a tls.Config callback that ignores
	// its context): such a handshake keeps its place until it returns.
	pending  map[*admittedConn]struct{}
	held     int
	bySource map[string]int
	// inflight holds the handshakes in progress, each with whether it has
	// been counted as abandoned.
	inflight map[*handshaking]bool
}

// handshaking is one TLS handshake in progress.
type handshaking struct{}

type accepted struct {
	conn net.Conn
	err  error
}

// admittedConn is a connection the acceptor has admitted. Closing it gives
// back its source's place.
type admittedConn struct {
	net.Conn
	a   *acceptor
	src string

	// Guarded by a.mu. pending: its request has not reached the handler;
	// gen numbers the deadlines it is given, so that a timer of an earlier
	// one does nothing; stopHandshake ends its TLS handshake while it runs
	// (nil when none runs); stuck: the handshake runs on, holding its place
	// in held, after the connection stopped being pending; released: the
	// connection has been closed (its source's place is given back once
	// no handshake runs).
	pending       bool
	gen           uint64
	timer         *time.Timer
	stopHandshake context.CancelCauseFunc
	stuck         bool
	released      bool
}

// errHeaderDeadline is the cause of the end of a TLS handshake at the
// deadline of its connection.
var errHeaderDeadline = fmt.Errorf("the handshake timeout passed: %w", context.DeadlineExceeded)

// newAcceptor starts accepting on raw. Its goroutine ends when it is
// closed.
func newAcceptor(raw net.Listener, cfg *tls.Config, s *Server) *acceptor {
	ctx, cancel := context.WithCancel(context.Background())
	a := &acceptor{
		raw: raw, cfg: cfg, timeout: s.o.handshakeTimeout, max: s.o.maxStations, share: s.o.share, log: s.log, metrics: s.o.metrics,
		counts: &s.accept, keepAliveCfg: s.o.keepAlive, ctx: ctx, cancel: cancel, out: make(chan accepted),
		pending: map[*admittedConn]struct{}{}, bySource: map[string]int{}, inflight: map[*handshaking]bool{}, accepting: make(chan struct{}),
	}
	go a.accept()
	return a
}

// Accept implements net.Listener.
func (a *acceptor) Accept() (net.Conn, error) {
	select {
	case r := <-a.out:
		return r.conn, r.err
	case <-a.ctx.Done():
		return nil, net.ErrClosed
	}
}

// Close implements net.Listener: it closes the listener, closes every
// connection whose request has not reached the handler, the TLS handshakes
// in progress included, and returns once no connection is accepted any
// more. A callback of the tls.Config that ignores its context is not
// waited for.
func (a *acceptor) Close() error {
	a.closeOnce.Do(func() {
		// Counted before the end of the listener is seen, so that the
		// counts are right when Serve returns.
		a.mu.Lock()
		a.closed = true
		for h := range a.inflight {
			a.abandonLocked(h)
		}
		conns := make([]*admittedConn, 0, len(a.pending))
		for c := range a.pending {
			a.handedLocked(c)
			a.counts.closedPending.Add(1)
			conns = append(conns, c)
		}
		a.mu.Unlock()
		a.cancel()
		a.closeErr = a.raw.Close()
		for _, c := range conns {
			_ = c.Close()
		}
		<-a.accepting
	})
	return a.closeErr
}

// Addr implements net.Listener.
func (a *acceptor) Addr() net.Addr { return a.raw.Addr() }

// accept admits the connections of the listener until it is closed. It
// calls no code of the application.
func (a *acceptor) accept() {
	defer close(a.accepting)
	for {
		conn, err := a.raw.Accept()
		if err != nil {
			select {
			case a.out <- accepted{err: err}:
			case <-a.ctx.Done():
				return
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		a.admit(conn)
	}
}

// admit counts conn and hands it to the http.Server, after its TLS
// handshake with WithTLS, if the budget and its source's share have room,
// and closes it otherwise.
func (a *acceptor) admit(conn net.Conn) {
	remote := conn.RemoteAddr().String()
	src := sourceOf(remote)
	a.mu.Lock()
	var err error
	switch {
	case a.closed:
		a.mu.Unlock()
		a.counts.closedPending.Add(1)
		_ = conn.Close()
		return
	case a.held >= a.max:
		err = fmt.Errorf("%w: %d connections wait for their request", ErrStationLimit, a.held)
	case a.bySource[src] >= a.share:
		err = fmt.Errorf("%w: %d connections from %s", ErrStationLimit, a.bySource[src], src)
	}
	if err != nil {
		a.mu.Unlock()
		_ = conn.Close()
		a.counts.refused.Add(1)
		a.report(remote, "accept", err)
		return
	}
	c := &admittedConn{Conn: conn, a: a, src: src}
	a.bySource[src]++
	a.pendingLocked(c)
	if a.cfg == nil {
		a.mu.Unlock()
		a.keepAlive(conn)
		if a.deliver(c) != nil {
			_ = c.Close() // Close counted it
		}
		return
	}
	ctx, cancel := context.WithCancelCause(a.ctx)
	c.stopHandshake = cancel
	h := &handshaking{}
	a.inflight[h] = false
	a.counts.tlsRunning.Add(1)
	a.mu.Unlock()
	a.keepAlive(conn)
	go a.handshake(ctx, cancel, c, h)
}

// pendingLocked counts c as a connection whose request has not reached the
// handler, with a deadline WithHandshakeTimeout from now. a.mu is held.
func (a *acceptor) pendingLocked(c *admittedConn) {
	c.pending = true
	c.gen++
	gen := c.gen
	a.pending[c] = struct{}{}
	a.held++
	a.counts.pending.Add(1)
	c.timer = time.AfterFunc(a.timeout, func() { a.expire(c, gen) })
}

// handedLocked ends the count of c as pending, and reports whether it was.
// While its TLS handshake runs, it keeps its place in held. a.mu is held.
func (a *acceptor) handedLocked(c *admittedConn) bool {
	if !c.pending {
		return false
	}
	c.pending = false
	delete(a.pending, c)
	c.timer.Stop()
	if c.stopHandshake != nil {
		c.stuck = true
		return true
	}
	a.held--
	a.counts.pending.Add(-1)
	return true
}

// handshakeEndedLocked records that the TLS handshake of c has returned:
// the places it kept are given back. a.mu is held.
func (a *acceptor) handshakeEndedLocked(c *admittedConn) {
	c.stopHandshake = nil
	if c.stuck {
		c.stuck = false
		a.held--
		a.counts.pending.Add(-1)
	}
	if c.released {
		a.dropSourceLocked(c)
	}
}

// dropSourceLocked gives back the place of c in its source's share. a.mu
// is held.
func (a *acceptor) dropSourceLocked(c *admittedConn) {
	if a.bySource[c.src]--; a.bySource[c.src] <= 0 {
		delete(a.bySource, c.src)
	}
}

// expire closes c, whose deadline gen has passed, if its request has not
// reached the handler.
func (a *acceptor) expire(c *admittedConn, gen uint64) {
	a.mu.Lock()
	if c.gen != gen || !a.handedLocked(c) {
		a.mu.Unlock()
		return
	}
	a.counts.timedOut.Add(1)
	stop := c.stopHandshake
	a.mu.Unlock()
	if stop != nil {
		// The handshake reports the end of the connection.
		stop(errHeaderDeadline)
		_ = c.Close()
		return
	}
	_ = c.Close()
	a.report(c.RemoteAddr().String(), "timeout",
		fmt.Errorf("%w: no request within the handshake timeout (%s) of the connection's accept", ocpp.ErrTimeout, a.timeout))
}

// connState follows the connections of the acceptor through the
// http.Server (http.Server.ConnState): a request that reaches the handler
// ends the count of its connection as pending; a connection that waits
// for another request is counted again, with a deadline from then, or
// closed if the budget has no room.
func (a *acceptor) connState(nc net.Conn, st http.ConnState) {
	if tc, ok := nc.(*tls.Conn); ok {
		nc = tc.NetConn()
	}
	c, ok := nc.(*admittedConn)
	if !ok || c.a != a {
		return
	}
	switch st {
	case http.StateActive:
		a.mu.Lock()
		a.handedLocked(c)
		a.mu.Unlock()
	case http.StateIdle:
		a.mu.Lock()
		if c.released || c.pending || a.closed {
			a.mu.Unlock()
			return
		}
		if n := a.held; n >= a.max {
			a.mu.Unlock()
			_ = c.Close()
			a.counts.refused.Add(1)
			a.report(c.RemoteAddr().String(), "accept", fmt.Errorf("%w: %d connections wait for their request", ErrStationLimit, n))
			return
		}
		a.pendingLocked(c)
		a.mu.Unlock()
	case http.StateNew, http.StateHijacked, http.StateClosed:
		// Counted from accept (admit), handed over at StateActive, and
		// given back by Close, which the http.Server or the session calls.
	}
}

// Close closes the connection and gives back its source's place, once
// its TLS handshake, if one runs, has returned.
func (c *admittedConn) Close() error {
	a := c.a
	a.mu.Lock()
	if !c.released {
		c.released = true
		a.handedLocked(c)
		if c.stopHandshake == nil {
			a.dropSourceLocked(c)
		}
	}
	a.mu.Unlock()
	return c.Conn.Close()
}

// handshake runs the TLS handshake of c and hands the connection to the
// http.Server. Its context ends at the deadline of c, or when the listener
// is closed.
func (a *acceptor) handshake(ctx context.Context, cancel context.CancelCauseFunc, c *admittedConn, h *handshaking) {
	defer cancel(nil)
	// The end of the context closes the connection, also while a callback
	// that ignores the context runs; the callback keeps the place until it
	// returns. The handshake is counted as abandoned then, once (Close may
	// have counted it): nothing waits for it any more.
	fired := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(fired)
		a.mu.Lock()
		a.abandonLocked(h)
		a.mu.Unlock()
		_ = c.Conn.Close()
	})
	tc := tls.Server(c, a.cfg)
	err := tc.HandshakeContext(ctx)
	if !stop() {
		// The deadline, or Close, closed the connection: once that has
		// been counted, h may leave inflight.
		<-fired
		err = context.Cause(ctx)
	}
	a.mu.Lock()
	delete(a.inflight, h)
	a.handshakeEndedLocked(c)
	a.mu.Unlock()
	a.counts.tlsRunning.Add(-1)
	if err == nil {
		err = a.deliver(tc)
	}
	if err != nil {
		_ = c.Close()
		a.report(c.RemoteAddr().String(), "tls", fmt.Errorf("TLS handshake: %w", err))
	}
}

// deliver hands conn to the http.Server, unless the listener is closed
// first.
func (a *acceptor) deliver(conn net.Conn) error {
	select {
	case a.out <- accepted{conn: conn}:
		return nil
	case <-a.ctx.Done():
		return ocpp.ErrClosed
	}
}

// abandonLocked counts the handshake h as abandoned, once. a.mu is held.
func (a *acceptor) abandonLocked(h *handshaking) {
	if !a.inflight[h] {
		a.inflight[h] = true
		a.counts.tlsAbandoned.Add(1)
	}
}

// report reports a connection that did not reach the handler, for the
// reason kind. It is a refusal before the Authenticator: the reports of
// one source and kind hold at most obsq.Share places of the observation
// queue, past which they are counted (Stats.ObservationsCoalesced). It
// does not wait: the observations are queued.
func (a *acceptor) report(addr, kind string, err error) {
	c := obsq.Refusal(sourceOf(addr), kind)
	obsq.ConnectFailed(a.metrics, c, ocpp.ConnInfo{Role: ocpp.CSMS, RemoteAddr: addr}, err)
	a.log.Log(obsq.WithClass(context.Background(), c), slog.LevelWarn, "connection refused", "remote", addr, "error", err)
}

// noSource is the source of every connection whose remote address is not
// an IP address (with or without a port): they share one.
const noSource = "(no IP address)"

// sourceOf is the source a connection's share is counted for, given its
// remote address: its IPv4 address (an IPv4-mapped IPv6 address is its
// IPv4 address), or the /64 of its IPv6 address. Every address that is not
// an IP address, with or without a port, is one source, noSource.
func sourceOf(addr string) string {
	var ip netip.Addr
	if ap, err := netip.ParseAddrPort(addr); err == nil {
		ip = ap.Addr()
	} else if ip, err = netip.ParseAddr(addr); err != nil {
		return noSource
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is4() {
		return ip.String()
	}
	p, _ := ip.Prefix(64)
	return p.String()
}

// shareOf is the most of a budget of n that one key may hold: an eighth,
// at least one.
func shareOf(n int) int { return max(1, n/8) }

// defaultShare is the default of WithMaxStationsPerSource for a total of
// n: one with one or two stations, and with three or more an eighth, at
// least two (room for a station that reconnects while its previous
// connection is open), and always below the total.
func defaultShare(n int) int {
	if n <= 2 {
		return 1
	}
	return min(n-1, max(2, n/8))
}
