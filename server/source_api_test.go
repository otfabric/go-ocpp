// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-ocpp"
)

// WithMaxStationsPerSource must be below WithMaxStations when that is
// above one; zero is the default: one with one or two stations, and with
// three or more an eighth of the total, at least two, below the total.
func TestMaxStationsPerSource(t *testing.T) {
	for _, tc := range []struct {
		total, n, want int // want 0: New fails
	}{
		{1, 0, 1}, {1, 1, 1}, {1, 2, 0},
		{2, 0, 1}, {2, 1, 1}, {2, 2, 0},
		{3, 0, 2}, {3, 1, 1}, {3, 2, 2}, {3, 3, 0},
		{7, 0, 2}, {8, 0, 2}, {8, 7, 7}, {8, 8, 0}, {8, 9, 0},
		{16, 0, 2}, {24, 0, 3}, {1024, 0, 128}, {0, 0, DefaultMaxStations / 8}, {0, DefaultMaxStations - 1, DefaultMaxStations - 1}, {0, DefaultMaxStations, 0},
		{8, -1, 0},
	} {
		srv, err := New(WithHandler(ocpp.V16, ocpp.DispatcherFunc(nil)), WithoutAuthentication(), WithMaxStations(tc.total),
			WithMaxStationsPerSource(tc.n))
		switch {
		case tc.want == 0 && !errors.Is(err, ocpp.ErrInvalidOption):
			t.Errorf("WithMaxStations(%d), WithMaxStationsPerSource(%d): %v, want ErrInvalidOption", tc.total, tc.n, err)
		case tc.want != 0 && err != nil:
			t.Errorf("WithMaxStations(%d), WithMaxStationsPerSource(%d): %v", tc.total, tc.n, err)
		case tc.want != 0 && srv.o.share != tc.want:
			t.Errorf("WithMaxStations(%d), WithMaxStationsPerSource(%d): share %d, want %d", tc.total, tc.n, srv.o.share, tc.want)
		}
	}
}

// An explicit share below the total: one source holds it, and another
// source has the rest.
func TestExplicitSourceShare(t *testing.T) {
	for _, way := range bothWays {
		t.Run(way.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := serveFor(t, way.mounted, WithoutAuthentication(), WithMaxStations(3), WithMaxStationsPerSource(2))
				var got []int
				for i := range 3 {
					st := s.l.session(fmt.Sprintf("192.0.2.1:%d", i+1), fmt.Sprint("A", i))
					synctest.Wait()
					got = append(got, st.answer())
				}
				b := s.l.session("198.51.100.7:1", "B")
				synctest.Wait()
				if got[0] != 101 || got[1] != 101 || got[2] == 101 || b.answer() != 101 {
					t.Errorf("one source's stations %v, another's %d; want 101 101 refused, 101", got, b.answer())
				}
				if st := s.Stats(); way.mounted && st.SourceShareRefused != 1 {
					t.Errorf("SourceShareRefused %d, want 1", st.SourceShareRefused)
				} else if !way.mounted && st.ConnectionsRefused != 1 {
					t.Errorf("ConnectionsRefused %d, want 1", st.ConnectionsRefused)
				}
				s.stop()
				synctest.Wait()
			})
		})
	}
}

