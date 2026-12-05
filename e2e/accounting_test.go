// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"
	wstransport "github.com/otfabric/go-ocpp/internal/transport"
	"github.com/otfabric/go-ocpp/server"
)

// blocker is application code that blocks, ignoring its context, until the
// test releases it; entered is closed when it is first reached.
type blocker struct {
	entered, gate chan struct{}
	in, out       sync.Once
}

func newBlocker(t *testing.T) *blocker {
	h := &blocker{entered: make(chan struct{}), gate: make(chan struct{})}
	t.Cleanup(h.release)
	return h
}

func (h *blocker) block() {
	h.in.Do(func() { close(h.entered) })
	<-h.gate
}

func (h *blocker) release() { h.out.Do(func() { close(h.gate) }) }

func (h *blocker) wait(t *testing.T) {
	t.Helper()
	select {
	case <-h.entered:
	case <-time.After(bound):
		t.Fatal("the application code was not reached")
	}
}

// heldReset is a station handler whose Reset blocks on h.
func heldReset(h *blocker) ocpp.Dispatcher {
	return ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, payload json.RawMessage) (json.RawMessage, error) {
		if action == "Reset" {
			h.block()
		}
		return json.RawMessage(`{"status":"Accepted"}`), nil
	})
}

// callReset makes the CSMS send Reset to the station of sess, on a
// goroutine of the test.
func callReset(sess *server.Session) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), bound)
		defer cancel()
		_ = sess.Call(ctx, "Reset", json.RawMessage(`{"type":"Immediate"}`), nil)
	}()
}

// A lost connection is noticed, reported and redialled while a handler of
// the station still runs on it (OCPP 2.x Part 4 §5.4): the client waits for
// the end of the connection, not for its handler, which is counted
// (Stats.HandlersAbandoned). Without WithReconnect, State says
// Disconnected and Connect opens a new connection.
func TestLostConnectionNoticedWhileHandlerRuns(t *testing.T) {
	for _, redial := range []bool{true, false} {
		name := "without reconnect"
		if redial {
			name = "with reconnect"
		}
		t.Run(name, func(t *testing.T) {
			started, sessions := sessionsOf()
			_, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(), started)
			h := newBlocker(t)
			opts := []client.Option{client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithHandler(ocpp.V201, heldReset(h))}
			if redial {
				opts = append(opts, client.WithReconnect(client.Reconnect{WaitMinimum: time.Millisecond, RandomRange: time.Millisecond}))
			}
			c := station(t, base+"LOST", opts...)
			connect(t, c)
			first := nextSession(t, sessions)
			callReset(first)
			h.wait(t)
			_ = first.Close() // the connection is lost for the station
			if redial {
				nextSession(t, sessions)
				eventually(t, "the client to be connected again", func() bool { return c.State() == ocpp.Connected })
			} else {
				eventually(t, "State to say Disconnected", func() bool { return c.State() == ocpp.Disconnected })
				if !errors.Is(c.Err(), ocpp.ErrConnectionLost) {
					t.Fatalf("Err %v, want ErrConnectionLost", c.Err())
				}
				connect(t, c)
				nextSession(t, sessions)
			}
			if err := c.Call(context.Background(), "Heartbeat", nil, nil); err != nil {
				t.Fatalf("Call on the new connection: %v", err)
			}
			if n := c.Stats().HandlersAbandoned; n != 1 {
				t.Fatalf("HandlersAbandoned %d, want 1", n)
			}
			h.release()
		})
	}
}

