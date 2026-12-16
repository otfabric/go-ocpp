// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-ocpp"
)

// pipeListener is a listener of in-memory connections (net.Pipe), so that
// a server can run in a synctest bubble.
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

func (l *pipeListener) Addr() net.Addr { return addr("pipe") }

// remoteConn is the server's end of a pipe, with a remote address of its
// own, so that every connection is a source of its own.
type remoteConn struct {
	net.Conn
	remote addr
}

func (c remoteConn) RemoteAddr() net.Addr { return c.remote }

// peer is the station's end of one connection that never becomes a
// session. closed is closed when the server has closed the connection.
type peer struct {
	name   string
	closed chan struct{}
}

// open connects to l as remote and runs station on the station's end; the
// connection counts as closed when station returns.
func (l *pipeListener) open(name, remote string, station func(net.Conn)) *peer {
	s, c := net.Pipe()
	l.conns <- remoteConn{Conn: c, remote: addr(remote)}
	p := &peer{name: name, closed: make(chan struct{})}
	go func() {
		defer close(p.closed)
		defer func() { _ = s.Close() }()
		station(s)
	}()
	return p
}

// drainConn reads c until the server closes it.
func drainConn(c net.Conn) { _, _ = io.Copy(io.Discard, c) }

// sends writes req and reads until the server closes the connection.
func sends(req string) func(net.Conn) {
	return func(c net.Conn) {
		go func() { _, _ = io.WriteString(c, req) }()
		drainConn(c)
	}
}

const upgrade = "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n"

func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "csms"}, DNSNames: []string{"csms"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// gatedAuth allows every station, but holds the decision for AUTH until
// release is closed, ignoring its context.
type gatedAuth struct{ release chan struct{} }

func (a *gatedAuth) Authenticate(_ context.Context, r ConnectRequest) error {
	if r.StationID == "AUTH" {
		<-a.release
	}
	return nil
}

// libraryGoroutines returns the stacks of the goroutines that run code of
// the library or of net/http and crypto/tls, other than the test's
// Authenticator, which ignores its context, the test and its stations.
func libraryGoroutines() []string {
	buf := make([]byte, 4<<20)
	buf = buf[:runtime.Stack(buf, true)]
	head := regexp.MustCompile(`^goroutine \d+ `)
	var out []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		if !head.MatchString(g) || strings.Contains(g, "server.(*gatedAuth)") || strings.Contains(g, "go-ocpp/server.Test") ||
			strings.Contains(g, "server.(*pipeListener).open") {
			continue
		}
		// The runtime's own goroutines that run cleanups and finalizers, such
		// as crypto/tls's certificate cache evicting an entry, are not the
		// library's.
		if strings.Contains(g, "runtime.runCleanups(") || strings.Contains(g, "runtime.runfinq(") {
			continue
		}
		if strings.Contains(g, "go-ocpp/server.") || strings.Contains(g, "go-ocpp/internal/") || strings.Contains(g, "net/http.") ||
			strings.Contains(g, "crypto/tls.") {
			out = append(out, g)
		}
	}
	return out
}

