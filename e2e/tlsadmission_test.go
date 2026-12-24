// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/server"
)

// pipeListener is a listener whose connections are net.Pipes with the
// remote address the test gives: several sources on one host.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4443} }

// dial connects from ip and returns the station's end.
func (l *pipeListener) dial(t *testing.T, ip string) net.Conn {
	t.Helper()
	station, csms := net.Pipe()
	select {
	case l.conns <- fromConn{Conn: csms, remote: &net.TCPAddr{IP: net.ParseIP(ip), Port: 40000}}:
	case <-l.done:
		t.Fatal("dial: the listener is closed")
	}
	return station
}

type fromConn struct {
	net.Conn
	remote net.Addr
}

func (c fromConn) RemoteAddr() net.Addr { return c.remote }

// slowCerts is a tls.Config whose GetCertificate, for the server name
// "slow", says so on entered and waits for release whatever its context
// says; for "polite" it waits for its context. Other names get the
// certificate at once.
type slowCerts struct {
	cert     tls.Certificate
	entered  chan string
	release  chan struct{}
	returned chan struct{}
}

func newSlowCerts(t *testing.T, p *pki) *slowCerts {
	return &slowCerts{cert: p.issue(t, "csms", true), entered: make(chan string, 256), release: make(chan struct{}), returned: make(chan struct{}, 256)}
}

func (s *slowCerts) config() *tls.Config {
	return &tls.Config{GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		switch hello.ServerName {
		case "slow":
			s.entered <- hello.Conn.RemoteAddr().String()
			<-s.release
			s.returned <- struct{}{}
			return nil, errors.New("released")
		case "polite":
			s.entered <- hello.Conn.RemoteAddr().String()
			<-hello.Context().Done()
			s.returned <- struct{}{}
			return nil, hello.Context().Err()
		}
		return &s.cert, nil
	}}
}

// refusals records what OnConnectFailed is told; with hold set, the first
// call waits for it to be closed.
type refusals struct {
	ocpp.NopMetrics
	errs chan error
	hold chan struct{}
	once sync.Once
}

func newRefusals() *refusals { return &refusals{errs: make(chan error, 1024)} }

func (r *refusals) OnConnectFailed(_ ocpp.ConnInfo, err error) {
	if r.hold != nil {
		r.once.Do(func() { <-r.hold })
	}
	r.errs <- err
}

// next returns the next error reported that matches target.
func (r *refusals) next(t *testing.T, target error) error {
	t.Helper()
	for err := range r.errs {
		if errors.Is(err, target) {
			return err
		}
	}
	return nil
}

func serveTLS(t *testing.T, cfg *tls.Config, metrics ocpp.Metrics, opts ...server.Option) (*server.Server, *pipeListener, func()) {
	t.Helper()
	opts = append(opts, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithTLS(cfg), server.WithMetrics(metrics))
	srv, err := server.New(opts...)
	if err != nil {
		t.Fatal(err)
	}
	ln := newPipeListener()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	stop := func() {
		t.Helper()
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		if err := <-served; !errors.Is(err, ocpp.ErrClosed) {
			t.Errorf("Serve: %v", err)
		}
	}
	return srv, ln, stop
}

// handshake runs a station's TLS handshake on conn, closes conn and
// returns the handshake's error. (A net.Pipe has no buffer: a station end
// left open would hold the server's close_notify at Shutdown.)
func handshake(conn net.Conn, p *pki, name string) error {
	defer func() { _ = conn.Close() }()
	return tls.Client(conn, &tls.Config{ServerName: name, RootCAs: p.caPool}).Handshake()
}

// startHandshake runs handshake on a goroutine of its own.
func startHandshake(conn net.Conn, p *pki, name string) <-chan error {
	done := make(chan error, 1)
	go func() { done <- handshake(conn, p, name) }()
	return done
}