// The client's Shutdown ends its drain at the response timeout, also
// when called from the handler it would wait for, and counts the handler
// it leaves running.
func TestClientShutdownBoundedByResponseTimeout(t *testing.T) {
	for _, fromHandler := range []bool{false, true} {
		name := "from another goroutine"
		if fromHandler {
			name = "from the handler"
		}
		t.Run(name, func(t *testing.T) {
			started, sessions := sessionsOf()
			_, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(), started)
			h := newBlocker(t)
			var c *client.Client
			done := make(chan error, 1)
			handler := ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, payload json.RawMessage) (json.RawMessage, error) {
				if action == "Reset" {
					if fromHandler {
						h.in.Do(func() { close(h.entered) })
						done <- c.Shutdown(context.Background())
					} else {
						h.block()
					}
				}
				return json.RawMessage(`{"status":"Accepted"}`), nil
			})
			c = station(t, base+"DRAIN", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithHandler(ocpp.V201, handler),
				client.WithResponseTimeout(300*time.Millisecond))
			connect(t, c)
			callReset(nextSession(t, sessions))
			h.wait(t)
			start := time.Now()
			if !fromHandler {
				go func() { done <- c.Shutdown(context.Background()) }()
			}
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Shutdown = %v, want context.DeadlineExceeded", err)
				}
				if d := time.Since(start); d > bound/2 {
					t.Fatalf("Shutdown returned after %v", d)
				}
			case <-time.After(bound):
				t.Fatal("Shutdown(context.Background()) did not return: it waits for the handler without a bound")
			}
			if c.State() != ocpp.Closed {
				t.Fatalf("State %v after Shutdown", c.State())
			}
			if !fromHandler {
				if n := c.Stats().HandlersAbandoned; n != 1 {
					t.Fatalf("HandlersAbandoned %d, want 1", n)
				}
			}
			h.release()
		})
	}
}

// The Authenticator is a decision with a bound of the library: a station
// whose Authenticator does not return within WithHandshakeTimeout, or by
// Shutdown, is refused with HTTP 503 then, without waiting for it; the
// call is counted, and holds its place until it returns. Its decision is
// ignored: a late allow admits nobody.
func TestAuthenticatorWaitBounded(t *testing.T) {
	for _, by := range []string{"handshake timeout", "Shutdown"} {
		t.Run(by, func(t *testing.T) {
			h := newBlocker(t)
			decisions := make(chan ocpp.Decision, 4)
			timeout := 300 * time.Millisecond
			if by == "Shutdown" {
				timeout = time.Minute
			}
			logs := &syncBuffer{}
			srv, err := server.New(server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithHandshakeTimeout(timeout),
				server.WithLogger(slog.New(slog.NewTextHandler(logs, nil))),
				server.WithDecisionObserver(func(d ocpp.Decision) { decisions <- d }),
				server.WithAuthenticator(server.AuthenticatorFunc(func(context.Context, server.ConnectRequest) error {
					h.block() // a lookup that ignores its context
					return nil
				})))
			if err != nil {
				t.Fatal(err)
			}
			_, base := serveClosing(t, srv)
			c := station(t, base+"AUTH", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithHandshakeTimeout(time.Minute))
			connErr := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), bound)
				defer cancel()
				connErr <- c.Connect(ctx)
			}()
			h.wait(t)
			if by == "Shutdown" {
				_ = srv.Close()
			}
			var he *client.HandshakeError
			if err := <-connErr; !errors.As(err, &he) || he.StatusCode != 503 {
				t.Fatalf("Connect: %v, want HTTP 503", err)
			}
			d := <-decisions
			want := ocpp.DecisionTimedOut
			if by == "Shutdown" {
				want = ocpp.DecisionEnded
			}
			if d.Outcome != want {
				t.Fatalf("decision %v (%v), want %v", d.Outcome, d.Err, want)
			}
			st := srv.Stats()
			if st.AuthenticationsAbandoned != 1 || st.AuthenticationsRunning != 1 {
				t.Fatalf("AuthenticationsAbandoned %d, AuthenticationsRunning %d, want 1 and 1", st.AuthenticationsAbandoned, st.AuthenticationsRunning)
			}
			h.release()
			eventually(t, "the call's place to be given back", func() bool { return srv.Stats().AuthenticationsRunning == 0 })
			eventually(t, "the late decision to be logged", func() bool { return strings.Contains(logs.String(), "decided after the station was refused") })
			if n := srv.Stats().Sessions; n != 0 {
				t.Fatalf("%d sessions after a late allow", n)
			}
		})
	}
}

// serveClosing serves srv like csms, but closes it with Close at the end of
// the test: the test decides how it is shut down, and its error.
func serveClosing(t *testing.T, srv *server.Server) (*server.Server, string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/ocpp/", srv)
	hs := httptest.NewServer(mux)
	t.Cleanup(func() { _ = srv.Close(); hs.Close() })
	return srv, "ws://" + strings.TrimPrefix(hs.URL, "http://") + "/ocpp/"
}

