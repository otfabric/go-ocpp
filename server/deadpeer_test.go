// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-ocpp"
)

// kaConn is the server's end of a pipe whose TCP keep-alive the server sets,
// as on a *net.TCPConn: it records what was set, and fails as fail says.
// detect closes it, as the kernel does when the keep-alive finds that the
// peer has gone.
type kaConn struct {
	remoteConn
	mu   sync.Mutex
	set  []net.KeepAliveConfig
	fail func(net.KeepAliveConfig) error
}

func (c *kaConn) SetKeepAliveConfig(cfg net.KeepAliveConfig) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.set = append(c.set, cfg)
	if c.fail != nil {
		return c.fail(cfg)
	}
	return nil
}

func (c *kaConn) configs() []net.KeepAliveConfig {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]net.KeepAliveConfig(nil), c.set...)
}

func (c *kaConn) detect() { _ = c.Close() }

// openTCP is open with a server end that takes a keep-alive (kaConn).
func (l *pipeListener) openTCP(remote string, fail func(net.KeepAliveConfig) error, station func(net.Conn)) (*peer, *kaConn) {
	s, c := net.Pipe()
	kc := &kaConn{remoteConn: remoteConn{Conn: c, remote: addr(remote)}, fail: fail}
	l.conns <- kc
	p := &peer{name: remote, closed: make(chan struct{})}
	go func() {
		defer close(p.closed)
		defer func() { _ = s.Close() }()
		station(s)
	}()
	return p, kc
}

// upgrades returns a station that asks for a session as id, puts the status
// of the answer on status, then writes frames (masked text frames) and
// reads until the server closes the connection, or, with silent, reads no
// more until stop is closed: a station that stopped answering.
func upgrades(id string, status chan<- int, silent bool, stop <-chan struct{}, frames ...string) func(net.Conn) {
	return func(c net.Conn) {
		go func() { _, _ = io.WriteString(c, upgradeRequest(id)) }()
		br := bufio.NewReader(c)
		code := 0
		if resp, err := http.ReadResponse(br, nil); err == nil {
			code = resp.StatusCode
		}
		status <- code
		for _, f := range frames {
			go func() { _, _ = c.Write(masked(f)) }()
		}
		if silent {
			<-stop
			return
		}
		_, _ = io.Copy(io.Discard, br)
	}
}

// masked is a client's text frame of payload (shorter than 126 bytes), with
// a mask of zeros.
func masked(payload string) []byte {
	return append([]byte{0x81, 0x80 | byte(len(payload)), 0, 0, 0, 0}, payload...)
}

// heldOf returns what src holds of its share in ServeHTTP.
func (s *Server) heldOf(src string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.heldBy[src]
}