// The counts of the connections without a request: pending, refused at
// accept, closed at the deadline (TLS handshakes included).
func TestPendingConnectionCounts(t *testing.T) {
	const timeout = 2 * time.Second
	synctest.Test(t, func(t *testing.T) {
		s := serveFor(t, false, WithoutAuthentication(), WithMaxStations(8), WithMaxStationsPerSource(1), WithHandshakeTimeout(timeout),
			WithTLS(&tls.Config{Certificates: []tls.Certificate{selfSigned(t)}}))
		silent := s.l.open("silent", "192.0.2.1:1", drainConn)   // in the TLS handshake
		headers := s.l.partial("192.0.2.2:1", "H", true)         // after it
		refused := s.l.open("refused", "192.0.2.1:2", drainConn) // the first's source
		synctest.Wait()
		if st := s.Stats(); st.ConnectionsPending != 2 || st.ConnectionsRefused != 1 || st.TLSHandshakesRunning != 1 || !isClosed(refused) {
			t.Fatalf("Stats %+v; refused closed %v", st, isClosed(refused))
		}
		time.Sleep(timeout)
		synctest.Wait()
		st := s.Stats()
		if st.ConnectionsPending != 0 || st.ConnectionsTimedOut != 2 || st.TLSHandshakesAbandoned != 1 || !isClosed(silent) || !headers.refused() {
			t.Errorf("after the deadline: %+v", st)
		}
		s.stop()
		synctest.Wait()
	})
}

// Close and Shutdown close the connections without a request at once and
// count them, TLS handshakes in progress included, and leave no goroutine
// of the library behind.
func TestCloseCountsPendingConnections(t *testing.T) {
	for _, graceful := range []bool{false, true} {
		t.Run(map[bool]string{false: "Close", true: "Shutdown"}[graceful], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				opts := []Option{WithoutAuthentication(), WithMaxStations(64)}
				plain := serveFor(t, false, opts...)
				secure := serveFor(t, false, append(opts, WithTLS(&tls.Config{Certificates: []tls.Certificate{selfSigned(t)}}))...)
				peers := []*peer{
					plain.l.open("silent", "192.0.2.1:1", drainConn),
					plain.l.partial("192.0.2.2:1", "P", false).peer,
					secure.l.open("TLS, silent", "192.0.2.3:1", drainConn),
					secure.l.partial("192.0.2.4:1", "T", true).peer,
				}
				synctest.Wait()
				start := time.Now()
				for _, s := range []*served{plain, secure} {
					var err error
					if graceful {
						err = s.Shutdown(context.Background())
					} else {
						err = s.Close()
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				synctest.Wait()
				if moved := time.Since(start); moved != 0 {
					t.Errorf("the clock moved %v", moved)
				}
				for _, p := range peers {
					if !isClosed(p) {
						t.Errorf("%s: open", p.name)
					}
				}
				for _, s := range []*served{plain, secure} {
					if st := s.Stats(); st.PendingConnectionsClosed != 2 || st.ConnectionsPending != 0 {
						t.Errorf("PendingConnectionsClosed %d, ConnectionsPending %d; want 2, 0", st.PendingConnectionsClosed, st.ConnectionsPending)
					}
				}
				if left := libraryGoroutines(); len(left) > 0 {
					t.Errorf("goroutines of the library left:\n%s", strings.Join(left, "\n\n"))
				}
			})
		})
	}
}

// states records the connection states an application's ConnState sees.
type states struct {
	mu   sync.Mutex
	seen map[http.ConnState]int
}

func (s *states) record(_ net.Conn, st http.ConnState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		s.seen = map[http.ConnState]int{}
	}
	s.seen[st]++
}

func (s *states) count(st http.ConnState) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen[st]
}