// panickingAs is an error whose As method panics, and gotoExit one whose
// Unwrap ends the goroutine: application code that the library calls when
// it chooses the CALLERROR.
type panickingAs struct{}

func (panickingAs) Error() string   { return "error with a panicking As" }
func (panickingAs) As(any) bool     { panic("As panics") }
func (panickingAs) Is(error) bool   { return false }
func (panickingAs) Unwrap() []error { return nil }

type goexitUnwrap struct{}

func (goexitUnwrap) Error() string { return "error whose Unwrap calls runtime.Goexit" }
func (goexitUnwrap) Unwrap() error {
	runtime.Goexit()
	return nil
}

// The methods of an error that a handler returns, or that the message
// authorizer refuses with, are application code: when one panics or calls
// runtime.Goexit while the library chooses the CALLERROR, the CALL is
// answered with InternalError all the same, the process goes on, and the
// functions the handler registered with ocpp.AfterResponse run and give
// back their place.
func TestErrorInspectionContained(t *testing.T) {
	cases := map[string][]server.Option{
		"handler error panics": {server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(func(context.Context, ocpp.Peer, string, json.RawMessage) (json.RawMessage, error) {
			return nil, panickingAs{}
		}))},
		"authorizer refusal panics": {server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)),
			server.WithMessageAuthorizer(ocpp.MessageAuthorizerFunc(func(context.Context, ocpp.MessageRequest) error { return panickingAs{} }))},
		"handler error ends the goroutine": {server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(func(ctx context.Context, _ ocpp.Peer, _ string, _ json.RawMessage) (json.RawMessage, error) {
			if !ocpp.AfterResponse(ctx, func() {}) {
				return nil, errors.New("no AfterResponse")
			}
			return nil, goexitUnwrap{}
		}))},
	}
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			srv, base := csms(t, nil, append(opts, server.WithoutAuthentication())...)
			c := station(t, base+"ERRORS", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithResponseTimeout(bound))
			connect(t, c)
			for range 2 { // the connection goes on
				err := c.Call(context.Background(), "Heartbeat", nil, nil)
				var ce *ocpp.CallError
				if !errors.As(err, &ce) || ce.Code != ocpp.InternalError {
					t.Fatalf("Call: %v, want a CALLERROR InternalError", err)
				}
			}
			if strings.Contains(name, "goroutine") {
				eventually(t, "the AfterResponse places to be given back", func() bool { return srv.Stats().AfterResponseRunning == 0 })
				if n := srv.Stats().AfterResponseStarted; n != 2 {
					t.Fatalf("AfterResponseStarted %d, want 2", n)
				}
			}
		})
	}
}