// Every connection that Serve, Serve with TLS and ServeWith accept from a
// TCP listener gets the TCP keep-alive, below TLS: the default, or a
// shorter one of WithTCPKeepAlive. A platform that cannot take it in full
// keeps its own values for what it cannot set, and the first such
// connection is logged.
func TestKeepAliveOnAcceptedConnections(t *testing.T) {
	def := net.KeepAliveConfig{Enable: true, Idle: DefaultKeepAliveIdle, Interval: DefaultKeepAliveInterval, Count: DefaultKeepAliveCount}
	short := net.KeepAliveConfig{Enable: true, Idle: 5 * time.Second, Interval: time.Second, Count: 2}
	for _, path := range []string{"Serve", "Serve/TLS", "ServeWith"} {
		for _, tc := range []struct {
			name string
			opts []Option
			want net.KeepAliveConfig
		}{{"default", nil, def}, {"shorter", []Option{WithTCPKeepAlive(short)}, short}} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					opts := append([]Option{WithHandler(ocpp.V16, ocpp.DispatcherFunc(nil)), WithoutAuthentication()}, tc.opts...)
					if path == "Serve/TLS" {
						opts = append(opts, WithTLS(&tls.Config{Certificates: []tls.Certificate{selfSigned(t)}}))
					}
					srv, err := New(opts...)
					if err != nil {
						t.Fatal(err)
					}
					l := newPipeListener()
					served := make(chan error, 1)
					go func() {
						if path == "ServeWith" {
							served <- srv.ServeWith(&http.Server{}, l)
						} else {
							served <- srv.Serve(l)
						}
					}()
					_, kc := l.openTCP("192.0.2.1:1", nil, drainConn)
					synctest.Wait()
					if got := kc.configs(); len(got) != 1 || got[0] != tc.want {
						t.Errorf("keep-alive set %+v, want %+v", got, tc.want)
					}
					_ = srv.Close()
					if err := <-served; !errors.Is(err, ocpp.ErrClosed) {
						t.Errorf("served: %v", err)
					}
				})
			})
		}
	}
	t.Run("platform", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var logged strings.Builder
			var mu sync.Mutex
			log := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
				mu.Lock()
				defer mu.Unlock()
				return logged.Write(p)
			}), nil))
			s := serveFor(t, false, WithoutAuthentication(), WithLogger(log))
			noCount := func(c net.KeepAliveConfig) error { // Windows before 10 version 1709
				if c.Count >= 0 {
					return errors.New("count not supported")
				}
				return nil
			}
			none := func(c net.KeepAliveConfig) error { // OpenBSD
				if c.Idle >= 0 || c.Interval >= 0 || c.Count >= 0 {
					return errors.New("not supported")
				}
				return nil
			}
			_, a := s.l.openTCP("192.0.2.1:1", noCount, drainConn)
			_, b := s.l.openTCP("192.0.2.2:1", none, drainConn)
			synctest.Wait()
			if got := a.configs(); len(got) != 2 || got[1].Count != -1 || got[1].Idle != DefaultKeepAliveIdle {
				t.Errorf("without Count: %+v", got)
			}
			if got := b.configs(); len(got) != 3 || got[2] != (net.KeepAliveConfig{Enable: true, Idle: -1, Interval: -1, Count: -1}) {
				t.Errorf("without per-connection values: %+v", got)
			}
			s.stop()
			synctest.Wait()
			time.Sleep(time.Second) // the log records are delivered
			mu.Lock()
			defer mu.Unlock()
			if n := strings.Count(logged.String(), "the TCP keep-alive could not be set in full"); n != 1 {
				t.Errorf("logged %d times, want once:\n%s", n, logged.String())
			}
		})
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// No option turns the keep-alive off, makes it slower than DeadPeerBound,
// or lets a write wait longer.
func TestDeadPeerBoundOptions(t *testing.T) {
	ok := net.KeepAliveConfig{Enable: true, Idle: DefaultKeepAliveIdle, Interval: DefaultKeepAliveInterval, Count: DefaultKeepAliveCount}
	for _, tc := range []struct {
		name string
		opt  Option
		ok   bool
	}{
		{"the default keep-alive", WithTCPKeepAlive(ok), true},
		{"a shorter keep-alive", WithTCPKeepAlive(net.KeepAliveConfig{Enable: true, Idle: time.Second, Interval: time.Second, Count: 1}), true},
		{"keep-alive off", WithTCPKeepAlive(net.KeepAliveConfig{Idle: time.Second, Interval: time.Second, Count: 1}), false},
		{"zero values", WithTCPKeepAlive(net.KeepAliveConfig{Enable: true}), false},
		{"negative idle", WithTCPKeepAlive(net.KeepAliveConfig{Enable: true, Idle: -1, Interval: time.Second, Count: 1}), false},
		{"negative count", WithTCPKeepAlive(net.KeepAliveConfig{Enable: true, Idle: time.Second, Interval: time.Second, Count: -1}), false},
		{"a longer idle", WithTCPKeepAlive(net.KeepAliveConfig{Enable: true, Idle: DefaultKeepAliveIdle + 1, Interval: time.Second, Count: 1}), false},
		{"a longer interval", WithTCPKeepAlive(net.KeepAliveConfig{Enable: true, Idle: time.Second, Interval: DefaultKeepAliveInterval + 1, Count: 1}), false},
		{"more probes", WithTCPKeepAlive(net.KeepAliveConfig{Enable: true, Idle: time.Second, Interval: time.Second, Count: DefaultKeepAliveCount + 1}), false},
		{"the longest write timeout", WithWriteTimeout(DeadPeerBound), true},
		{"a longer write timeout", WithWriteTimeout(DeadPeerBound + 1), false},
		{"the default write timeout", WithWriteTimeout(0), true},
	} {
		_, err := New(WithHandler(ocpp.V16, ocpp.DispatcherFunc(nil)), WithoutAuthentication(), tc.opt)
		if tc.ok && err != nil || !tc.ok && !errors.Is(err, ocpp.ErrInvalidOption) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

// With one or two stations (a share of one), a station that reconnects
// from the address of its open session is refused until the server has
// noticed that the previous connection is gone: within DeadPeerBound of
// the station falling silent (the keep-alive, here simulated through the
// seam), and its place is given back at once then. With three or more
// stations it is admitted while the previous connection is still open,
// and replaces it.
func TestReplacementFromTheSameSource(t *testing.T) {
	for _, way := range bothWays {
		for _, total := range []int{2, 3, 16} {
			t.Run(fmt.Sprint(way.name, "/", total), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s := serveFor(t, way.mounted, WithoutAuthentication(), WithMaxStations(total))
					const a = "192.0.2.1:1"
					status := make(chan int, 1)
					stop := make(chan struct{})
					defer close(stop)
					_, old := s.l.openTCP(a, nil, upgrades("X", status, true, stop))
					synctest.Wait()
					if got := <-status; got != http.StatusSwitchingProtocols {
						t.Fatalf("setup: %d", got)
					}
					silent := time.Now() // the station falls silent
					again := s.l.session(a, "X")
					synctest.Wait()
					if total >= 3 {
						if again.answer() != http.StatusSwitchingProtocols {
							t.Errorf("reconnect while the old connection is open: %d, want 101", again.answer())
						}
						s.stop()
						synctest.Wait()
						return
					}
					if !again.refused() {
						t.Fatalf("reconnect with a share of one while the old connection is open: %d, want refused", again.answer())
					}
					time.Sleep(DeadPeerBound)
					old.detect()
					synctest.Wait()
					retry := s.l.session(a, "X")
					synctest.Wait()
					if retry.answer() != http.StatusSwitchingProtocols {
						t.Errorf("reconnect once the old connection is noticed gone: %d, want 101", retry.answer())
					}
					if took := time.Since(silent); took > DeadPeerBound+ReplacedDrain {
						t.Errorf("admitted %s after the station fell silent, want at most %s", took, DeadPeerBound+ReplacedDrain)
					}
					s.stop()
					synctest.Wait()
				})
			})
		}
	}
}