// ServeWith serves an application's http.Server with the accounting of
// Serve: a handler that wraps the Server, and one that answers itself,
// are counted against their source's share; the application's ConnState
// still runs; a connection that waits for its next request is counted
// again, and closed at the deadline; Close closes the http.Server.
func TestServeWith(t *testing.T) {
	const timeout = 2 * time.Second
	synctest.Test(t, func(t *testing.T) {
		srv, err := New(WithHandler(ocpp.V16, ocpp.DispatcherFunc(nil)), WithoutAuthentication(), WithMaxStations(16),
			WithHandshakeTimeout(timeout))
		if err != nil {
			t.Fatal(err)
		}
		app := &states{}
		hs := &http.Server{ConnState: app.record, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/ocpp/") {
				srv.ServeHTTP(w, r)
				return
			}
			_, _ = w.Write([]byte("ok")) // kept alive
		})}
		l := newPipeListener()
		served := make(chan error, 1)
		go func() { served <- srv.ServeWith(hs, l) }()

		a1 := l.session("192.0.2.1:1", "A1")
		health := l.dialStation("192.0.2.1:2", "GET /health HTTP/1.1\r\nHost: csms\r\n\r\n", "", false)
		synctest.Wait()
		if a1.answer() != 101 || health.answer() != 200 {
			t.Fatalf("session %d, health %d", a1.answer(), health.answer())
		}
		if st := srv.Stats(); st.ConnectionsPending != 1 {
			t.Errorf("ConnectionsPending %d with a connection waiting for its next request, want 1", st.ConnectionsPending)
		}
		a3 := l.session("192.0.2.1:3", "A3")
		synctest.Wait()
		if !a3.refused() {
			t.Errorf("a third connection of the source: %d, want closed at accept", a3.answer())
		}
		if app.count(http.StateNew) != 2 || app.count(http.StateActive) != 2 || app.count(http.StateIdle) != 1 || app.count(http.StateHijacked) != 1 {
			t.Errorf("the application's ConnState saw %v", app.seen)
		}
		time.Sleep(timeout)
		synctest.Wait()
		if !isClosed(health.peer) || srv.Stats().ConnectionsTimedOut != 1 {
			t.Errorf("the waiting connection: closed %v, ConnectionsTimedOut %d", isClosed(health.peer), srv.Stats().ConnectionsTimedOut)
		}
		if err := srv.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-served; !errors.Is(err, ocpp.ErrClosed) {
			t.Errorf("ServeWith after Close: %v", err)
		}
		if err := srv.ServeWith(&http.Server{}, newPipeListener()); !errors.Is(err, ocpp.ErrClosed) {
			t.Errorf("ServeWith on a closed server: %v", err)
		}
		synctest.Wait()
	})
}

// ServeWith with a nil http.Server fails; with an http.Server without a
// handler, it serves the Server.
func TestServeWithDefaults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, err := New(WithHandler(ocpp.V16, ocpp.DispatcherFunc(nil)), WithoutAuthentication())
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.ServeWith(nil, newPipeListener()); !errors.Is(err, ocpp.ErrInvalidOption) {
			t.Errorf("ServeWith(nil): %v", err)
		}
		l := newPipeListener()
		go func() { _ = srv.ServeWith(&http.Server{}, l) }()
		st := l.session("192.0.2.1:1", "A")
		synctest.Wait()
		if st.answer() != 101 {
			t.Errorf("a station through an http.Server without a handler: %d", st.answer())
		}
		_ = srv.Close()
		synctest.Wait()
	})
}

// A connection that waits for its next request while WithMaxStations
// connections wait for theirs is closed.
func TestIdleConnectionPastTheTotal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, err := New(WithHandler(ocpp.V16, ocpp.DispatcherFunc(nil)), WithoutAuthentication(), WithMaxStations(2))
		if err != nil {
			t.Fatal(err)
		}
		release := make(chan struct{})
		hs := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			<-release
			_, _ = w.Write([]byte("ok"))
		})}
		l := newPipeListener()
		go func() { _ = srv.ServeWith(hs, l) }()
		busy := l.dialStation("192.0.2.1:1", "GET /x HTTP/1.1\r\nHost: csms\r\n\r\n", "", false)
		synctest.Wait()
		w1, w2 := l.open("w1", "192.0.2.2:1", drainConn), l.open("w2", "192.0.2.3:1", drainConn)
		synctest.Wait()
		close(release) // busy goes back to waiting: the total is taken
		synctest.Wait()
		if busy.answer() != 200 || !isClosed(busy.peer) || isClosed(w1) || isClosed(w2) {
			t.Errorf("busy: %d, closed %v; waiting closed %v %v", busy.answer(), isClosed(busy.peer), isClosed(w1), isClosed(w2))
		}
		if st := srv.Stats(); st.ConnectionsRefused != 1 {
			t.Errorf("ConnectionsRefused %d, want 1", st.ConnectionsRefused)
		}
		_ = srv.Close()
		synctest.Wait()
	})
}

