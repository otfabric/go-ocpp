// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-ocpp"
)

// The tests below run a server in a synctest bubble on a pipeListener, so
// that every connection has the remote address the test gives it, and the
// clock moves only when every goroutine waits.

// station is the station's end of one connection: it writes head, then,
// once more is closed, rest; it reports the status of the response, or 0
// when the server closed the connection without one, and then reads until
// the server closes the connection.
type station struct {
	*peer
	status chan int
	more   chan struct{}
	once   sync.Once
	code   int
	read   bool
}

// dialStation opens a connection to l from remote. With secure it does a
// TLS handshake first; head is then not written if it fails.
func (l *pipeListener) dialStation(remote, head, rest string, secure bool) *station {
	st := &station{status: make(chan int, 1), more: make(chan struct{})}
	done := make(chan struct{})
	st.peer = l.open(remote, remote, func(c net.Conn) {
		defer close(done)
		if secure {
			tc := tls.Client(c, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // a test of the server's bounds
			if tc.Handshake() != nil {
				st.status <- 0
				return
			}
			c = tc
		}
		go func() {
			if _, err := io.WriteString(c, head); err != nil || rest == "" {
				return
			}
			select {
			case <-st.more:
				_, _ = io.WriteString(c, rest)
			case <-done:
			}
		}()
		br := bufio.NewReader(c)
		code := 0
		if resp, err := http.ReadResponse(br, nil); err == nil {
			code = resp.StatusCode
		}
		st.status <- code
		_, _ = io.Copy(io.Discard, br)
	})
	return st
}

// send writes the rest of the station's request.
func (st *station) send() { st.once.Do(func() { close(st.more) }) }

// answer returns the status of the response, 0 when the connection was
// closed without one, or -1 when neither has happened yet.
func (st *station) answer() int {
	if !st.read {
		select {
		case st.code = <-st.status:
			st.read = true
		default:
			return -1
		}
	}
	return st.code
}

// refused reports whether the server refused the station: closed its
// connection without a response, or answered 503.
func (st *station) refused() bool {
	c := st.answer()
	return c == http.StatusServiceUnavailable || (c == 0 && isClosed(st.peer))
}

func upgradeRequest(id string) string {
	return "GET /ocpp/" + id + " HTTP/1.1\r\nHost: csms\r\n" + upgrade + "Sec-WebSocket-Protocol: ocpp1.6\r\n\r\n"
}

// session opens a station that asks for a session as id at once.
func (l *pipeListener) session(remote, id string) *station {
	return l.dialStation(remote, upgradeRequest(id), "", false)
}

// partial opens a station that sends the first line of its request, and
// the rest when send is called.
func (l *pipeListener) partial(remote, id string, secure bool) *station {
	req := upgradeRequest(id)
	return l.dialStation(remote, req[:20], req[20:], secure)
}

// allowAll is an Authenticator that allows every station, except WAIT,
// whose decision waits for release.
type allowAll struct {
	release chan struct{}
	mu      sync.Mutex
	asked   []string
}

func (a *allowAll) Authenticate(_ context.Context, r ConnectRequest) error {
	a.mu.Lock()
	a.asked = append(a.asked, r.StationID)
	a.mu.Unlock()
	if r.StationID == "WAIT" {
		<-a.release
	}
	return nil
}

func (a *allowAll) wasAsked(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range a.asked {
		if s == id {
			return true
		}
	}
	return false
}

// served is a server on a pipeListener: through Serve, or mounted as the
// handler of an http.Server of the test.
type served struct {
	*Server
	l    *pipeListener
	stop func()
}

func serveFor(t *testing.T, mounted bool, opts ...Option) *served {
	t.Helper()
	srv, err := New(append([]Option{WithHandler(ocpp.V16, ocpp.DispatcherFunc(nil))}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	l := newPipeListener()
	if !mounted {
		go func() { _ = srv.Serve(l) }()
		return &served{Server: srv, l: l, stop: func() { _ = srv.Close() }}
	}
	hs := &http.Server{Handler: srv}
	go func() { _ = hs.Serve(l) }()
	return &served{Server: srv, l: l, stop: func() { _ = srv.Close(); _ = hs.Close() }}
}

var bothWays = []struct {
	name    string
	mounted bool
}{{"Serve", false}, {"mounted", true}}

// One source holds at most its share (WithMaxStations 8: two) of the
// connections that have not sent their request headers; the rest are
// closed at once and leave no goroutine. The two kept, and another
// source's connection, become sessions.
func TestOneSourceHoldsItsShareOfConnectionsWithoutHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := serveFor(t, false, WithoutAuthentication(), WithMaxStations(8))
		before := len(libraryGoroutines())
		var stations []*station
		for i := range 300 {
			stations = append(stations, s.l.partial("192.0.2.1:1", fmt.Sprint("CS", i), false))
		}
		synctest.Wait()
		open := 0
		for _, st := range stations[2:] {
			if !st.refused() {
				open++
			}
		}
		if open != 0 || stations[0].refused() || stations[1].refused() {
			t.Errorf("%d of one source's 300 connections without headers open after the first two, and those refused %v, %v; want 0, false, false",
				open, stations[0].refused(), stations[1].refused())
		}
		if grown := len(libraryGoroutines()) - before; grown > 10 {
			t.Errorf("%d more goroutines of the library for one source's connections without headers", grown)
		}
		other := s.l.session("198.51.100.7:1", "OTHER")
		stations[0].send()
		stations[1].send()
		synctest.Wait()
		if got := other.answer(); got != http.StatusSwitchingProtocols {
			t.Errorf("another source's station: %d, want 101", got)
		}
		for _, st := range stations[:2] {
			if got := st.answer(); got != http.StatusSwitchingProtocols {
				t.Errorf("a kept connection's station: %d, want 101", got)
			}
		}
		s.stop()
		synctest.Wait()
	})
}