// A replaced session is closed at once, and its place in its source's share
// given back within ReplacedDrain, although its station neither answers
// the closing handshake nor reads: the closing handshake's own bound (10 s)
// is not waited for. The replacement is charged to its own source.
func TestReplacedSessionReleasedWithinDrain(t *testing.T) {
	for _, way := range bothWays {
		t.Run(way.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := serveFor(t, way.mounted, WithoutAuthentication(), WithMaxStations(16))
				const a, b = "192.0.2.1:1", "198.51.100.7:1"
				status := make(chan int, 1)
				stop := make(chan struct{})
				defer close(stop)
				s.l.open(a, a, upgrades("X", status, true, stop))
				synctest.Wait()
				if got := <-status; got != http.StatusSwitchingProtocols {
					t.Fatalf("setup: %d", got)
				}
				replacing := s.l.session(b, "X")
				synctest.Wait()
				if replacing.answer() != http.StatusSwitchingProtocols {
					t.Fatalf("replacement: %d", replacing.answer())
				}
				if s.heldOf(sourceOf(a)) != 1 || s.heldOf(sourceOf(b)) != 1 {
					t.Errorf("right after the replacement: %s holds %d, %s holds %d; want 1, 1", a, s.heldOf(sourceOf(a)), b, s.heldOf(sourceOf(b)))
				}
				time.Sleep(ReplacedDrain - time.Millisecond)
				synctest.Wait()
				if s.heldOf(sourceOf(a)) != 1 {
					t.Errorf("before ReplacedDrain the replaced session is released")
				}
				time.Sleep(time.Millisecond)
				synctest.Wait()
				if s.heldOf(sourceOf(a)) != 0 {
					t.Errorf("at ReplacedDrain: %s holds %d, want 0", a, s.heldOf(sourceOf(a)))
				}
				if st := s.Stats(); st.Sessions != 1 || st.Lingering != 0 {
					t.Errorf("Stats %+v", st)
				}
				s.stop()
				synctest.Wait()
			})
		})
	}
}