// failures records the OnConnectFailed reports; those wrapping
// ErrStationLimit wait for release.
type failures struct {
	ocpp.NopMetrics
	release chan struct{}
	mu      sync.Mutex
	limit   int
	auth    []string
}

func (m *failures) OnConnectFailed(info ocpp.ConnInfo, err error) {
	switch {
	case errors.Is(err, ErrStationLimit):
		<-m.release
		m.mu.Lock()
		m.limit++
		m.mu.Unlock()
	case errors.Is(err, ErrNotAuthenticated):
		m.mu.Lock()
		m.auth = append(m.auth, info.StationID)
		m.mu.Unlock()
	}
}

// Reports of connections refused at accept are ordinary observations:
// while their consumer blocks, many of them are coalesced per source
// and dropped past the queue, counted apart, and a security fact (another
// station's authentication refused, and its decision) is still delivered.
func TestAcceptRefusalsKeepSecurityFacts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &failures{release: make(chan struct{})}
		var decisions []ocpp.Decision
		var dmu sync.Mutex
		auth := AuthenticatorFunc(func(_ context.Context, r ConnectRequest) error {
			if r.StationID == "OTHER" {
				return errors.New("bad password")
			}
			return nil
		})
		s := serveFor(t, false, WithAuthenticator(auth), WithMaxStations(8), WithMetrics(m),
			WithDecisionObserver(func(d ocpp.Decision) { dmu.Lock(); decisions = append(decisions, d); dmu.Unlock() }))
		leave := make(chan struct{})
		s.l.open("leaves", "10.0.0.1:1", func(net.Conn) { <-leave })
		for i := range 7 {
			s.l.open("held", fmt.Sprintf("10.0.0.%d:1", i+2), drainConn)
		}
		// The total is taken: each of these connections is refused at
		// accept, from 1200 sources, and 1200 times from one.
		for i := range 1200 {
			s.l.open("many", fmt.Sprintf("10.1.%d.%d:1", i/200, i%200), drainConn)
			s.l.open("many", "10.2.0.1:1", drainConn)
		}
		synctest.Wait()
		close(leave)
		synctest.Wait()
		other := s.l.session("192.0.2.1:1", "OTHER")
		synctest.Wait()
		if other.answer() != http.StatusUnauthorized {
			t.Fatalf("the other station's request: %d, want 401", other.answer())
		}
		m.mu.Lock()
		refusedAuth := m.auth
		m.mu.Unlock()
		dmu.Lock()
		refusedDecisions := 0
		for _, d := range decisions {
			if d.Info.StationID == "OTHER" && d.Outcome == ocpp.DecisionRefused {
				refusedDecisions++
			}
		}
		dmu.Unlock()
		if len(refusedAuth) != 1 || refusedAuth[0] != "OTHER" || refusedDecisions != 1 {
			t.Errorf("while the ordinary consumer blocks: authentication refusals %v, refused decisions %d; want [OTHER], 1", refusedAuth, refusedDecisions)
		}
		st := s.Stats()
		if st.ConnectionsRefused != 2400 || st.ObservationsDropped == 0 || st.ObservationsCoalesced == 0 || st.SecurityObservationsDropped != 0 {
			t.Errorf("Stats %+v", st)
		}
		close(m.release)
		synctest.Wait()
		m.mu.Lock()
		limit := m.limit
		m.mu.Unlock()
		if want := 2400 - int(st.ObservationsDropped) - int(st.ObservationsCoalesced); limit != want {
			t.Errorf("accept refusals delivered %d, want %d (refused %d, dropped %d, coalesced %d)", limit, want, st.ConnectionsRefused,
				st.ObservationsDropped, st.ObservationsCoalesced)
		}
		s.stop()
		synctest.Wait()
	})
}
