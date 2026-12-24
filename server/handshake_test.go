// SPDX-License-Identifier: MIT

package server

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-ocpp"
)

type addr string

func (a addr) Network() string { return "test" }
func (a addr) String() string  { return string(a) }

func TestSourceOf(t *testing.T) {
	for in, want := range map[string]string{
		"10.0.0.1:443":            "10.0.0.1",
		"[::ffff:10.0.0.1]:443":   "10.0.0.1",
		"[2001:db8:1:2:3::4]:443": "2001:db8:1:2::/64",
		"[2001:db8:1:2::9]:1":     "2001:db8:1:2::/64",
		"[fe80::1%en0]:443":       "fe80::/64",
		"[2001:db8:1:3::4]:443":   "2001:db8:1:3::/64",
		"192.0.2.255:65535":       "192.0.2.255",
		"192.0.2.7":               "192.0.2.7",
		"2001:db8:1:4::1":         "2001:db8:1:4::/64",
		"::ffff:192.0.2.8":        "192.0.2.8",
		// Every address that is not an IP address is one source.
		"@a unix socket":           noSource,
		"":                         noSource,
		"pipe":                     noSource,
		"[2001:db8::1]:not a port": noSource,
	} {
		if got := sourceOf(in); got != want {
			t.Errorf("sourceOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// failingListener returns its errors from Accept, one per call, and then
// net.ErrClosed.
type failingListener struct {
	errs chan error
}

func (l *failingListener) Accept() (net.Conn, error) {
	if err, ok := <-l.errs; ok {
		return nil, err
	}
	return nil, net.ErrClosed
}

func (l *failingListener) Close() error   { return nil }
func (l *failingListener) Addr() net.Addr { return addr("test") }

func newTestAcceptor(t *testing.T, raw net.Listener) *acceptor {
	t.Helper()
	srv, err := New(WithHandler(ocpp.V16, ocpp.DispatcherFunc(nil)), WithoutAuthentication(), WithHandshakeTimeout(time.Hour), WithMaxStations(8))
	if err != nil {
		t.Fatal(err)
	}
	return newAcceptor(raw, &tls.Config{}, srv)
}

// An error of the listener reaches the http.Server, which decides whether
// to go on; net.ErrClosed ends accepting.
func TestTLSAcceptorPassesListenerErrors(t *testing.T) {
	errTemporary := errors.New("temporary")
	raw := &failingListener{errs: make(chan error, 1)}
	raw.errs <- errTemporary
	close(raw.errs)
	a := newTestAcceptor(t, raw)
	if _, err := a.Accept(); !errors.Is(err, errTemporary) {
		t.Errorf("first Accept: %v", err)
	}
	if _, err := a.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("second Accept: %v", err)
	}
	<-a.accepting
	if err := a.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if _, err := a.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Accept after Close: %v", err)
	}
}

// Close ends accepting also while an error of the listener waits for an
// Accept, and a handshake that completes after Close is not handed over.
func TestTLSAcceptorClose(t *testing.T) {
	raw := &failingListener{errs: make(chan error, 1)}
	raw.errs <- errors.New("nobody accepts this")
	a := newTestAcceptor(t, raw)
	if err := a.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	station, csms := net.Pipe()
	defer func() { _, _ = station.Close(), csms.Close() }()
	if err := a.deliver(csms); !errors.Is(err, ocpp.ErrClosed) {
		t.Errorf("deliver after Close: %v", err)
	}
}

// lateListener returns one connection from Accept once it is closed, and
// then net.ErrClosed: a connection accepted as the acceptor closes.
type lateListener struct {
	closed chan struct{}
	once   sync.Once
	conn   net.Conn
	given  bool
}

func (l *lateListener) Accept() (net.Conn, error) {
	<-l.closed
	if !l.given {
		l.given = true
		return l.conn, nil
	}
	return nil, net.ErrClosed
}

func (l *lateListener) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *lateListener) Addr() net.Addr { return addr("late") }

// A connection accepted after Close began is closed and counted; one that
// waits to be handed to the http.Server when Close begins too.
func TestAcceptorClosesWhatCloseFinds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, err := New(WithHandler(ocpp.V16, ocpp.DispatcherFunc(nil)), WithoutAuthentication())
		if err != nil {
			t.Fatal(err)
		}
		station, csms := net.Pipe()
		late := newAcceptor(&lateListener{closed: make(chan struct{}), conn: remoteConn{Conn: csms, remote: "192.0.2.1:1"}}, nil, srv)
		if err := late.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := station.Read(make([]byte, 1)); err == nil {
			t.Error("the connection accepted after Close is open")
		}
		// Nothing accepts from this one: its connection waits to be handed
		// over when Close begins.
		l := newPipeListener()
		waiting := newAcceptor(l, nil, srv)
		p := l.open("waiting", "192.0.2.2:1", drainConn)
		synctest.Wait()
		if srv.Stats().ConnectionsPending != 1 {
			t.Fatalf("ConnectionsPending %d", srv.Stats().ConnectionsPending)
		}
		_ = waiting.Close()
		synctest.Wait()
		if !isClosed(p) {
			t.Error("the connection waiting to be handed over is open after Close")
		}
		if st := srv.Stats(); st.PendingConnectionsClosed != 2 || st.ConnectionsPending != 0 {
			t.Errorf("PendingConnectionsClosed %d, ConnectionsPending %d; want 2, 0", st.PendingConnectionsClosed, st.ConnectionsPending)
		}
		_ = station.Close()
	})
}

// connState ignores connections that are not the acceptor's, and states
// that change nothing; a deadline that is no longer the connection's does
// nothing.
func TestAcceptorIgnores(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, err := New(WithHandler(ocpp.V16, ocpp.DispatcherFunc(nil)), WithoutAuthentication())
		if err != nil {
			t.Fatal(err)
		}
		l, other := newPipeListener(), newPipeListener()
		a, b := newAcceptor(l, nil, srv), newAcceptor(other, nil, srv)
		if a.Addr() != l.Addr() {
			t.Errorf("Addr %v, want the listener's %v", a.Addr(), l.Addr())
		}
		foreign, _ := net.Pipe()
		a.connState(foreign, http.StateActive)
		p := l.open("p", "192.0.2.1:1", drainConn)
		got, err := a.Accept()
		if err != nil {
			t.Fatal(err)
		}
		c := got.(*admittedConn)
		b.connState(c, http.StateActive) // another acceptor's
		a.connState(c, http.StateIdle)   // still pending
		a.mu.Lock()
		pending, gen := c.pending, c.gen
		a.mu.Unlock()
		if !pending {
			t.Fatal("another acceptor's ConnState, or StateIdle, ended the count")
		}
		a.connState(c, http.StateActive)
		a.expire(c, gen) // handed over: nothing to do
		a.connState(c, http.StateIdle)
		a.mu.Lock()
		gen = c.gen
		a.mu.Unlock()
		a.connState(c, http.StateActive)
		a.connState(c, http.StateIdle) // counted again, with a later deadline
		a.expire(c, gen)               // the earlier deadline
		if isClosed(p) || srv.Stats().ConnectionsTimedOut != 0 {
			t.Fatal("an earlier deadline closed the connection")
		}
		_ = c.Close()
		a.connState(c, http.StateIdle) // closed
		synctest.Wait()
		_ = a.Close()
		a.connState(c, http.StateIdle) // the acceptor closed
		_ = b.Close()
		_ = foreign.Close()
		if st := srv.Stats(); st.ConnectionsPending != 0 || st.ConnectionsTimedOut != 0 || st.PendingConnectionsClosed != 0 {
			t.Errorf("Stats %+v", st)
		}
	})
}