// One source cannot take more than its share of the handshakes (an
// eighth of WithMaxStations): its next connection is closed at once and
// counted, and another source's handshake completes while its slow
// handshakes wait.
func TestTLSHandshakeShareOfOneSource(t *testing.T) {
	p := newPKI(t)
	certs := newSlowCerts(t, p)
	failed := newRefusals()
	_, ln, stop := serveTLS(t, certs.config(), failed, server.WithMaxStations(16), server.WithHandshakeTimeout(time.Hour))

	var slow []<-chan error
	for range 2 {
		slow = append(slow, startHandshake(ln.dial(t, "10.0.0.1"), p, "slow"))
		<-certs.entered
	}
	if err := handshake(ln.dial(t, "10.0.0.1"), p, "slow"); err == nil {
		t.Error("a third slow handshake of one source completed")
	}
	if err := failed.next(t, server.ErrStationLimit); !strings.Contains(err.Error(), "from 10.0.0.1") {
		t.Errorf("the refusal reported: %v", err)
	}
	if err := handshake(ln.dial(t, "10.0.0.2"), p, "localhost"); err != nil {
		t.Errorf("another source's handshake while one source's wait: %v", err)
	}
	// An IPv6 source is its /64.
	slow = append(slow, startHandshake(ln.dial(t, "2001:db8::1"), p, "slow"), startHandshake(ln.dial(t, "2001:db8::2"), p, "slow"))
	<-certs.entered
	<-certs.entered
	if err := handshake(ln.dial(t, "2001:db8::3"), p, "slow"); err == nil {
		t.Error("a third slow handshake of one /64 completed")
	}
	close(certs.release)
	for _, done := range slow {
		if err := <-done; err == nil {
			t.Error("a slow handshake completed")
		}
	}
	stop()
}

// At WithMaxStations handshakes in progress, the next connection is
// closed at once, whatever its source, and every refusal is reported to
// OnConnectFailed, also while a report blocks.
func TestTLSHandshakeBudget(t *testing.T) {
	p := newPKI(t)
	certs := newSlowCerts(t, p)
	failed := newRefusals()
	failed.hold = make(chan struct{})
	_, ln, stop := serveTLS(t, certs.config(), failed, server.WithMaxStations(8), server.WithHandshakeTimeout(time.Hour))

	var slow []<-chan error
	for i := range 8 {
		slow = append(slow, startHandshake(ln.dial(t, "10.0.1."+string(rune('1'+i))), p, "slow"))
		<-certs.entered
	}
	const refused = 80 // more than wait to be reported
	for range refused {
		if err := handshake(ln.dial(t, "10.0.2.1"), p, "localhost"); err == nil {
			t.Fatal("a handshake past the budget completed")
		}
	}
	close(failed.hold)
	for i := range refused {
		if err := failed.next(t, server.ErrStationLimit); i == 0 && !strings.Contains(err.Error(), "8 connections wait for their request") {
			t.Errorf("the refusal reported: %v", err)
		}
	}
	close(certs.release)
	for _, done := range slow {
		if err := <-done; err == nil {
			t.Error("a slow handshake completed")
		}
	}
	stop()
}

// The handshake's deadline closes the connection while a GetCertificate
// that ignores its context still runs; that callback keeps its place in
// the budget until it returns, and the place is free again after.
func TestTLSHandshakeDeadlineClosesTheConnection(t *testing.T) {
	p := newPKI(t)
	certs := newSlowCerts(t, p)
	failed := newRefusals()
	_, ln, stop := serveTLS(t, certs.config(), failed, server.WithMaxStations(8), server.WithMaxStationsPerSource(1), server.WithHandshakeTimeout(200*time.Millisecond))

	held := startHandshake(ln.dial(t, "10.0.3.1"), p, "slow")
	<-certs.entered
	if err := <-held; err == nil {
		t.Fatal("the held handshake completed")
	}
	// The callback still runs, and keeps the source's one place.
	if err := handshake(ln.dial(t, "10.0.3.1"), p, "localhost"); err == nil {
		t.Error("a handshake while the source's place is held completed")
	}
	if err := failed.next(t, server.ErrStationLimit); err == nil {
		t.Error("the refusal was not reported")
	}
	close(certs.release)
	<-certs.returned
	if err := failed.next(t, context.DeadlineExceeded); err == nil {
		t.Error("the handshake's end was not reported")
	}
	if err := handshake(ln.dial(t, "10.0.3.1"), p, "localhost"); err != nil {
		t.Errorf("a handshake after the place was given back: %v", err)
	}
	stop()
}

// Shutdown ends the handshakes in progress: their connections are closed,
// a callback that waits for its context returns, and Serve returns. A
// callback that ignores its context is not waited for.
func TestShutdownEndsTLSHandshakes(t *testing.T) {
	p := newPKI(t)
	certs := newSlowCerts(t, p)
	_, ln, stop := serveTLS(t, certs.config(), newRefusals(), server.WithMaxStations(16), server.WithHandshakeTimeout(time.Hour))

	polite := startHandshake(ln.dial(t, "10.0.4.1"), p, "polite")
	<-certs.entered
	rude := startHandshake(ln.dial(t, "10.0.4.2"), p, "slow")
	<-certs.entered
	stop()
	<-certs.returned // the polite callback, while the other still runs
	for _, done := range []<-chan error{polite, rude} {
		if err := <-done; err == nil {
			t.Error("a handshake completed across Shutdown")
		}
	}
	close(certs.release)
	<-certs.returned
}
