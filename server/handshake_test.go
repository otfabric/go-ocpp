// SPDX-License-Identifier: MIT

package server

import (
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
)

type addr string

func (a addr) Network() string { return "test" }
func (a addr) String() string  { return string(a) }

func TestSourceOf(t *testing.T) {
	for in, want := range map[string]string{
		"10.0.0.1:443":             "10.0.0.1",
		"[::ffff:10.0.0.1]:443":    "10.0.0.1",
		"[2001:db8:1:2:3::4]:443":  "2001:db8:1:2::/64",
		"[2001:db8:1:2::9]:1":      "2001:db8:1:2::/64",
		"[fe80::1%en0]:443":        "fe80::/64",
		"@a unix socket":           "@a unix socket",
		"[2001:db8:1:3::4]:443":    "2001:db8:1:3::/64",
		"192.0.2.255:65535":        "192.0.2.255",
		"[2001:db8::1]:not a port": "[2001:db8::1]:not a port",
	} {
		if got := sourceOf(addr(in)); got != want {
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

func newTestAcceptor(raw net.Listener) *tlsAcceptor {
	return newTLSAcceptor(raw, &tls.Config{}, time.Hour, 8, slog.New(slog.DiscardHandler), ocpp.NopMetrics{})
}

// An error of the listener reaches the http.Server, which decides whether
// to go on; net.ErrClosed ends accepting.
func TestTLSAcceptorPassesListenerErrors(t *testing.T) {
	errTemporary := errors.New("temporary")
	raw := &failingListener{errs: make(chan error, 1)}
	raw.errs <- errTemporary
	close(raw.errs)
	a := newTestAcceptor(raw)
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
	a := newTestAcceptor(raw)
	if err := a.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	station, csms := net.Pipe()
	defer func() { _, _ = station.Close(), csms.Close() }()
	if err := a.deliver(csms); !errors.Is(err, ocpp.ErrClosed) {
		t.Errorf("deliver after Close: %v", err)
	}
}
