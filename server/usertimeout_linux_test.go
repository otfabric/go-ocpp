// SPDX-License-Identifier: MIT

//go:build linux

package server

import (
	"errors"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
)

// tcpListener is a TCP listener that hands each connection it accepts to
// conns as well, so that the test can read its socket options.
type tcpListener struct {
	net.Listener
	conns chan net.Conn
}

func (l *tcpListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.conns <- c
	}
	return c, err
}

// tcpOption reads an integer TCP socket option of c.
func tcpOption(t *testing.T, c net.Conn, opt int) int {
	t.Helper()
	raw, err := c.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var v int
	var gerr error
	if err := raw.Control(func(fd uintptr) { v, gerr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, opt) }); err != nil {
		t.Fatal(err)
	}
	if gerr != nil {
		t.Fatal(gerr)
	}
	return v
}

// On Linux, Serve sets on every TCP connection it accepts the keep-alive
// and a TCP_USER_TIMEOUT of the same bound: DeadPeerBound by default, the
// shorter one of WithTCPKeepAlive when given.
func TestUserTimeoutOnTCPConnections(t *testing.T) {
	short := net.KeepAliveConfig{Enable: true, Idle: 5 * time.Second, Interval: time.Second, Count: 2}
	for _, tc := range []struct {
		name                   string
		opts                   []Option
		idle, interval, count  int // seconds, seconds, probes
		userTimeoutMillisecond int
	}{
		{"default", nil, 15, 5, 3, 30000},
		{"shorter", []Option{WithTCPKeepAlive(short)}, 5, 1, 2, 7000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := New(append([]Option{WithHandler(ocpp.V16, ocpp.DispatcherFunc(nil)), WithoutAuthentication()}, tc.opts...)...)
			if err != nil {
				t.Fatal(err)
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			l := &tcpListener{Listener: ln, conns: make(chan net.Conn, 1)}
			served := make(chan error, 1)
			go func() { served <- srv.Serve(l) }()
			c, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			accepted := <-l.conns
			// An unfinished request keeps the connection open while its options
			// are read. TCP_USER_TIMEOUT is the last one set, after the
			// listener returned the connection: wait for it.
			if _, err := io.WriteString(c, "GET /ocpp/CP1 HTTP/1.1\r\nHost: csms\r\n"); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(5 * time.Second); tcpOption(t, accepted, tcpUserTimeout) == 0 && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
			if got := tcpOption(t, accepted, tcpUserTimeout); got != tc.userTimeoutMillisecond {
				t.Errorf("TCP_USER_TIMEOUT %d ms, want %d", got, tc.userTimeoutMillisecond)
			}
			for _, o := range []struct {
				name      string
				opt, want int
			}{{"TCP_KEEPIDLE", syscall.TCP_KEEPIDLE, tc.idle}, {"TCP_KEEPINTVL", syscall.TCP_KEEPINTVL, tc.interval}, {"TCP_KEEPCNT", syscall.TCP_KEEPCNT, tc.count}} {
				if got := tcpOption(t, accepted, o.opt); got != o.want {
					t.Errorf("%s %d, want %d", o.name, got, o.want)
				}
			}
			_ = srv.Close()
			if err := <-served; !errors.Is(err, ocpp.ErrClosed) {
				t.Errorf("Serve: %v", err)
			}
		})
	}
}
