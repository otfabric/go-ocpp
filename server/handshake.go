// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/internal/obsq"
)

// maxQueuedRefusals is how many refused handshakes wait to be reported;
// past it they are counted and reported together.
const maxQueuedRefusals = 64

// tlsAcceptor is the listener that ListenAndServe and Serve give their
// http.Server with WithTLS. It accepts the connections of the listener
// itself and runs the TLS handshake of each on a goroutine of its own,
// admitted to a budget: at most max handshakes at a time, of which one
// source (an IPv4 address, or an IPv6 /64) has at most share. A
// connection past either is closed at once. The handshake's context ends
// at WithHandshakeTimeout, or when the listener is closed, and the
// connection is closed then, also while a callback of the tls.Config
// (GetCertificate, VerifyPeerCertificate, ...) ignores the context; such a
// callback keeps its place in the budget until it returns. Only a
// connection whose handshake has completed reaches the http.Server.
type tlsAcceptor struct {
	raw        net.Listener
	cfg        *tls.Config
	timeout    time.Duration
	max, share int
	log        *slog.Logger
	metrics    ocpp.Metrics
	// running and abandoned are the server's (Stats.TLSHandshakesRunning,
	// Stats.TLSHandshakesAbandoned).
	running   *atomic.Int64
	abandoned *atomic.Uint64

	// ctx ends when the listener is closed, and with it every handshake.
	ctx    context.Context
	cancel context.CancelFunc
	// out carries what the http.Server accepts: a connection whose
	// handshake has completed, or an error of the listener.
	out chan accepted
	// refusals carries the refused connections to the goroutine that
	// reports them, so that a Logger or Metrics that blocks does not
	// hold up accepting; overflow counts those that did not fit.
	refusals  chan refusal
	overflow  atomic.Int64
	closeOnce sync.Once
	closeErr  error
	// accepting is closed when accept has returned.
	accepting chan struct{}

	mu       sync.Mutex
	pending  int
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

type refusal struct {
	addr string
	err  error
}

// newTLSAcceptor starts accepting on raw. Its goroutines end when it is
// closed, the reporter once it has reported what was refused.
func newTLSAcceptor(raw net.Listener, cfg *tls.Config, timeout time.Duration, budget int, log *slog.Logger, metrics ocpp.Metrics,
	running *atomic.Int64, abandoned *atomic.Uint64) *tlsAcceptor {
	ctx, cancel := context.WithCancel(context.Background())
	a := &tlsAcceptor{
		raw: raw, cfg: cfg, timeout: timeout, max: budget, share: shareOf(budget), log: log, metrics: metrics,
		running: running, abandoned: abandoned,
		ctx: ctx, cancel: cancel, out: make(chan accepted), refusals: make(chan refusal, maxQueuedRefusals),
		bySource: make(map[string]int), inflight: make(map[*handshaking]bool), accepting: make(chan struct{}),
	}
	go a.accept()
	go a.report()
	return a
}

// Accept implements net.Listener.
func (a *tlsAcceptor) Accept() (net.Conn, error) {
	select {
	case r := <-a.out:
		return r.conn, r.err
	case <-a.ctx.Done():
		return nil, net.ErrClosed
	}
}

// Close implements net.Listener: it closes the listener, ends every
// handshake in progress and returns once no connection is accepted any
// more. A callback of the tls.Config that ignores its context is not
// waited for.
func (a *tlsAcceptor) Close() error {
	a.closeOnce.Do(func() {
		// Counted before the end of the listener is seen, so that the
		// counts are right when Serve returns.
		a.mu.Lock()
		for h := range a.inflight {
			a.abandonLocked(h)
		}
		a.mu.Unlock()
		a.cancel()
		a.closeErr = a.raw.Close()
		<-a.accepting
	})
	return a.closeErr
}

// Addr implements net.Listener.
func (a *tlsAcceptor) Addr() net.Addr { return a.raw.Addr() }

// accept admits the connections of the listener until it is closed. It
// calls no code of the application.
func (a *tlsAcceptor) accept() {
	defer close(a.accepting)
	defer close(a.refusals)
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

// admit starts the handshake of conn if the budget and its source's share
// have room, and closes it otherwise.
func (a *tlsAcceptor) admit(conn net.Conn) {
	src := sourceOf(conn.RemoteAddr().String())
	a.mu.Lock()
	var err error
	switch {
	case a.pending >= a.max:
		err = fmt.Errorf("%w: %d TLS handshakes in progress", ErrStationLimit, a.pending)
	case a.bySource[src] >= a.share:
		err = fmt.Errorf("%w: %d TLS handshakes in progress from %s", ErrStationLimit, a.bySource[src], src)
	default:
		a.pending++
		a.bySource[src]++
		a.running.Add(1)
	}
	a.mu.Unlock()
	if err != nil {
		_ = conn.Close()
		select {
		case a.refusals <- refusal{addr: conn.RemoteAddr().String(), err: err}:
		default:
			a.overflow.Add(1)
		}
		return
	}
	go a.handshake(conn, src)
}

// handshake runs the TLS handshake of conn and hands the connection to the
// http.Server. It gives back its place in the budget when the handshake
// has failed, or the connection has been handed over or closed.
func (a *tlsAcceptor) handshake(conn net.Conn, src string) {
	ctx, cancel := context.WithTimeout(a.ctx, a.timeout)
	defer cancel()
	h := &handshaking{}
	a.mu.Lock()
	a.inflight[h] = false
	a.mu.Unlock()
	// The deadline closes the connection, also while a callback that
	// ignores the context runs; the callback keeps the place until it
	// returns. The handshake is counted as abandoned then, once (Close may
	// have counted it): nothing waits for it any more.
	fired := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(fired)
		a.mu.Lock()
		a.abandonLocked(h)
		a.mu.Unlock()
		_ = conn.Close()
	})
	tc := tls.Server(conn, a.cfg)
	err := tc.HandshakeContext(ctx)
	if !stop() {
		// The deadline, or Close, closed the connection: once that has
		// been counted, h may leave inflight.
		<-fired
		err = ctx.Err()
	}
	if err == nil {
		err = a.deliver(tc)
	}
	a.mu.Lock()
	delete(a.inflight, h)
	a.mu.Unlock()
	a.release(src)
	if err != nil {
		_ = conn.Close()
		a.failed(conn.RemoteAddr().String(), fmt.Errorf("TLS handshake: %w", err))
	}
}