// Every gauge of application code the library stopped waiting for has a
// cumulative total that keeps it after the code has returned.
func TestAbandonedWorkCounted(t *testing.T) {
	t.Run("server handler at Shutdown", func(t *testing.T) {
		h := newBlocker(t)
		srv, err := server.New(server.WithoutAuthentication(), server.WithResponseTimeout(200*time.Millisecond),
			server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, _ json.RawMessage) (json.RawMessage, error) {
				h.block()
				return json.RawMessage(`{"currentTime":"2026-12-05T00:00:00Z"}`), nil
			})))
		if err != nil {
			t.Fatal(err)
		}
		_, base := serveClosing(t, srv)
		c := station(t, base+"HANDLER", client.WithInsecureTransport(), client.WithVersions(ocpp.V201))
		connect(t, c)
		go func() { _ = c.Call(context.Background(), "Heartbeat", nil, nil) }()
		h.wait(t)
		ctx, cancel := context.WithTimeout(context.Background(), bound)
		_ = srv.Shutdown(ctx)
		cancel()
		if st := srv.Stats(); st.Lingering != 1 || st.HandlersAbandoned != 1 {
			t.Fatalf("Lingering %d, HandlersAbandoned %d while the handler runs, want 1 and 1", st.Lingering, st.HandlersAbandoned)
		}
		h.release()
		eventually(t, "Lingering back to 0", func() bool { return srv.Stats().Lingering == 0 })
		if n := srv.Stats().HandlersAbandoned; n != 1 {
			t.Fatalf("HandlersAbandoned %d after the handler returned, want 1", n)
		}
	})
	t.Run("client handler at Close", func(t *testing.T) {
		started, sessions := sessionsOf()
		_, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(), started)
		h := newBlocker(t)
		c := station(t, base+"HANDLER", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithHandler(ocpp.V201, heldReset(h)))
		connect(t, c)
		callReset(nextSession(t, sessions))
		h.wait(t)
		_ = c.Close()
		if n := c.Stats().HandlersAbandoned; n != 1 {
			t.Fatalf("HandlersAbandoned %d after Close, want 1", n)
		}
		h.release()
		<-c.Done()
		if n := c.Stats().HandlersAbandoned; n != 1 {
			t.Fatalf("HandlersAbandoned %d after the handler returned, want 1", n)
		}
	})
	t.Run("decision at the end of its connection", func(t *testing.T) {
		h := newBlocker(t)
		started, sessions := sessionsOf()
		srv, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(), started,
			server.WithMessageAuthorizer(ocpp.MessageAuthorizerFunc(func(ctx context.Context, r ocpp.MessageRequest) error {
				if r.Direction == ocpp.Incoming {
					h.block()
				}
				return nil
			})))
		c := station(t, base+"DECISION", client.WithInsecureTransport(), client.WithVersions(ocpp.V201))
		connect(t, c)
		sess := nextSession(t, sessions)
		go func() { _ = c.Call(context.Background(), "Heartbeat", nil, nil) }()
		h.wait(t)
		_ = sess.Close()
		eventually(t, "the decision to be abandoned", func() bool { return srv.Stats().DecisionsAbandoned == 1 })
		if n := srv.Stats().DecisionsRunning; n != 1 {
			t.Fatalf("DecisionsRunning %d while it runs, want 1", n)
		}
		h.release()
		eventually(t, "DecisionsRunning back to 0", func() bool { return srv.Stats().DecisionsRunning == 0 })
		if st := srv.Stats(); st.DecisionsAbandoned != 1 || st.DecisionsTimedOut != 0 {
			t.Fatalf("DecisionsAbandoned %d, DecisionsTimedOut %d, want 1 and 0", st.DecisionsAbandoned, st.DecisionsTimedOut)
		}
	})
	t.Run("client decision at the end of its connection", func(t *testing.T) {
		h := newBlocker(t)
		started, sessions := sessionsOf()
		_, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(), started)
		c := station(t, base+"DECISION", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)),
			client.WithMessageAuthorizer(ocpp.MessageAuthorizerFunc(func(ctx context.Context, r ocpp.MessageRequest) error {
				if r.Direction == ocpp.Incoming {
					h.block()
				}
				return nil
			})))
		connect(t, c)
		callReset(nextSession(t, sessions))
		h.wait(t)
		_ = c.Close()
		eventually(t, "the decision to be abandoned", func() bool { return c.Stats().DecisionsAbandoned == 1 })
		h.release()
		eventually(t, "DecisionsRunning back to 0", func() bool { return c.Stats().DecisionsRunning == 0 })
	})
	t.Run("TLS handshake at Close", func(t *testing.T) {
		h := newBlocker(t)
		srv, err := server.New(server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
			server.WithTLS(&tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				h.block() // a certificate store that ignores the handshake's context
				return nil, errors.New("no certificate")
			}}))
		if err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		served := make(chan error, 1)
		go func() { served <- srv.Serve(ln) }()
		go func() {
			conn, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // the handshake never completes
			if err == nil {
				_ = conn.Close()
			}
		}()
		h.wait(t)
		if n := srv.Stats().TLSHandshakesRunning; n != 1 {
			t.Fatalf("TLSHandshakesRunning %d, want 1", n)
		}
		_ = srv.Close()
		if err := <-served; !errors.Is(err, ocpp.ErrClosed) {
			t.Fatalf("Serve: %v", err)
		}
		if st := srv.Stats(); st.TLSHandshakesAbandoned != 1 || st.TLSHandshakesRunning != 1 {
			t.Fatalf("TLSHandshakesAbandoned %d, TLSHandshakesRunning %d, want 1 and 1", st.TLSHandshakesAbandoned, st.TLSHandshakesRunning)
		}
		h.release()
		eventually(t, "TLSHandshakesRunning back to 0", func() bool { return srv.Stats().TLSHandshakesRunning == 0 })
	})
}