// One source holds at most its share of the station places: WithMaxStations
// 8 (a share of two), one source asks for 8 sessions under distinct
// identities, with and without an Authenticator; two are registered, and
// another source's station is then admitted.
func TestOneSourceHoldsItsShareOfSessions(t *testing.T) {
	for _, way := range bothWays {
		for _, auth := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/authenticator=%v", way.name, auth), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					a := WithoutAuthentication()
					if auth {
						a = WithAuthenticator(&allowAll{})
					}
					s := serveFor(t, way.mounted, a, WithMaxStations(8))
					admitted := 0
					for i := range 8 {
						st := s.l.session("192.0.2.1:1", fmt.Sprint("CS", i))
						synctest.Wait()
						if st.answer() == http.StatusSwitchingProtocols {
							admitted++
						} else if !st.refused() {
							t.Fatalf("station %d: %d", i, st.answer())
						}
					}
					other := s.l.session("198.51.100.7:1", "OTHER")
					synctest.Wait()
					if admitted != 2 || other.answer() != http.StatusSwitchingProtocols {
						t.Errorf("one source holds %d of 8 station places, another source's station: %d; want 2, 101", admitted, other.answer())
					}
					s.stop()
					synctest.Wait()
				})
			})
		}
	}
}

// A source is an IPv4 address (an IPv4-mapped address included) or an
// IPv6 /64: WithMaxStations 16 gives it two places, whatever the station
// identities.
func TestSourceShareByAddress(t *testing.T) {
	for _, tc := range []struct {
		name         string
		same         []string // three remotes of one source
		other        string
		unauthorized bool
	}{
		{"IPv4", []string{"192.0.2.1:1", "192.0.2.1:2", "[::ffff:192.0.2.1]:3"}, "192.0.2.2:1", false},
		{"IPv6/64", []string{"[2001:db8::1]:1", "[2001:db8::2]:1", "[2001:db8::ffff:1]:1"}, "[2001:db8:0:1::1]:1", false},
	} {
		for _, way := range bothWays {
			t.Run(tc.name+"/"+way.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s := serveFor(t, way.mounted, WithoutAuthentication(), WithMaxStations(16))
					var got []int
					for i, remote := range tc.same {
						st := s.l.session(remote, fmt.Sprint("ID", i))
						synctest.Wait()
						got = append(got, st.answer())
						if i == 2 && !st.refused() {
							t.Errorf("the source's third station: %d, want refused", st.answer())
						}
					}
					if got[0] != http.StatusSwitchingProtocols || got[1] != http.StatusSwitchingProtocols {
						t.Errorf("the source's stations: %v, want two admitted", got)
					}
					other := s.l.session(tc.other, "OTHER")
					synctest.Wait()
					if other.answer() != http.StatusSwitchingProtocols {
						t.Errorf("another source's station: %d, want 101", other.answer())
					}
					s.stop()
					synctest.Wait()
				})
			})
		}
	}
}