// unregistered starts a server without TLS and one with, each serving on
// a pipeListener, and opens to them connections that never become a
// session: silent, with a request line and no end of the headers, with a
// refused request whose body never comes, waiting for an Authenticator
// that ignores its context (until release is closed), offering no
// supported subprotocol and never answering the close, and to the TLS
// server, silent before and after the TLS handshake.
func unregistered(t *testing.T, timeout time.Duration, release chan struct{}) (servers []*Server, peers []*peer) {
	t.Helper()
	cert := selfSigned(t)
	common := []Option{WithHandler(ocpp.V16, ocpp.DispatcherFunc(nil)), WithAuthenticator(&gatedAuth{release: release}),
		WithHandshakeTimeout(timeout)}
	plain, err := New(common...)
	if err != nil {
		t.Fatal(err)
	}
	secure, err := New(append(common, WithTLS(&tls.Config{Certificates: []tls.Certificate{cert}}))...)
	if err != nil {
		t.Fatal(err)
	}
	pl, tl := newPipeListener(), newPipeListener()
	go func() { _ = plain.Serve(pl) }()
	go func() { _ = secure.Serve(tl) }()
	peers = []*peer{
		pl.open("silent", "10.0.0.1:1", drainConn),
		pl.open("partial headers", "10.0.0.2:1", sends("GET /ocpp/HDR HTTP/1.1\r\nHost: csms\r\n")),
		pl.open("refused, body withheld", "10.0.0.3:1", sends("POST / HTTP/1.1\r\nHost: csms\r\nContent-Length: 64\r\n\r\n")),
		pl.open("waiting for the Authenticator", "10.0.0.4:1",
			sends("GET /ocpp/AUTH HTTP/1.1\r\nHost: csms\r\n"+upgrade+"Sec-WebSocket-Protocol: ocpp1.6\r\n\r\n")),
		pl.open("no supported subprotocol, close not answered", "10.0.0.5:1",
			sends("GET /ocpp/NOSUB HTTP/1.1\r\nHost: csms\r\n"+upgrade+"Sec-WebSocket-Protocol: ocpp9.9\r\n\r\n")),
		tl.open("TLS, silent", "10.0.0.6:1", drainConn),
		tl.open("TLS handshake done, silent", "10.0.0.7:1", func(c net.Conn) {
			tc := tls.Client(c, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // a test of the server's bounds
			if tc.Handshake() == nil {
				drainConn(tc)
			}
		}),
	}
	return []*Server{plain, secure}, peers
}

// isClosed reports whether the server has closed p's connection.
func isClosed(p *peer) bool {
	select {
	case <-p.closed:
		return true
	default:
		return false
	}
}

// A connection that never becomes a session is closed by the server
// within WithHandshakeTimeout, whatever the station does or does not send,
// and leaves no goroutine of the library behind; an Authenticator that
// ignores its context runs on, and nothing waits for it. The bubble's
// clock moves only when every goroutine waits.
func TestUnregisteredConnectionsBoundedByHandshakeTimeout(t *testing.T) {
	const timeout = 2 * time.Second
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		servers, peers := unregistered(t, timeout, release)
		time.Sleep(timeout - time.Millisecond)
		synctest.Wait()
		for _, p := range peers[:2] {
			if isClosed(p) {
				t.Errorf("%s: closed before the handshake timeout", p.name)
			}
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		for _, p := range peers {
			if !isClosed(p) {
				t.Errorf("%s: open at the handshake timeout", p.name)
			}
		}
		for _, s := range servers {
			_ = s.Close()
		}
		synctest.Wait()
		if left := libraryGoroutines(); len(left) > 0 {
			t.Errorf("goroutines of the library left:\n%s", strings.Join(left, "\n\n"))
		}
		close(release)
	})
}

// Close ends every connection that is not a session, without waiting for
// the handshake timeout: once it has returned, nothing of the library
// waits for anything (the bubble's clock does not move), and no goroutine
// of the library is left, but the Authenticator's, which runs code of the
// application and is not waited for.
func TestCloseEndsUnregisteredConnections(t *testing.T) {
	const timeout = 2 * time.Second
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		servers, peers := unregistered(t, timeout, release)
		time.Sleep(timeout / 2) // the refused request is over
		synctest.Wait()
		for _, p := range peers {
			if want := p.name == "refused, body withheld"; isClosed(p) != want {
				t.Fatalf("%s: closed %v before Close, want %v", p.name, !want, want)
			}
		}
		start := time.Now()
		for _, s := range servers {
			if err := s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		}
		took := time.Since(start)
		if took >= timeout/10 {
			t.Fatalf("Close took %v", took)
		}
		synctest.Wait()
		if moved := time.Since(start) - took; moved != 0 {
			t.Fatalf("the clock moved %v after Close returned", moved)
		}
		for _, p := range peers {
			if !isClosed(p) {
				t.Errorf("%s: open after Close", p.name)
			}
		}
		if left := libraryGoroutines(); len(left) > 0 {
			t.Errorf("goroutines of the library left after Close:\n%s", strings.Join(left, "\n\n"))
		}
		close(release)
		synctest.Wait()
		if left := libraryGoroutines(); len(left) > 0 {
			t.Errorf("goroutines of the library left after the Authenticator returned:\n%s", strings.Join(left, "\n\n"))
		}
	})
}