// countedMetrics blocks its first OnConnect until released.
type countedMetrics struct {
	ocpp.NopMetrics
	h *blocker
}

func (m countedMetrics) OnConnect(ocpp.ConnInfo) { m.h.block() }

// One observation callback that blocks is counted as abandoned once, how
// many times Close is called.
func TestRepeatedCloseCountsObservationCallbackOnce(t *testing.T) {
	h := newBlocker(t)
	srv, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithMetrics(countedMetrics{h: h}))
	c := station(t, base+"CLOSE", client.WithInsecureTransport(), client.WithVersions(ocpp.V201))
	connect(t, c)
	h.wait(t)
	for range 3 {
		_ = srv.Close()
	}
	if n := srv.Stats().ObservationsAbandoned; n != 1 {
		t.Fatalf("ObservationsAbandoned %d after three Close calls, want 1", n)
	}
}

// Server.Close returns once the sessions' connections have closed and
// their reader, writer and pinger have returned: the sessions are gone
// when it returns.
func TestServerCloseWaitsForConnections(t *testing.T) {
	srv, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication())
	for i := range 4 {
		connect(t, station(t, fmt.Sprintf("%sCLOSE%d", base, i), client.WithInsecureTransport(), client.WithVersions(ocpp.V201)))
	}
	eventually(t, "four sessions", func() bool { return srv.Stats().Sessions == 4 })
	_ = srv.Close()
	if st := srv.Stats(); st.Sessions != 0 || st.ConnectionsAbandoned != 0 {
		t.Fatalf("Sessions %d, ConnectionsAbandoned %d when Close returned, want 0 and 0", st.Sessions, st.ConnectionsAbandoned)
	}
}

// A session whose station stalls the closing handshake past the wait of
// Shutdown is counted once, however often Shutdown or Close gives up on
// it; the bound of the closing handshake still closes its connection.
func TestShutdownCountsConnectionsItStopsWaitingFor(t *testing.T) {
	defer wstransport.SetCloseTimeout(time.Second)()
	srv, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication())
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, base+"STALL", &websocket.DialOptions{Subprotocols: []string{"ocpp2.0.1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }() // nothing reads: the close frame is never answered
	eventually(t, "the session", func() bool { return srv.Stats().Sessions == 1 })
	for range 2 {
		sctx, scancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		err := srv.Shutdown(sctx)
		scancel()
		if !errors.Is(err, ocpp.ErrClosed) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown = %v, want ocpp.ErrClosed and context.DeadlineExceeded", err)
		}
	}
	if n := srv.Stats().ConnectionsAbandoned; n != 1 {
		t.Fatalf("ConnectionsAbandoned %d, want 1", n)
	}
	eventually(t, "the bound to close the connection", func() bool { return srv.Stats().Sessions == 0 })
}

// An onDisconnect that panics or calls runtime.Goexit is recovered and
// logged by the library, like onConnect, and its session released.
func TestOnDisconnectPanicLogged(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		f          func()
	}{
		{"panic", "from onDisconnect", func() { panic("from onDisconnect") }},
		{"Goexit", "did not return normally (runtime.Goexit)", runtime.Goexit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &syncBuffer{}
			srv, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
				server.WithLogger(slog.New(slog.NewTextHandler(logs, nil))),
				server.WithSessionHandler(nil, func(*server.Session, error) { tc.f() }))
			c := station(t, base+"PANIC", client.WithInsecureTransport(), client.WithVersions(ocpp.V201))
			connect(t, c)
			waitStation(t, srv, "PANIC")
			_ = c.Close()
			eventually(t, "the session handler to be logged", func() bool {
				out := logs.String()
				return strings.Contains(out, "session handler") && strings.Contains(out, tc.want)
			})
			eventually(t, "the session to be released", func() bool { st := srv.Stats(); return st.Sessions == 0 && st.Lingering == 0 })
		})
	}
}