// Every remote address that is not an IP address is one source.
func TestRemotesWithoutAnIPAddressShareOneSource(t *testing.T) {
	for _, way := range bothWays {
		t.Run(way.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := serveFor(t, way.mounted, WithoutAuthentication(), WithMaxStations(8), WithMaxStationsPerSource(1))
				first := s.l.session("pipe", "A")
				synctest.Wait()
				if first.answer() != http.StatusSwitchingProtocols {
					t.Fatalf("the first station without an IP address: %d", first.answer())
				}
				for _, remote := range []string{"", "@", "pipe", "unix:/run/csms.sock"} {
					st := s.l.session(remote, "B")
					synctest.Wait()
					if !st.refused() {
						t.Errorf("a station from %q while another without an IP address holds the share: %d, want refused", remote, st.answer())
					}
				}
				ip := s.l.session("192.0.2.1:1", "C")
				synctest.Wait()
				if ip.answer() != http.StatusSwitchingProtocols {
					t.Errorf("a station with an IP address: %d, want 101", ip.answer())
				}
				s.stop()
				synctest.Wait()
			})
		})
	}
}

// A source's share counts its connections in every phase: a station
// waiting for the Authenticator, one that has not sent its headers (after
// its TLS handshake, with TLS) and a session; past the share the next is
// refused, without the Authenticator being asked.
func TestSourceShareCountsEveryPhase(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mounted bool
		secure  bool
	}{{"Serve", false, false}, {"Serve/TLS", false, true}, {"mounted", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				auth := &allowAll{release: make(chan struct{})}
				opts := []Option{WithAuthenticator(auth), WithMaxStations(24)} // a share of 3
				if tc.secure {
					opts = append(opts, WithTLS(&tls.Config{Certificates: []tls.Certificate{selfSigned(t)}}))
				}
				s := serveFor(t, tc.mounted, opts...)
				const src = "192.0.2.1:1"
				sess := s.l.dialStation(src, upgradeRequest("SESSION"), "", tc.secure)
				_ = s.l.dialStation(src, upgradeRequest("WAIT"), "", tc.secure)
				synctest.Wait()
				if sess.answer() != http.StatusSwitchingProtocols || !auth.wasAsked("WAIT") {
					t.Fatalf("session %d, waiting asked %v", sess.answer(), auth.wasAsked("WAIT"))
				}
				third := s.l.partial(src, "THIRD", tc.secure)
				synctest.Wait()
				if tc.mounted {
					// ServeHTTP counts from the request on: the third
					// station's headers are the application's to bound
					// (ServeWith bounds them), and its request is the
					// source's third.
					third.send()
					synctest.Wait()
					if third.answer() != http.StatusSwitchingProtocols {
						t.Fatalf("the source's third station: %d, want 101", third.answer())
					}
				} else if third.refused() {
					t.Fatal("the source's third connection, still sending its headers, was refused")
				}
				fourth := s.l.dialStation(src, upgradeRequest("FOURTH"), "", tc.secure)
				synctest.Wait()
				if !fourth.refused() || auth.wasAsked("FOURTH") {
					t.Errorf("past the source's share: %d, Authenticator asked %v; want refused, not asked", fourth.answer(), auth.wasAsked("FOURTH"))
				}
				other := s.l.dialStation("192.0.2.2:1", upgradeRequest("OTHER"), "", tc.secure)
				synctest.Wait()
				if other.answer() != http.StatusSwitchingProtocols {
					t.Errorf("another source: %d, want 101", other.answer())
				}
				close(auth.release)
				s.stop()
				synctest.Wait()
			})
		})
	}
}

// An Authenticator call that outlives its request (it ignores its context)
// keeps its source's place until it returns, so that one source's calls
// leave room for another's in the budget of WithMaxStations: after the
// source's share of them, its next request is refused without a call.
func TestSourceShareWhileAuthenticatorsOutliveTheirRequests(t *testing.T) {
	for _, way := range bothWays {
		t.Run(way.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				auth := &allowAll{release: make(chan struct{})}
				s := serveFor(t, way.mounted, WithAuthenticator(auth), WithMaxStations(8)) // a share of 2
				const src = "192.0.2.1:1"
				for range 8 {
					_ = s.l.session(src, "WAIT")
					synctest.Wait()
					time.Sleep(DefaultHandshakeTimeout + time.Second)
					synctest.Wait()
				}
				if st := s.Stats(); st.AuthenticationsRunning != 2 || st.AuthenticationsAbandoned != 2 {
					t.Errorf("%d calls of one source running, %d abandoned; want its share, 2", st.AuthenticationsRunning, st.AuthenticationsAbandoned)
				}
				other := s.l.session("198.51.100.7:1", "OTHER")
				synctest.Wait()
				if other.answer() != http.StatusSwitchingProtocols {
					t.Errorf("another source's station: %d, want 101", other.answer())
				}
				close(auth.release)
				synctest.Wait()
				for _, id := range []string{"A", "B"} {
					st := s.l.session(src, id)
					synctest.Wait()
					if st.answer() != http.StatusSwitchingProtocols {
						t.Errorf("the source's station %s once its calls returned: %d, want 101", id, st.answer())
					}
				}
				s.stop()
				synctest.Wait()
			})
		})
	}
}