// A source never holds more than its share, also while the handlers of the
// sessions its station's reconnections replace block: a replaced session
// keeps its place until its handler returns, so the reconnections past the
// share are refused, and leave no goroutine behind.
func TestSourceShareWhileReplacedHandlersBlock(t *testing.T) {
	for _, way := range bothWays {
		t.Run(way.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				blocking := ocpp.DispatcherFunc(func(ctx context.Context, _ ocpp.Peer, _ string, _ json.RawMessage) (json.RawMessage, error) {
					<-release
					return json.RawMessage(`{"currentTime":"2026-12-06T00:00:00Z"}`), nil
				})
				s := serveFor(t, way.mounted, WithoutAuthentication(), WithMaxStations(16), WithHandler(ocpp.V16, blocking)) // a share of 2
				const a = "192.0.2.1:1"
				src := sourceOf(a)
				before := len(libraryGoroutines())
				admitted, most := 0, 0
				for i := range 20 {
					status := make(chan int, 1)
					s.l.open(fmt.Sprint("X", i), a, upgrades("X", status, false, nil, `[2,"`+fmt.Sprint(i)+`","Heartbeat",{}]`))
					synctest.Wait()
					time.Sleep(ReplacedDrain) // each replaced connection is closed
					synctest.Wait()
					if <-status == http.StatusSwitchingProtocols {
						admitted++
					}
					most = max(most, s.heldOf(src))
				}
				if most > 2 || admitted != 2 {
					t.Errorf("the source held at most %d of its share of 2, %d of 20 reconnections admitted; want 2, 2", most, admitted)
				}
				if grown := len(libraryGoroutines()) - before; grown > 30 {
					t.Errorf("%d more goroutines of the library", grown)
				}
				close(release)
				synctest.Wait()
				if got := s.heldOf(src); got != 1 {
					t.Errorf("once the handlers return the source holds %d, want 1 (its session)", got)
				}
				s.stop()
				synctest.Wait()
			})
		})
	}
}

// A station that stops reading while the server writes to it (a CALL in
// flight) is noticed at the write deadline, and with a share of one its
// reconnection from the same address is admitted within DeadPeerBound and
// ReplacedDrain of its falling silent. With WithPingInterval, a station
// that reads but never answers a ping is noticed at the pong deadline,
// the write timeout, however long the interval.
func TestDeadPeerWithDataInFlight(t *testing.T) {
	for _, way := range bothWays {
		t.Run("write/"+way.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := serveFor(t, way.mounted, WithoutAuthentication(), WithMaxStations(2))
				const a = "192.0.2.1:1"
				status := make(chan int, 1)
				stop := make(chan struct{})
				defer close(stop)
				s.l.open(a, a, upgrades("X", status, true, stop))
				synctest.Wait()
				if got := <-status; got != http.StatusSwitchingProtocols {
					t.Fatalf("setup: %d", got)
				}
				sess, _ := s.Station("X")
				silent := time.Now()
				go func() { _ = sess.Call(context.Background(), "Reset", map[string]string{"type": "Hard"}, nil) }()
				<-sess.Done()
				retry := s.l.session(a, "X")
				synctest.Wait()
				if retry.answer() != http.StatusSwitchingProtocols {
					t.Errorf("reconnect after the write deadline: %d, want 101", retry.answer())
				}
				if took := time.Since(silent); took > DeadPeerBound+ReplacedDrain {
					t.Errorf("noticed %s after the station fell silent, want at most %s", took, DeadPeerBound+ReplacedDrain)
				}
				s.stop()
				synctest.Wait()
			})
		})
	}
	t.Run("pong", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const interval = time.Minute
			s := serveFor(t, false, WithoutAuthentication(), WithPingInterval(interval))
			x := s.l.session("192.0.2.1:1", "X") // reads, never answers a ping
			synctest.Wait()
			if x.answer() != http.StatusSwitchingProtocols {
				t.Fatalf("setup: %d", x.answer())
			}
			sess, _ := s.Station("X")
			start := time.Now()
			<-sess.Done()
			if took := time.Since(start); took > interval+10*time.Second {
				t.Errorf("no pong noticed after %s, want at most %s", took, interval+10*time.Second)
			}
			if !errors.Is(sess.Err(), ocpp.ErrConnectionLost) {
				t.Errorf("Err %v", sess.Err())
			}
			s.stop()
			synctest.Wait()
		})
	})
}