// deliver hands conn to the http.Server, unless the listener is closed
// first.
func (a *tlsAcceptor) deliver(conn net.Conn) error {
	select {
	case a.out <- accepted{conn: conn}:
		return nil
	case <-a.ctx.Done():
		return ocpp.ErrClosed
	}
}

// abandonLocked counts the handshake h as abandoned, once. a.mu is held.
func (a *tlsAcceptor) abandonLocked(h *handshaking) {
	if !a.inflight[h] {
		a.inflight[h] = true
		a.abandoned.Add(1)
	}
}

func (a *tlsAcceptor) release(src string) {
	a.running.Add(-1)
	a.mu.Lock()
	a.pending--
	if a.bySource[src]--; a.bySource[src] == 0 {
		delete(a.bySource, src)
	}
	a.mu.Unlock()
}

// failed reports a connection that did not reach the http.Server. It is
// a refusal before the Authenticator: the reports of one source hold at
// most obsq.Share places of the observation queue.
func (a *tlsAcceptor) failed(addr string, err error) {
	c := obsq.Refusal(sourceOf(addr), "tls")
	obsq.ConnectFailed(a.metrics, c, ocpp.ConnInfo{Role: ocpp.CSMS, RemoteAddr: addr}, err)
	a.log.Log(obsq.WithClass(context.Background(), c), slog.LevelWarn, "connection refused", "remote", addr, "error", err)
}

// report reports the refused connections, off the goroutine that accepts.
func (a *tlsAcceptor) report() {
	for r := range a.refusals {
		a.failed(r.addr, r.err)
		a.reportOverflow()
	}
	a.reportOverflow()
}

func (a *tlsAcceptor) reportOverflow() {
	n := a.overflow.Swap(0)
	c := obsq.Refusal("", "tls")
	for range n {
		obsq.ConnectFailed(a.metrics, c, ocpp.ConnInfo{Role: ocpp.CSMS}, fmt.Errorf("%w: TLS handshakes in progress", ErrStationLimit))
	}
	if n > 0 {
		a.log.Warn("connections refused", "count", n, "error", ErrStationLimit)
	}
}

// sourceOf is the source a connection's share of a budget (the TLS
// handshakes, the requests waiting for the Authenticator) is counted for,
// given its remote address: its IPv4 address, or the /64 of its IPv6
// address. An address that is not an IP address and port is a source of
// its own.
func sourceOf(addr string) string {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return addr
	}
	ip := ap.Addr().Unmap().WithZone("")
	if ip.Is4() {
		return ip.String()
	}
	p, _ := ip.Prefix(64)
	return p.String()
}

// shareOf is the most of a budget of n that one source may hold: an
// eighth, at least one.
func shareOf(n int) int { return max(1, n/8) }