// A connection that replaces a session counts against its own source,
// which must have room: a source at its share cannot replace another
// source's session. The session it replaces stays charged to its own
// source until its application code has returned.
func TestReplacementCountsAgainstItsOwnSource(t *testing.T) {
	for _, way := range bothWays {
		t.Run(way.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				onDisconnect := func(sess *Session, _ error) {
					if sess.ID() == "X" && sess.RemoteAddr() == "192.0.2.1:1" {
						<-release
					}
				}
				s := serveFor(t, way.mounted, WithoutAuthentication(), WithMaxStations(16), WithSessionHandler(nil, onDisconnect))
				const a, b = "192.0.2.1:1", "198.51.100.7:1"
				x := s.l.session(a, "X")
				y1, y2 := s.l.session(b, "Y1"), s.l.session(b, "Y2")
				synctest.Wait()
				for _, st := range []*station{x, y1, y2} {
					if st.answer() != http.StatusSwitchingProtocols {
						t.Fatalf("setup: %d", st.answer())
					}
				}
				taking := s.l.session(b, "X")
				synctest.Wait()
				if !taking.refused() {
					t.Errorf("a source at its share replaced another source's session: %d", taking.answer())
				}
				if sess, ok := s.Station("X"); !ok || sess.RemoteAddr() != a {
					t.Fatalf("X after the refused replacement: %v", ok)
				}
				// With room, the replacement is admitted; the replaced
				// session's onDisconnect holds it, charged to a.
				s2 := s.l.session("203.0.113.9:1", "X")
				synctest.Wait()
				if s2.answer() != http.StatusSwitchingProtocols {
					t.Fatalf("a replacement from a source with room: %d", s2.answer())
				}
				// The replaced session's connection closes at ReplacedDrain
				// (the station does not answer the closing handshake); its
				// onDisconnect then holds it.
				time.Sleep(ReplacedDrain)
				synctest.Wait()
				if st := s.Stats(); st.Lingering != 1 {
					t.Fatalf("Lingering %d, want the replaced session", st.Lingering)
				}
				a1 := s.l.session(a, "A1")
				synctest.Wait()
				a2 := s.l.session(a, "A2")
				synctest.Wait()
				if a1.answer() != http.StatusSwitchingProtocols || !a2.refused() {
					t.Errorf("the replaced source while its old session lingers: %d, %d; want 101, refused", a1.answer(), a2.answer())
				}
				close(release)
				time.Sleep(time.Second) // net/http closes the refused connection
				synctest.Wait()
				a3 := s.l.session(a, "A3")
				synctest.Wait()
				if a3.answer() != http.StatusSwitchingProtocols {
					t.Errorf("the replaced source once its old session is released: %d, want 101", a3.answer())
				}
				s.stop()
				synctest.Wait()
			})
		})
	}
}

// The default share: one with one or two stations, and with three or more
// an eighth of the total, at least two, below the total. A source has that
// many stations admitted and the next refused, while another source's
// station is admitted (up to the total).
func TestDefaultShareOfSmallTotals(t *testing.T) {
	for _, tc := range []struct{ total, share int }{{1, 1}, {2, 1}, {3, 2}, {7, 2}, {8, 2}, {16, 2}, {24, 3}} {
		for _, way := range bothWays {
			t.Run(fmt.Sprintf("%d/%s", tc.total, way.name), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s := serveFor(t, way.mounted, WithoutAuthentication(), WithMaxStations(tc.total))
					for i := range tc.share {
						st := s.l.session(fmt.Sprintf("192.0.2.1:%d", i+1), fmt.Sprint("A", i))
						synctest.Wait()
						if st.answer() != http.StatusSwitchingProtocols {
							t.Fatalf("the source's station %d of its share of %d: %d", i+1, tc.share, st.answer())
						}
					}
					next := s.l.session("192.0.2.1:99", "NEXT")
					synctest.Wait()
					if !next.refused() {
						t.Errorf("past the source's share of %d: %d, want refused", tc.share, next.answer())
					}
					other := s.l.session("198.51.100.7:1", "B")
					synctest.Wait()
					if want := tc.total > tc.share; (other.answer() == http.StatusSwitchingProtocols) != want {
						t.Errorf("another source's station: %d, admitted want %v", other.answer(), want)
					}
					s.stop()
					synctest.Wait()
				})
			})
		}
	}
}

// A request refused for its source's share is answered 503 without the
// Authenticator being asked and without its body being read, and its
// connection is closed.
func TestSourceShareRefusalEndsTheConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		auth := &allowAll{}
		s := serveFor(t, true, WithAuthenticator(auth), WithMaxStations(8), WithMaxStationsPerSource(1))
		held := s.l.session("192.0.2.1:1", "HELD")
		synctest.Wait()
		if held.answer() != http.StatusSwitchingProtocols {
			t.Fatalf("setup: %d", held.answer())
		}
		req := "GET /ocpp/BODY HTTP/1.1\r\nHost: csms\r\n" + upgrade + "Sec-WebSocket-Protocol: ocpp1.6\r\nContent-Length: 64\r\n\r\n"
		st := s.l.dialStation("192.0.2.1:2", req, "", false) // the body never comes
		synctest.Wait()
		time.Sleep(time.Second) // net/http waits 500 ms before it closes a connection it answered
		synctest.Wait()
		if st.answer() != http.StatusServiceUnavailable || !isClosed(st.peer) || auth.wasAsked("BODY") {
			t.Errorf("refused request: %d, connection closed %v, Authenticator asked %v; want 503, true, false",
				st.answer(), isClosed(st.peer), auth.wasAsked("BODY"))
		}
		s.stop()
		synctest.Wait()
	})
}

// WithMaxStations connections may wait for their request, from as many
// sources; the next is closed at once.
func TestTotalOfConnectionsWithoutRequest(t *testing.T) {
	for _, secure := range []bool{false, true} {
		t.Run(fmt.Sprint("tls=", secure), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				opts := []Option{WithoutAuthentication(), WithMaxStations(8)}
				if secure {
					opts = append(opts, WithTLS(&tls.Config{Certificates: []tls.Certificate{selfSigned(t)}}))
				}
				s := serveFor(t, false, opts...)
				var waiting []*station
				for i := range 8 {
					waiting = append(waiting, s.l.partial(fmt.Sprintf("192.0.2.%d:1", i+1), fmt.Sprint("W", i), secure))
				}
				synctest.Wait()
				next := s.l.partial("198.51.100.7:1", "NEXT", secure)
				synctest.Wait()
				if !next.refused() {
					t.Errorf("a connection past the total: %d, want closed", next.answer())
				}
				for i, st := range waiting {
					if st.refused() {
						t.Errorf("waiting connection %d closed", i)
					}
				}
				waiting[0].send()
				synctest.Wait()
				after := s.l.partial("198.51.100.8:1", "AFTER", secure)
				synctest.Wait()
				if after.refused() {
					t.Error("a connection after one of the waiting sent its request: closed")
				}
				s.stop()
				synctest.Wait()
			})
		})
	}
}

// One deadline, WithHandshakeTimeout from accept, bounds the TLS handshake
// and the request headers together, however slowly their bytes arrive.
func TestDeadlineFromAccept(t *testing.T) {
	const timeout = 10 * time.Second
	for _, secure := range []bool{false, true} {
		t.Run(fmt.Sprint("tls=", secure), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				opts := []Option{WithoutAuthentication(), WithHandshakeTimeout(timeout)}
				if secure {
					opts = append(opts, WithTLS(&tls.Config{Certificates: []tls.Certificate{selfSigned(t)}}))
				}
				s := serveFor(t, false, opts...)
				start := time.Now()
				var closedAt time.Duration
				p := s.l.open("trickle", "192.0.2.1:1", func(c net.Conn) {
					if secure {
						time.Sleep(timeout - time.Second)                          // the handshake comes late
						tc := tls.Client(c, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // a test of the server's bounds
						if tc.Handshake() != nil {
							closedAt = time.Since(start)
							return
						}
						c = tc
					}
					stop := make(chan struct{})
					wrote := make(chan struct{})
					go func() {
						defer close(wrote)
						for _, b := range []byte(upgradeRequest("TRICKLE")) {
							if _, err := c.Write([]byte{b}); err != nil {
								return
							}
							select {
							case <-time.After(100 * time.Millisecond):
							case <-stop:
								return
							}
						}
					}()
					drainConn(c)
					closedAt = time.Since(start)
					close(stop)
					<-wrote
				})
				<-p.closed
				if closedAt != timeout {
					t.Errorf("a connection sending its request one byte per 100ms closed %v after accept, want %v", closedAt, timeout)
				}
				s.stop()
				synctest.Wait()
			})
		})
	}
}
